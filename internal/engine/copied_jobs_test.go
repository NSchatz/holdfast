package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// COPIED TRACKS, THROUGH WHOLE JOBS (docs/design/swap.md#copied-tracks): the production encoder
// makes the output from its own command line, one remux then changes ONE copied track of it, and
// every gate runs at the shipped defaults. Nothing else about the output is wrong - its video,
// its length, its stream list and its chapters are the encode's own - so a fault that is not
// refused here is a damaged file in place of its source. What the gate makes of each container
// pair is in copied_test.go, on files no encode is needed for.

// tamperEncoder is the production encoder followed by one change to what it wrote. encoded
// holds what the encoder wrote for this fixture: the first job encodes and fills it, and a later
// job over the same source bytes starts from a copy, so a table of faults pays for one encode.
type tamperEncoder struct {
	inner   FFmpegEncoder
	encoded string
	tamper  func(ctx context.Context, out string) error
}

func (e tamperEncoder) with(enc Encoder) Encoder { e.inner = enc.(FFmpegEncoder); return e }

func (e tamperEncoder) ForProfile(p config.Profile) Encoder { return e.with(e.inner.ForProfile(p)) }
func (e tamperEncoder) ForStreamPlan(p *StreamPlan) Encoder { return e.with(e.inner.ForStreamPlan(p)) }
func (e tamperEncoder) ForEncodePlan(p *EncodePlan) Encoder { return e.with(e.inner.ForEncodePlan(p)) }
func (e tamperEncoder) Encode(ctx context.Context, in, out string, props *probe.VideoProps) error {
	if e.encoded == "" || !exists(e.encoded) {
		if err := e.inner.Encode(ctx, in, out, props); err != nil {
			return err
		}
		if e.encoded != "" {
			if err := copyBytes(out, e.encoded); err != nil {
				return err
			}
		}
	} else if err := copyBytes(e.encoded, out); err != nil {
		return err
	}
	if e.tamper == nil {
		return nil
	}
	return e.tamper(ctx, out)
}

// remuxed is a tamper that writes the output again with a stream copy. args is everything
// between "-y" and the output's own path, OUT standing for the file as the encoder left it.
func remuxed(ffmpeg, muxer string, args ...string) func(ctx context.Context, out string) error {
	return func(ctx context.Context, out string) error {
		side := out + ".tampered"
		full := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-y"}
		for _, a := range args {
			full = append(full, strings.ReplaceAll(a, "OUT", out))
		}
		full = append(full, "-f", muxer, "--", side)
		if b, err := exec.CommandContext(ctx, ffmpeg, full...).CombinedOutput(); err != nil {
			return fmt.Errorf("tamper: %w: %s", err, b)
		}
		return os.Rename(side, out)
	}
}

// oneByteFlipped is a tamper that changes one byte in the middle of the track's 51st packet
// (map is the track's -map argument, format a raw muxer for its codec, size the packet's bytes),
// leaving the file's length and every other byte as they are.
func oneByteFlipped(ffmpeg, stream, format string, size int) func(ctx context.Context, out string) error {
	return func(ctx context.Context, out string) error {
		raw, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error",
			"-i", out, "-map", stream, "-c", "copy", "-f", format, "-").Output()
		if err != nil || len(raw) < 51*size {
			return fmt.Errorf("tamper: %d bytes of %s: %w", len(raw), stream, err)
		}
		file, err := os.ReadFile(out)
		if err != nil {
			return err
		}
		at := bytes.Index(file, raw[50*size:51*size])
		if at < 0 {
			return fmt.Errorf("tamper: the packet is not in %s whole", out)
		}
		file[at+size/2] ^= 0x10
		return os.WriteFile(out, file, 0o600)
	}
}

