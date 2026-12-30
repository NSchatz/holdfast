package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/deinterlace"
	"github.com/NSchatz/holdfast/internal/downscale"
	"github.com/NSchatz/holdfast/internal/dynhdr"
	"github.com/NSchatz/holdfast/internal/interleave"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// mkSparse writes a 60 s H.264 source with sound and one subtitle track of two cues, one at its
// start and one at last, as forced subtitles are: the shape ffmpeg reads on through.
func mkSparse(t *testing.T, ffmpeg, out, last string, font bool) {
	t.Helper()
	srt := filepath.Join(t.TempDir(), "forced.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:01,000\nOne\n\n2\n00:00:"+last+",000 --> 00:00:"+last+",900\nTwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	codec := "srt"
	if filepath.Ext(out) == ".mp4" {
		codec = "mov_text"
	}
	var attach []string
	if font {
		f := filepath.Join(t.TempDir(), "a.ttf")
		if err := os.WriteFile(f, make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		attach = []string{"-attach", f, "-metadata:s:t", "mimetype=application/x-truetype-font"}
	}
	if b, err := exec.Command(ffmpeg, append(append([]string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=60:size=640x360:rate=24", "-f", "lavfi", "-i", "sine=duration=60", "-i", srt,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "8M",
		"-c:a", "aac", "-c:s", codec, "-max_interleave_delta", "0"}, attach...), "--", out)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
}

// drift is how far out of step f stores its streams.
func drift(t *testing.T, eng *Engine, f string) float64 {
	t.Helper()
	packets, err := eng.Probe.StoredPackets(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	return interleave.Worst(packets).Seconds()
}

// TestInterleave_AnEncodeWithSparseSubtitlesIsStoredInStep runs the command line a job builds
// over a source with a sparse subtitle track, and then the same command line as it was before
// the subtitles had an input of their own: the first is in step, and the second is what the gate refuses,
// with the source left as it was.
func TestInterleave_AnEncodeWithSparseSubtitlesIsStoredInStep(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, tc := range []struct {
		name, ext, last string
		font            bool
	}{
		{"last cue at the end", ".mkv", "58", false},
		{"last cue early", ".mkv", "05", false},
		{"a font", ".mkv", "05", true},
		{"mp4", ".mp4", "58", false},
	} {
		ext := tc.ext
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src, out := filepath.Join(dir, "src"+ext), filepath.Join(dir, "out"+ext)
			mkSparse(t, ffmpeg, src, tc.last, tc.font)
			eng := buildEngine(t, ffmpeg, ffprobe, dir, nil, nil)
			top := eng.Cfg.TopLevelProfile()
			plan := planFor(t, eng, src, top)

			var argv []string
			enc := FFmpegEncoder{FFmpeg: ffmpeg, Cfg: eng.Cfg, Probe: eng.Probe, Plan: plan, argvObserver: func(a []string) { argv = slices.Clone(a) }}
			if err := enc.Encode(context.Background(), src, out, nil); err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(strings.Join(argv, " "), "-i "+src); n != 2 {
				t.Errorf("the source is opened %d time(s), want 2, the second for its subtitles: %q", n, argv)
			}
			// Waiting without end would hold everything after the last cue in memory.
			if !strings.Contains(strings.Join(argv, " "), "-max_interleave_delta "+boundedWait) {
				t.Errorf("the muxer's wait is not bounded: %q", argv)
			}
			if d := drift(t, eng, out); d > 1 {
				t.Errorf("the encode is stored %.3fs out of step", d)
			}
			if ext != ".mkv" {
				return // an MP4 stores the gaps between its cues too, so it never drifts
			}

			old := filepath.Join(dir, "old.mkv")
			at := slices.Index(argv, "-max_interleave_delta")
			if at < 0 {
				t.Fatalf("the command line does not tell the muxer to wait: %q", argv)
			}
			argv[at+1], argv[len(argv)-1] = "1", old
			second := slices.Index(argv, "-i") + 2
			argv = slices.Delete(argv, second, second+2)
			for i := range argv {
				argv[i] = strings.Replace(argv[i], "1:", "0:", 1)
			}
			if b, err := exec.Command(ffmpeg, argv...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, b)
			}
			if d := drift(t, eng, old); d <= interleave.Limit {
				t.Fatalf("the fixture does not go out of step where the muxer does not wait (%.3fs): it proves nothing", d)
			}
			before := md5f(t, src)
			_, gate, class, err := eng.verifyOutput(context.Background(), src, old, top,
				targetCodecFor(eng.Cfg.TranscodeIn(top, src).Encoder), plan, deinterlace.Filter{}, downscale.Scale{})
			if err == nil || gate != GateInterleave || class != store.FailureDeterministic || !strings.Contains(err.Error(), "The source is kept") {
				t.Errorf("gate=%q class=%q err=%v, want a deterministic refusal by %q", gate, class, err, GateInterleave)
			}
			if md5f(t, src) != before {
				t.Error("the source changed under a rejected verification")
			}
		})
	}
}

