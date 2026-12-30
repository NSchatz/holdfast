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
	"github.com/NSchatz/holdfast/internal/interleave"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// mkSparse writes a 60 s H.264 source with sound and one subtitle track whose two cues are at
// its start and its end, as forced subtitles are: the shape ffmpeg stops waiting for.
func mkSparse(t *testing.T, ffmpeg, out string) {
	t.Helper()
	srt := filepath.Join(t.TempDir(), "forced.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:01,000\nOne\n\n2\n00:00:58,000 --> 00:00:59,000\nTwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	codec := "srt"
	if filepath.Ext(out) == ".mp4" {
		codec = "mov_text"
	}
	if b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=60:size=640x360:rate=24", "-f", "lavfi", "-i", "sine=duration=60", "-i", srt,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "8M",
		"-c:a", "aac", "-c:s", codec, "-max_interleave_delta", "0", "--", out).CombinedOutput(); err != nil {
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
// the muxer was told to wait: the first is in step, and the second is what the gate refuses,
// with the source left as it was.
func TestInterleave_AnEncodeWithSparseSubtitlesIsStoredInStep(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, ext := range []string{".mkv", ".mp4"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			src, out := filepath.Join(dir, "src"+ext), filepath.Join(dir, "out"+ext)
			mkSparse(t, ffmpeg, src)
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

// TestInterleave_OnlyASafeSourceIsOpenedTwice: the second opening is for a Matroska or MP4
// source that carries subtitles, keeps every stream in its place, and is never on a transport
// stream, whose times ffmpeg places by the streams the input is read for.
func TestInterleave_OnlyASafeSourceIsOpenedTwice(t *testing.T) {
	video := probe.Stream{Index: 0, Type: probe.TypeVideo}
	sound := probe.Stream{Index: 2, Type: probe.TypeAudio}
	subs := probe.Stream{Index: 1, Type: probe.TypeSubtitle}
	for _, tc := range []struct{ name, in, want string }{
		{"matroska", "/m/a.MKV", "-i /m/a.MKV -map 0:0 -map 1:1 -map 0:2 -c copy"},
		{"transport stream", "/m/a.ts", "-map 0 -map -0:d? -c copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &EncodePlan{Streams: &StreamPlan{intended: []probe.Stream{video, subs, sound}}}
			body := append(p.Streams.MapArgs(), "-c", "copy")
			if got := strings.Join(p.subtitlesFromOwnInput(tc.in, body), " "); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
	p := &EncodePlan{Streams: &StreamPlan{intended: []probe.Stream{video, sound}}}
	if got := strings.Join(p.subtitlesFromOwnInput("/m/a.mkv", p.Streams.MapArgs()), " "); got != "-map 0 -map -0:d?" {
		t.Errorf("a source without subtitles is opened twice: %q", got)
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