// copiedSRT writes twelve cues, one every half second.
func copiedSRT(t *testing.T, path, word string) {
	t.Helper()
	var b strings.Builder
	for i := range 12 {
		at := func(ms int) string { return fmt.Sprintf("00:00:%02d,%03d", ms/1000, ms%1000) }
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s line %d\n\n", i+1, at(i*500), at(i*500+300), word, i+1)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkCopiedSource writes a 6 s film: h264 video, a 5.1 English main track (ac3, 1792 bytes and
// 32 ms a packet, so 188 of them), a stereo English commentary-like second track (aac), a 5.1
// French track (ac3) and an English and a French subtitle track of 12 cues each.
func mkCopiedSource(t *testing.T, ffmpeg, path string) {
	t.Helper()
	in := t.TempDir()
	en, fr := filepath.Join(in, "en.srt"), filepath.Join(in, "fr.srt")
	copiedSRT(t, en, "English")
	copiedSRT(t, fr, "French")
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=6:size=320x240:rate=12",
		"-f", "lavfi", "-i", "aevalsrc='0.3*sin(2*PI*(300+40*t)*t)':d=6:s=48000,aformat=channel_layouts=5.1(side)",
		"-f", "lavfi", "-i", "aevalsrc='0.3*sin(2*PI*(700+40*t)*t)':d=6:s=48000,aformat=channel_layouts=stereo",
		"-f", "lavfi", "-i", "aevalsrc='0.3*sin(2*PI*(200+40*t)*t)':d=6:s=48000,aformat=channel_layouts=5.1(side)",
		"-i", en, "-i", fr,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-map", "4:s", "-map", "5:s",
		"-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-b:v", "4M", "-minrate", "4M", "-maxrate", "4M", "-bufsize", "4M", "-x264-params", "nal-hrd=cbr",
		"-c:a:0", "ac3", "-b:a:0", "448k", "-c:a:1", "aac", "-b:a:1", "128k", "-c:a:2", "ac3", "-b:a:2", "448k",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=eng", "-metadata:s:a:2", "language=fre",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=fre"}
	if filepath.Ext(path) == ".mkv" {
		// The reserved index space is padding a remux does not reproduce: without it a faithful
		// remux-only output is a few bytes larger than its source, and the size gate refuses it.
		args = append(args, "-c:s", "srt", "-reserve_index_space", "65536")
	} else {
		args = append(args, "-c:s", "mov_text")
	}
	ff(t, ffmpeg, append(args, "--", path)...)
}

// copiedResult is what one whole job made of its source.
type copiedResult struct {
	row  store.Job
	gate string
	// replaced is whether the file under the source's name is another one than before.
	replaced bool
}

// copiedJob runs one job at the shipped defaults, plus yaml under its root, over a copy of src.
func copiedJob(t *testing.T, src, yaml, encoded string, tamper func(ctx context.Context, out string) error) copiedResult {
	t.Helper()
	ffmpeg, ffprobe := tools(t)
	root := t.TempDir()
	film := filepath.Join(root, "movie"+filepath.Ext(src))
	if err := copyBytes(src, film); err != nil {
		t.Fatal(err)
	}
	before := md5f(t, film)
	cfg := profileCfg(t, "library_roots:\n  - path: "+root+"\n"+yaml+"\npreset: ultrafast\nstate_dir: "+t.TempDir()+"\n")
	prober := probe.New(ffmpeg, ffprobe)
	st := newTestStore(t, root)
	eng := New(cfg, prober, tamperEncoder{encoded: encoded, tamper: tamper,
		inner: FFmpegEncoder{FFmpeg: ffmpeg, Cfg: cfg, Probe: prober, X265: encoder.X265ParallelismFor(2)}}, st, discardLogger())
	var (
		mu  sync.Mutex
		res copiedResult
	)
	eng.Observer = func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Status == store.Failed || ev.Status == store.Skipped {
			res.gate = ev.Gate
		}
	}
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
	res.row = rowFor(t, st, film)
	res.replaced = !exists(film) || md5f(t, film) != before
	return res
}

// requireRefusedAt demands that the job kept its source, byte for byte, and was refused by the
// stream-parity gate with a reason that names the track.
func (r copiedResult) requireRefusedAt(t *testing.T, track string) {
	t.Helper()
	switch {
	case r.replaced:
		t.Errorf("the damaged output replaced its source (row %s)", r.row.Status)
	case r.row.Status != store.Failed || r.gate != GateStreamParity:
		t.Errorf("row %s at gate %q (%s), want failed at %s", r.row.Status, r.gate, r.row.Outcome.Reason, GateStreamParity)
	case !strings.Contains(r.row.Outcome.Reason, track):
		t.Errorf("the refusal does not name %q: %s", track, r.row.Outcome.Reason)
	}
}

