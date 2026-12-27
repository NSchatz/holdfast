package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// COPIED STREAMS, through whole jobs: holdfast's own encoder makes the output from its own
// command line, one remux then changes ONE copied stream of it, and every gate runs. A fault
// case demands a refusal, so it is red wherever the gates let the damaged output replace its
// source.

// tamperEncoder is the production encoder followed by one change to what it wrote.
//
// encoded, where set, holds what the production encoder wrote for this fixture: the first job
// encodes and fills it, and a later job over the same source bytes starts from a copy.
type tamperEncoder struct {
	inner   FFmpegEncoder
	encoded string
	tamper  func(ctx context.Context, in, out string) error
}

func (e tamperEncoder) with(enc Encoder) Encoder { e.inner = enc.(FFmpegEncoder); return e }

func (e tamperEncoder) ForProfile(p config.Profile) Encoder { return e.with(e.inner.ForProfile(p)) }
func (e tamperEncoder) ForStreamPlan(p *StreamPlan) Encoder { return e.with(e.inner.ForStreamPlan(p)) }
func (e tamperEncoder) ForEncodePlan(p *EncodePlan) Encoder { return e.with(e.inner.ForEncodePlan(p)) }
func (e tamperEncoder) Encode(ctx context.Context, in, out string, props *probe.VideoProps) error {
	if !exists(e.encoded) {
		if err := e.inner.Encode(ctx, in, out, props); err != nil {
			return err
		}
		if err := copyBytes(out, e.encoded); err != nil {
			return err
		}
	} else if err := copyBytes(e.encoded, out); err != nil {
		return err
	}
	return e.tamper(ctx, in, out)
}