// TestInterleave_OnlyASafeSourceIsOpenedTwice: the second opening is for a source that carries
// a sparse stream and is Matroska or MP4 by its own bytes, and keeps every stream in its place. A
// transport stream is never opened twice, whatever its name, nor is a leased encode's source.
func TestInterleave_OnlyASafeSourceIsOpenedTwice(t *testing.T) {
	dir := t.TempDir()
	file := func(name, head string) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(head+"........"), 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	const ebml = "\x1a\x45\xdf\xa3"
	video := probe.Stream{Index: 0, Type: probe.TypeVideo}
	sound := probe.Stream{Index: 2, Type: probe.TypeAudio}
	subs := probe.Stream{Index: 1, Type: probe.TypeSubtitle}
	picture := probe.Stream{Index: 3, Type: probe.TypeVideo, AttachedPicture: true}
	font := probe.Stream{Index: 5, Type: probe.TypeAttachment}
	all := []probe.Stream{video, subs, sound, picture, font}
	raw := &dynhdr.Prepared{RawVideo: "/w/raw", FrameRate: dynhdr.Rate{Num: 24, Den: 1}}
	attached := coverArtCarriage{attached: []matroskaPicture{{source: picture}}}
	mkv, once, bounded := file("a.mkv", ebml), " -max_interleave_delta "+unboundedWait, " -max_interleave_delta "+boundedWait
	for _, tc := range []struct {
		name, in string
		plan     EncodePlan
		want     string
	}{
		{"matroska", mkv, EncodePlan{Streams: &StreamPlan{intended: all}},
			"-i " + mkv + " -map 0:0 -map 1:1 -map 0:2 -map 1:3 -map 1:5 -c copy" + bounded},
		{"a stream dropped and the picture attached", mkv,
			EncodePlan{Streams: &StreamPlan{intended: all, dropped: []probe.Stream{{Index: 4}}}, coverArt: attached},
			"-i " + mkv + " -map 0:0 -map 1:1 -map 0:2 -map 1:5 -c copy" + bounded},
		{"a converted profile 7 source", mkv, EncodePlan{Streams: &StreamPlan{intended: all}, dynamic: raw, coverArt: attached},
			"-f hevc -framerate 24/1 -i /w/raw -i " + mkv + " -map 1:v:0 -map 2:1 -map 0:2 -map 2:5 -c copy" + bounded},
		{"mp4", file("a.mp4", "\x00\x00\x00\x20ftyp"), EncodePlan{Streams: &StreamPlan{intended: []probe.Stream{video, subs}}},
			"-i " + filepath.Join(dir, "a.mp4") + " -map 0:0 -map 1:1 -c copy" + bounded},
		{"a transport stream named .mkv", file("ts.mkv", "\x47\x40\x11\x10"), EncodePlan{Streams: &StreamPlan{intended: all}},
			"-map 0 -map -0:d? -c copy" + once},
		{"a font and no subtitles", mkv, EncodePlan{Streams: &StreamPlan{intended: []probe.Stream{video, sound, font}}},
			"-i " + mkv + " -map 0:0 -map 0:2 -map 1:5 -c copy" + bounded},
		{"a picture written from its own file", mkv,
			EncodePlan{Streams: &StreamPlan{intended: []probe.Stream{video, sound, picture}}, coverArt: attached},
			"-map 0 -map -0:d? -map -0:3 -c copy" + bounded},
		{"nothing sparse", mkv, EncodePlan{Streams: &StreamPlan{intended: []probe.Stream{video, sound}}},
			"-map 0 -map -0:d? -c copy" + bounded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.plan
			body := p.Streams.MapArgs()
			if len(p.coverArt.attached) > 0 {
				body = p.Streams.MapArgsWithoutPictures()
			}
			if p.dynamic != nil {
				body = append(p.dynamic.InputArgs(), convertedMapArgs(p.Streams, true)...)
			}
			body = append(body, "-c", "copy")
			if got := strings.Join(p.inStep(tc.in, body), " "); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
	p := &EncodePlan{Streams: &StreamPlan{intended: all}}
	if got := strings.Join(p.inStepOnce([]string{"-c", "copy"}), " "); got != "-c copy"+once {
		t.Errorf("a leased encode: %q", got)
	}
}

// TestInterleave_AListingThatCannotBeReadIsTransient: no listing is no verdict on the file.
func TestInterleave_AListingThatCannotBeReadIsTransient(t *testing.T) {
	ffmpeg, _ := tools(t)
	eng := buildEngine(t, ffmpeg, filepath.Join(t.TempDir(), "no-ffprobe"), t.TempDir(), nil, nil)
	if class, err := eng.interleaved(context.Background(), "x.mkv"); err == nil || class != store.FailureTransient {
		t.Errorf("class=%q err=%v, want a transient refusal", class, err)
	}
}