// requireReplaced demands that the job replaced its source.
func (r copiedResult) requireReplaced(t *testing.T) {
	t.Helper()
	if r.row.Status != store.Done || !r.replaced {
		t.Errorf("a faithful output was refused: row %s at gate %q: %s", r.row.Status, r.gate, r.row.Outcome.Reason)
	}
}

// copiedFault is one change to one copied track, and the track a refusal has to name.
type copiedFault struct {
	name, track string
	tamper      func(ctx context.Context, out string) error
}

// copiedFaults are the ways a copied track can come out as another one than the source's, each
// with the video, the length, the stream list and the chapters as the encode wrote them.
func copiedFaults(ffmpeg, muxer string) []copiedFault {
	const main, second, english, french = "audio track 1 (eng, 5.1)", "audio track 2 (eng, stereo)",
		"subtitle track 1 (eng)", "subtitle track 2 (fre)"
	dropped := func(stream, when string) func(context.Context, string) error {
		return remuxed(ffmpeg, muxer, "-i", "OUT", "-map", "0", "-c", "copy", "-bsf:"+stream, "noise=amount=0:drop='"+when+"'")
	}
	mapped := func(audio string, more ...string) func(context.Context, string) error {
		args := []string{"-i", "OUT", "-map", "0:v"}
		for _, a := range strings.Fields(audio) {
			args = append(args, "-map", "0:a:"+a)
		}
		return remuxed(ffmpeg, muxer, append(append(args, "-map", "0:s", "-c", "copy"), more...)...)
	}
	return []copiedFault{
		{"the main audio stops half way", main, dropped("a:0", `gte(n\,94)`)},
		{"two seconds missing from the middle of the main audio", main, dropped("a:0", `between(n\,63\,125)`)},
		{"one packet missing from the second audio track", second, dropped("a:1", `eq(n\,40)`)},
		{"the main audio has no packets", main, dropped("a:0", "1")},
		{"the main audio replaced by the stereo track of its language", main, mapped("1 1 2")},
		{"the English and the French audio exchanged under their tags", main,
			mapped("2 1 0", "-metadata:s:a:0", "language=eng", "-metadata:s:a:2", "language=fre")},
		{"the main audio replaced by silence of the same length", main,
			remuxed(ffmpeg, muxer, "-i", "OUT", "-f", "lavfi", "-t", "6", "-i", "anullsrc=channel_layout=5.1(side):sample_rate=48000",
				"-map", "0:v", "-map", "1:a", "-map", "0:a:1", "-map", "0:a:2", "-map", "0:s", "-c", "copy",
				"-c:a:0", "ac3", "-b:a:0", "448k", "-metadata:s:a:0", "language=eng")},
		{"one byte of one packet of the main audio changed", main, oneByteFlipped(ffmpeg, "0:a:0", "ac3", 1792)},
		{"the English subtitles stop half way", english, dropped("s:0", `gte(n\,6)`)},
		{"the French subtitles without their last cue", french, dropped("s:1", `gte(n\,11)`)},
		{"the English subtitles are empty", english, dropped("s:0", "1")},
	}
}

// copiedFaultTable runs one job per fault, and one with a plain remux in the tamper's place,
// which has to pass: what the table refuses is the fault and never the remux.
func copiedFaultTable(t *testing.T, ext, yaml string, only ...string) {
	ffmpeg, _ := tools(t)
	dir := t.TempDir()
	src, encoded := filepath.Join(dir, "source."+ext), filepath.Join(dir, "encoded."+ext)
	mkCopiedSource(t, ffmpeg, src)
	muxer := outputContainers[ext].muxer
	t.Run("nothing changed", func(t *testing.T) {
		copiedJob(t, src, yaml, encoded, remuxed(ffmpeg, muxer, "-i", "OUT", "-map", "0", "-c", "copy")).requireReplaced(t)
	})
	ran := 0
	for _, f := range copiedFaults(ffmpeg, muxer) {
		wanted := len(only) == 0
		for _, o := range only {
			wanted = wanted || f.name == o
		}
		if wanted {
			ran++
			t.Run(f.name, func(t *testing.T) { copiedJob(t, src, yaml, encoded, f.tamper).requireRefusedAt(t, f.track) })
		}
	}
	if len(only) > 0 && ran != len(only) {
		t.Errorf("%d of the %d faults named exist", ran, len(only))
	}
}

// TestCopiedJobs_ADamagedTrackNeverReplacesItsSource: at the shipped defaults.
func TestCopiedJobs_ADamagedTrackNeverReplacesItsSource(t *testing.T) { copiedFaultTable(t, "mkv", "") }