// remuxed is a tamper that rewrites the output with a stream copy: args holds everything
// between "-y" and the output path, OUT standing for the encoder's own output.
func remuxed(ffmpeg, muxer string, args ...string) func(ctx context.Context, in, out string) error {
	return func(ctx context.Context, in, out string) error {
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

// copiedFacts is one stream measured from its packets: how many, a digest over their payloads
// in order, and the span they cover.
type copiedFacts struct {
	Kind, Codec, Lang string
	Channels          int
	Packets           int
	Payload           string
	First, End        float64
	Timed             bool
	Extra             int
}

func (f copiedFacts) String() string {
	span := "no times"
	if f.Timed {
		span = fmt.Sprintf("%.3f..%.3f s", f.First, f.End)
	}
	return fmt.Sprintf("%-10s %-9s %-4s ch=%d packets=%-4d payload=%s %s extradata=%d", f.Kind, f.Codec, f.Lang,
		f.Channels, f.Packets, f.Payload[:8], span, f.Extra)
}

func copiedFactsOf(t *testing.T, ffprobe, path string) []copiedFacts {
	t.Helper()
	raw, err := exec.Command(ffprobe, "-v", "error", "-show_streams", "-show_packets", "-show_data_hash", "md5",
		"-of", "json", "--", path).Output()
	if err != nil {
		t.Fatalf("measure %s: %v", path, err)
	}
	var doc struct {
		Streams []struct {
			Index     int               `json:"index"`
			Type      string            `json:"codec_type"`
			Codec     string            `json:"codec_name"`
			Channels  int               `json:"channels"`
			Extradata int               `json:"extradata_size"`
			Tags      map[string]string `json:"tags"`
		} `json:"streams"`
		Packets []struct {
			Stream   int    `json:"stream_index"`
			PTS      string `json:"pts_time"`
			Duration string `json:"duration_time"`
			Hash     string `json:"data_hash"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out := make([]copiedFacts, len(doc.Streams))
	sums := make([]strings.Builder, len(doc.Streams))
	for i, s := range doc.Streams {
		out[i] = copiedFacts{Kind: s.Type, Codec: s.Codec, Lang: s.Tags["language"], Channels: s.Channels, Extra: s.Extradata}
	}
	for _, p := range doc.Packets {
		f := &out[p.Stream]
		f.Packets++
		sums[p.Stream].WriteString(p.Hash)
		pts, err := strconv.ParseFloat(p.PTS, 64)
		if err != nil {
			continue
		}
		dur, _ := strconv.ParseFloat(p.Duration, 64)
		if !f.Timed || pts < f.First {
			f.First = pts
		}
		if !f.Timed || pts+dur > f.End {
			f.End = pts + dur
		}
		f.Timed = true
	}
	for i := range out {
		sum := md5.Sum([]byte(sums[i].String()))
		out[i].Payload = hex.EncodeToString(sum[:])
	}
	return out
}

func copyFixtureSRT(t *testing.T, path, word string) {
	t.Helper()
	var b strings.Builder
	for i := range 24 {
		at := func(ms int) string { return fmt.Sprintf("00:00:%02d,%03d", ms/1000, ms%1000) }
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s line %d\n\n", i+1, at(i*500), at(i*500+300), word, i+1)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

const (
	copyFontBytes = 20000
	copyFontShort = 1000
)

// mkCopyFixture writes a 12 s source of 4 Mbit/s h264 video, a 5.1 English main track, a
// stereo English second track, a 5.1 French track, a full English and a full French subtitle
// track and, in Matroska, one font. It returns the font's truncated twin.
func mkCopyFixture(t *testing.T, ffmpeg, path string) (shortFont string) {
	t.Helper()
	in := t.TempDir()
	en, fr := filepath.Join(in, "en.srt"), filepath.Join(in, "fr.srt")
	copyFixtureSRT(t, en, "English")
	copyFixtureSRT(t, fr, "French")
	font, shortFont := filepath.Join(in, "font.ttf"), filepath.Join(in, "short.ttf")
	body := make([]byte, copyFontBytes)
	for i := range body {
		body[i] = byte(i*7 + 3)
	}
	for f, b := range map[string][]byte{font: body, shortFont: body[:copyFontShort]} {
		if err := os.WriteFile(f, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=12:size=320x240:rate=12",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=12:sample_rate=48000,aformat=channel_layouts=5.1(side)",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=12:sample_rate=48000,aformat=channel_layouts=stereo",
		"-f", "lavfi", "-i", "sine=frequency=220:duration=12:sample_rate=48000,aformat=channel_layouts=5.1(side)",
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
		args = append(args, "-c:s", "srt", "-reserve_index_space", "65536", "-attach", font,
			"-metadata:s:t:0", "mimetype=application/x-truetype-font", "-metadata:s:t:0", "filename=font.ttf")
	} else {
		args = append(args, "-c:s", "mov_text")
	}
	ff(t, ffmpeg, append(args, "--", path)...)
	return shortFont
}

// copiedFault is one change to a copied stream; args is remuxed's.
type copiedFault struct {
	name string
	args []string
}

func bsf(stream, drop string) []string {
	return []string{"-i", "OUT", "-map", "0", "-c", "copy", "-bsf:" + stream, "noise=amount=0:drop='" + drop + "'"}
}

// shifted re-times the output's own streams of one type by offset seconds.
func shifted(kind string, offset float64) []string {
	args := []string{"-i", "OUT", "-itsoffset", strconv.FormatFloat(offset, 'f', -1, 64), "-i", "OUT"}
	for _, k := range []string{"v", "a", "s", "t?"} {
		from := "0:"
		if k == kind {
			from = "1:"
		}
		args = append(args, "-map", from+k)
	}
	return append(args, "-c", "copy")
}

// copiedFaults is every fault, in the order of the question: (a) to (f), then three more of
// the same class.
func copiedFaults(matroska bool, shortFont string) []copiedFault {
	att := []string{"-map", "0:t?"}
	fs := []copiedFault{
		// 12 s of ac3 at 48 kHz is 376 packets of 1536 samples.
		{"a1 the main audio stops at 6 s", bsf("a:0", `gte(n\,188)`)},
		{"a2 every audio track stops at 6 s", bsf("a", `gte(pts*tb\,6)`)},
		{"b1 the 5.1 main track replaced by the stereo track of its language",
			append([]string{"-i", "OUT", "-map", "0:v", "-map", "0:a:1", "-map", "0:a:1", "-map", "0:a:2", "-map", "0:s"},
				append(att, "-c", "copy")...)},
		{"b2 the English and French audio exchanged under their tags",
			append([]string{"-i", "OUT", "-map", "0:v", "-map", "0:a:2", "-map", "0:a:1", "-map", "0:a:0", "-map", "0:s"},
				append(att, "-c", "copy", "-metadata:s:a:0", "language=eng", "-metadata:s:a:2", "language=fre")...)},
		{"c1 the main audio has no packets", bsf("a:0", "1")},
		{"c2 no audio track has a packet", bsf("a", "1")},
		{"d1 the English subtitles stop after 6 of 24 cues", bsf("s:0", `gte(n\,6)`)},
		{"d2 the English subtitles are empty", bsf("s:0", "1")},
		{"d3 every subtitle track is empty", bsf("s", "1")},
		{"e1 all audio 300 ms late", shifted("a", 0.3)},
		{"e2 all audio 300 ms early", shifted("a", -0.3)},
		{"e3 all subtitles 900 ms late", shifted("s", 0.9)},
		{"g1 four seconds missing from the middle of the main audio", bsf("a:0", `between(n\,125\,250)`)},
		{"g2 bytes of the main audio damaged, packet count kept",
			[]string{"-i", "OUT", "-map", "0", "-c", "copy", "-bsf:a:0", "noise=amount=200"}},
	}
	if matroska {
		fs = append(fs, copiedFault{"f1 the font cut to 1000 of 20000 bytes",
			[]string{"-i", "OUT", "-map", "0", "-map", "-0:t", "-c", "copy", "-attach", shortFont,
				"-metadata:s:t:0", "mimetype=application/x-truetype-font", "-metadata:s:t:0", "filename=font.ttf"}})
	}
	return fs
}

// copyFixture is one source, its truncated font and the production encoder's output for it.
type copyFixture struct{ src, shortFont, encoded string }

// faultRun runs one job over a copy of the fixture with the tamper and reports what happened.
func faultRun(t *testing.T, fx copyFixture, ext, yaml string, fault *copiedFault, wantRefused bool) {
	ffmpeg, ffprobe := tools(t)
	root := t.TempDir()
	src := filepath.Join(root, "movie."+ext)
	if err := copyBytes(fx.src, src); err != nil {
		t.Fatal(err)
	}
	short := fx.shortFont
	muxer := map[string]string{"mkv": "matroska", "mp4": "mp4"}[ext]
	args := []string{"-i", "OUT", "-map", "0", "-c", "copy"}
	if fault != nil {
		args = nil
		for _, a := range fault.args {
			args = append(args, strings.ReplaceAll(a, "SHORTFONT", short))
		}
	}
	source := copiedFactsOf(t, ffprobe, src)
	before := md5f(t, src)

	cfg := profileCfg(t, "library_roots:\n  - path: "+root+"\n"+yaml+"\npreset: ultrafast\nstate_dir: "+t.TempDir()+"\n")
	prober := probe.New(ffmpeg, ffprobe)
	argv := newArgvLog()
	enc := tamperEncoder{
		inner: FFmpegEncoder{FFmpeg: ffmpeg, Cfg: cfg, Probe: prober, X265: encoder.X265ParallelismFor(2),
			argvObserver: argv.record},
		encoded: fx.encoded,
		tamper:  remuxed(ffmpeg, muxer, args...),
	}
	st := newTestStore(t, root)
	eng := New(cfg, prober, enc, st, discardLogger())
	var mu sync.Mutex
	var events []Event
	eng.Observer = func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
	}
	start := time.Now()
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
	row := rowFor(t, st, src)
	gate := ""
	for _, ev := range events {
		if ev.Status == store.Failed || ev.Status == store.Skipped {
			gate = ev.Gate
		}
	}
	replaced := md5f(t, src) != before
	name := "control"
	if fault != nil {
		name = fault.name
	}
	t.Logf("RESULT|%s|%s|%s|%s|%v|%s", ext, name, row.Status, gate, replaced, row.Outcome.Reason)
	t.Logf("job took %.1f s: row %s, gate %q, reason %q, source replaced: %v", time.Since(start).Seconds(),
		row.Status, gate, row.Outcome.Reason, replaced)
	if o := row.Outcome; o.VmafMean != nil && o.VmafMin != nil && o.VmafChroma != nil {
		t.Logf("VMAF mean %.2f min %.2f chroma %.2f (model %s)", *o.VmafMean, *o.VmafMin, *o.VmafChroma, o.VmafModel)
	} else {
		t.Logf("VMAF not measured, skipped %q", row.Outcome.VmafSkipped)
	}
	t.Logf("argv: %s", strings.Join(argv.byIn[src], " "))
	after := copiedFactsOf(t, ffprobe, src)
	for i, f := range after {
		mark := "same"
		if i >= len(source) || source[i].Payload != f.Payload || source[i].Packets != f.Packets || source[i].Extra != f.Extra {
			mark = "CONTENT DIFFERS"
		}
		if i < len(source) && f.Timed && (abs(f.First-source[i].First) > 0.01 || abs(f.End-source[i].End) > 0.05) {
			mark += ", TIMES DIFFER"
		}
		t.Logf("now    %d %s   %s", i, f, mark)
		if i < len(source) && mark != "same" {
			t.Logf("source %d %s", i, source[i])
		}
	}
	switch {
	case wantRefused && replaced:
		t.Errorf("ACCEPTED: the damaged output replaced its source (row %s)", row.Status)
	case !wantRefused && (row.Status != store.Done || !replaced):
		t.Errorf("a faithful output was refused at gate %q: %s", gate, row.Outcome.Reason)
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func faultTable(t *testing.T, ext, yaml string, only ...string) {
	ffmpeg, _ := tools(t)
	dir := t.TempDir()
	fx := copyFixture{src: filepath.Join(dir, "source."+ext), encoded: filepath.Join(dir, "encoded."+ext)}
	fx.shortFont = mkCopyFixture(t, ffmpeg, fx.src)
	t.Run("control a plain remux", func(t *testing.T) { faultRun(t, fx, ext, yaml, nil, false) })
	for _, f := range copiedFaults(ext == "mkv", "SHORTFONT") {
		if len(only) > 0 {
			id, _, _ := strings.Cut(f.name, " ")
			if !strings.Contains(" "+strings.Join(only, " ")+" ", " "+id+" ") {
				continue
			}
		}
		t.Run(f.name, func(t *testing.T) { faultRun(t, fx, ext, yaml, &f, true) })
	}
}

// Every fault at the shipped defaults: only the preset is changed, for speed.
func TestCopiedFault_ShippedDefaults(t *testing.T) { faultTable(t, "mkv", "") }

// The faults MP4 can carry, at the shipped defaults (an MP4 source stays an MP4).
func TestCopiedFault_MP4(t *testing.T) {
	faultTable(t, "mp4", "", "a1", "b1", "c1", "d1", "d2", "e1", "e2")
}

// A remux-only job: the video is proven identical, and nothing else is looked at.
func TestCopiedFault_RemuxOnly(t *testing.T) {
	faultTable(t, "mkv", "    remux_only: true\n    subtitle_languages: [eng, fre]", "a1", "b1", "c1", "d2", "e1", "f1")
}

// A job that transforms one track: the audio gates run, and the track that is copied beside it
// is the one that is damaged.
func TestCopiedFault_BesideATransformedTrack(t *testing.T) {
	faultTable(t, "mkv", "    audio_downmix: stereo\n    audio_codec: aac", "a1", "c1", "e1", "g1", "g2")
}

// Damage as it happens, through holdfast's own encoder with nothing done to its output. The
// sources are made by the experiment scripts in CS_FAULT_DIR; shim, where set, is the fault the
// ENCODE's ffmpeg reads through, so the source itself is intact for every gate that follows.
func TestCopiedFault_RealDamage(t *testing.T) {
	dir := os.Getenv("CS_FAULT_DIR")
	if dir == "" {
		t.Skip("CS_FAULT_DIR is not set")
	}
	ffmpeg, ffprobe := tools(t)
	for _, tc := range []struct{ name, file, pristine, shim string }{
		{"r0 intact badly interleaved source", "far.mkv", "clean.mkv", ""},
		{"r1 truncated, all video present", "far_trunc.mkv", "clean.mkv", ""},
		{"r2 truncated last 8 pct, all video present", "lag3_trunc.mkv", "clean.mkv", ""},
		{"r3 one read error in the audio part", "far.mkv", "clean.mkv", "read 5700000 1"},
		{"r4 one read error in an audio cluster 6 s behind", "lag3.mkv", "clean.mkv", "read 6130000 1"},
		{"r5 one read error at 50 pct of a normal file", "clean.mkv", "clean.mkv", "read 3277514 1"},
		{"r6 a lasting read error at 50 pct of a normal file", "clean.mkv", "clean.mkv", "read 3277514 -1"},
		{"r7 one read error after a cluster's last video block", "clean.mkv", "clean.mkv", "read TAIL 1"},
		{"r8 zeros over 1 MiB mid file", "z1m.mkv", "clean.mkv", ""},
		{"r9 truncated at 60 pct", "trunc60.mkv", "clean.mkv", ""},
		{"s1 mp4 zeros over 64 KiB mid file", "z64k.mp4", "clean_fast.mp4", ""},
		{"s2 mp4 one read error at 50 pct", "clean_fast.mp4", "clean_fast.mp4", "read 3270445 1"},
		{"s3 the file shrinks to 60 pct while it is read", "clean.mkv", "clean.mkv", "shrink 3277514 1"},
		{"s4 the audio-last file shrinks while it is read", "far.mkv", "clean.mkv", "shrink 5700000 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, logs := t.TempDir(), t.TempDir()
			src := filepath.Join(root, "movie"+filepath.Ext(tc.file))
			if err := copyBytes(filepath.Join(dir, "dmg", tc.file), src); err != nil {
				t.Fatal(err)
			}
			before := md5f(t, src)
			pristine := copiedFactsOf(t, ffprobe, filepath.Join(dir, "dmg", tc.pristine))
			source := copiedFactsOf(t, ffprobe, src)

			// The wrapper logs what the encode's ffmpeg said and its exit status, both of which
			// the engine sees only on a failure.
			stderr := filepath.Join(logs, "stderr")
			env := ""
			if f := strings.Fields(tc.shim); len(f) == 3 {
				off := f[1]
				if off == "TAIL" {
					off = os.Getenv("CS_FAULT_TAIL")
				}
				length := "4096"
				if f[0] == "shrink" {
					length = "3933017"
					if strings.HasPrefix(tc.name, "s4") {
						length = "5700000"
					}
				}
				env = fmt.Sprintf("LD_PRELOAD=%s FAULT_PATH=%s FAULT_MODE=%s FAULT_OFF=%s FAULT_LEN=%s FAULT_COUNT=%s FAULT_LOG=%s ",
					filepath.Join(dir, "shim.so"), src, f[0], off, length, f[2], filepath.Join(logs, "shim"))
			}
			wrapper := filepath.Join(logs, "ffmpeg.sh")
			script := "#!/bin/bash\n" + "env " + env + ffmpeg + " \"$@\" 2> >(tee -a " + stderr + " >&2)\nrc=$?\necho \"exit $rc\" >> " + stderr + ".rc\nexit $rc\n"
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			cfg := profileCfg(t, "library_roots:\n  - path: "+root+"\npreset: ultrafast\nmin_bitrate_kbps: 0\nstate_dir: "+t.TempDir()+"\n")
			prober := probe.New(ffmpeg, ffprobe)
			st := newTestStore(t, root)
			eng := New(cfg, prober, FFmpegEncoder{FFmpeg: wrapper, Cfg: cfg, Probe: prober,
				X265: encoder.X265ParallelismFor(2)}, st, discardLogger())
			var mu sync.Mutex
			gate := ""
			eng.Observer = func(ev Event) {
				mu.Lock()
				defer mu.Unlock()
				if ev.Status == store.Failed || ev.Status == store.Skipped {
					gate = ev.Gate
				}
			}
			if err := eng.RunOneshot(context.Background()); err != nil {
				t.Fatalf("RunOneshot: %v", err)
			}
			rows, err := st.List(context.Background(), nil, 0)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows %+v, %v", rows, err)
			}
			row, replaced := rows[0], exists(src) && md5f(t, src) != before
			for _, name := range []string{"stderr", "stderr.rc", "shim"} {
				b, _ := os.ReadFile(filepath.Join(logs, name))
				t.Logf("%s: %s", name, truncate(strings.TrimSpace(string(b)), 700))
			}
			t.Logf("RESULT|damage|%s|%s|%s|%v|%s", tc.name, row.Status, gate, replaced, row.Outcome.Reason)
			if !replaced || strings.HasPrefix(tc.shim, "shrink") {
				return
			}
			after := copiedFactsOf(t, ffprobe, src)
			damaged := false
			for i, f := range after {
				same := i < len(source) && source[i].Packets == f.Packets && (f.Kind == "video" || source[i].Payload == f.Payload)
				t.Logf("LOSS|%s|%d %s %s|pristine %d|source %d|now %d (%.2f..%.2f s)|equals source: %v", tc.name, i, f.Kind, f.Codec,
					pristine[i].Packets, source[i].Packets, f.Packets, f.First, f.End, same)
				damaged = damaged || pristine[i].Packets != f.Packets
			}
			if damaged {
				t.Errorf("ACCEPTED: the source was replaced by a file with less in it than was once there")
			}
		})
	}
}