// TestCopiedJobs_InMP4: an MP4 source stays an MP4, whose subtitles are mov_text samples with an
// empty one for each gap.
func TestCopiedJobs_InMP4(t *testing.T) {
	copiedFaultTable(t, "mp4", "", "the main audio stops half way", "the main audio replaced by silence of the same length",
		"the English subtitles stop half way", "the French subtitles without their last cue", "the English subtitles are empty")
}

// TestCopiedJobs_ARemux: a remux copies its audio and its subtitles as an encode does, and is
// held to the same gate.
func TestCopiedJobs_ARemux(t *testing.T) {
	copiedFaultTable(t, "mkv", "    remux_only: true\n    subtitle_languages: [eng, fre]", "the main audio stops half way",
		"the English subtitles are empty")
}

// TestCopiedJobs_BesideATransformedTrack: a job that adds a downmix runs the audio gates, which
// hold the new track to its plan and only decode the others: the tracks copied beside it are
// compared as on any other job.
func TestCopiedJobs_BesideATransformedTrack(t *testing.T) {
	copiedFaultTable(t, "mkv", "    audio_downmix: stereo\n    audio_codec: aac", "the main audio stops half way",
		"one packet missing from the second audio track")
}

// ebmlID and ebmlSize read one element header of a Matroska file at p: its id and the length of
// what it holds, each with the bytes it takes.
func ebmlVint(b []byte, p int, marker bool) (v uint64, n int) {
	n = 1
	for mask := byte(0x80); n < 8 && b[p]&mask == 0; mask >>= 1 {
		n++
	}
	v = uint64(b[p])
	if !marker {
		v &= 1<<(8-n) - 1
	}
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[p+i])
	}
	return v, n
}

// clearKeyFlags clears the keyframe flag of every SimpleBlock of one Matroska track, in place: a
// file as a muxer that marks no audio block as a keyframe writes it.
func clearKeyFlags(t *testing.T, path string, track uint64) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cleared := 0
	var walk func(p, end int)
	walk = func(p, end int) {
		for p < end {
			id, n := ebmlVint(b, p, true)
			size, m := ebmlVint(b, p+n, false)
			at := p + n + m
			next := at + int(size)
			switch id {
			case 0x18538067, 0x1F43B675: // Segment, Cluster
				walk(at, next)
			case 0xA3: // SimpleBlock: the track number, a 16-bit time and the flags
				if num, k := ebmlVint(b, at, false); num == track {
					_ = binary.BigEndian.Uint16(b[at+k:])
					b[at+k+2] &^= 0x80
					cleared++
				}
			}
			p = next
		}
	}
	walk(0, len(b))
	if cleared == 0 {
		t.Fatal("the fixture has no block of that track")
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCopiedJobs_ATrackTheEncodeItselfDrops runs the production encoder with nothing done to its
// output, over sources whose copied audio ffmpeg does not carry. The first marks no audio block
// as a keyframe, and a stream copy drops every packet before the first keyframe. The second is
// Windows Media Audio written into QuickTime, which no player can open again: every packet is
// there and the file names no codec for them.
func TestCopiedJobs_ATrackTheEncodeItselfDrops(t *testing.T) {
	ffmpeg, _ := tools(t)
	dir := t.TempDir()
	clip := func(path, video, audio string) {
		ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=duration=4:size=320x240:rate=12", "-f", "lavfi", "-i", "sine=duration=4:sample_rate=48000",
			"-c:v", video, "-threads", "2", "-qscale:v", "2", "-g", "12", "-c:a", audio, "-ac", "2", "--", path)
	}
	t.Run("no audio block is marked as a keyframe", func(t *testing.T) {
		src := filepath.Join(dir, "nokey.mkv")
		clip(src, "mpeg2video", "aac")
		clearKeyFlags(t, src, 2)
		copiedJob(t, src, "", "", nil).requireRefusedAt(t, "audio track 1 (stereo)")
	})
	t.Run("a codec the container cannot name", func(t *testing.T) {
		src := filepath.Join(dir, "wma.wmv")
		clip(src, "wmv2", "wmav2")
		copiedJob(t, src, "    container_ext: mov", "", nil).requireRefusedAt(t, "audio track 1 (stereo)")
	})
}
