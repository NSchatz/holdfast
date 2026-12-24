package engine

// Which frame of the source the perceptual gate compares each frame of the output with
// (docs/design/quality-gate.md#pairing), on whole passes through real libvmaf. The other container
// and timing cases run with the gate off (baseCfg), so only these see it refuse a faithful encode,
// or pass one whose pictures are out of their places.

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// scored turns the perceptual gate on at the shipped floors, over an encode well clear of them.
func scored(c *config.Config) {
	c.VmafEnable, c.MinVmaf, c.VmafMinPool, c.VmafMinChroma, c.CRF = boolPtr(true), 95, 60, 30, 10
}

// mkMoving writes a 48-frame H.264 picture at 23.976 fps, whose frames do not fall on the whole
// milliseconds Matroska stores. lead is what goes in front of the picture's input and rest what
// follows it: other inputs, and which streams are written how.
func mkMoving(t *testing.T, ffmpeg, path string, lead []string, rest ...string) {
	t.Helper()
	args := append([]string{"-hide_banner", "-loglevel", "error", "-y"}, lead...)
	args = append(args, "-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=24000/1001")
	args = append(args, rest...)
	ff(t, ffmpeg, append(args, "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "12M", "-pix_fmt", "yuv420p", "--", path)...)
}

// TestPairing_AFaithfulEncodeIsDoneWhateverClockItsFileKeeps: holdfast's own encode, scored against
// its source, where the two files do not count time alike. In the first, every frame time is
// rounded to a millisecond on the way into Matroska. In the second, the audio track that starts
// before the picture is left out, so the output's container starts 30 ms later than the source's.
// Neither moved a frame of the picture.
func TestPairing_AFaithfulEncodeIsDoneWhateverClockItsFileKeeps(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, tc := range []struct {
		name, file string
		make       func(t *testing.T, path string)
		configure  func(*config.Config)
	}{
		{"a 23.976 fps MP4 written to Matroska", "movie.mp4",
			func(t *testing.T, path string) { mkMoving(t, ffmpeg, path, nil) },
			func(c *config.Config) { c.ContainerExt = "mkv" }},
		{"the audio track that starts first is not in audio_languages", "movie.mkv",
			func(t *testing.T, path string) {
				mkMoving(t, ffmpeg, path, []string{"-itsoffset", "0.083"},
					"-f", "lavfi", "-i", "sine=duration=2", "-itsoffset", "0.030", "-f", "lavfi", "-i", "sine=duration=2",
					"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:a", "flac",
					"-metadata:s:a:0", "language=jpn", "-metadata:s:a:1", "language=eng")
			},
			func(c *config.Config) { c.AudioLanguages = []string{"eng"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.make(t, filepath.Join(root, tc.file))
			st, _ := timingRun(t, ffmpeg, ffprobe, root, nil, func(c *config.Config) {
				scored(c)
				tc.configure(c)
			})
			row := onlyRow(t, st)
			if row.Status != store.Done {
				t.Fatalf("row %s %q, want done", row.Status, row.Outcome.Reason)
			}
			if m := row.Outcome.VmafMean; m == nil || *m < 95 {
				t.Errorf("the row records a VMAF mean of %v, want a score of at least 95", m)
			}
		})
	}
}

// TestPairing_AnOutputWithItsPicturesOutOfPlaceIsRefused: two outputs that every other check
// passes, the timing check included, because each presents the source's number of frames at the
// source's own intervals. In the first the first picture is lost and the last one shown twice. Each
// picture it does carry is shown when the source shows it, so pairing by time scores it as
// faithful. The second is a faithful encode whose pictures are timed in the order the file stores
// them, so its B-frames are shown out of order, and pairing by a plain count scores it as perfect.
func TestPairing_AnOutputWithItsPicturesOutOfPlaceIsRefused(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	encode := func(ctx context.Context, in, out string, vf ...string) error {
		return exec.CommandContext(ctx, ffmpeg, append(append([]string{"-hide_banner", "-loglevel", "error", "-y", "-i", in,
			"-map", "0", "-c", "copy"}, vf...), "-c:v", "libx265", "-preset", "ultrafast", "-crf", "10",
			"-x265-params", "log-level=error", "-pix_fmt", "yuv420p10le", "-fps_mode", "passthrough",
			"-enc_time_base:v", "demux", "-f", "matroska", "--", out)...).Run()
	}
	for _, tc := range []struct {
		name string
		enc  EncoderFunc
	}{
		{"the first picture is lost and the last one shown twice",
			func(ctx context.Context, in, out string, _ *probe.VideoProps) error {
				return encode(ctx, in, out, "-vf", "trim=start_frame=1,tpad=stop=1:stop_mode=clone")
			}},
		{"every picture is timed in the order it is stored",
			func(ctx context.Context, in, out string, _ *probe.VideoProps) error {
				faithful := filepath.Join(t.TempDir(), "faithful.mkv")
				if err := encode(ctx, in, faithful); err != nil {
					return err
				}
				var times []string
				for i, at := range positions(timesOf(t, ffprobe, faithful)) {
					times = append(times, "eq(N,"+strconv.Itoa(i)+")*"+strconv.FormatInt(at, 10))
				}
				return exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", faithful,
					"-map", "0", "-c", "copy", "-bsf:v", "setts=pts='"+strings.Join(times, "+")+"'",
					"-f", "matroska", "--", out).Run()
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "movie.mkv")
			// The sound starts the container, so a picture that starts late starts late in the file.
			mkMoving(t, ffmpeg, src, nil, "-f", "lavfi", "-i", "sine=duration=2", "-c:a", "flac")
			before := md5f(t, src)
			st, events := timingRun(t, ffmpeg, ffprobe, root, tc.enc, scored)

			if md5f(t, src) != before {
				t.Fatal("the source changed: it was replaced by an output whose pictures are not in the source's places")
			}
			if row := onlyRow(t, st); row.Status != store.Failed || row.Outcome.VmafMean == nil {
				t.Fatalf("row %s %q with a VMAF mean of %v, want failed on a measured score",
					row.Status, row.Outcome.Reason, row.Outcome.VmafMean)
			}
			for _, ev := range events {
				if ev.Status == store.Failed && ev.Gate != GateVmafMean {
					t.Errorf("refused at the gate %q, want %q: this case is about what the perceptual gate sees", ev.Gate, GateVmafMean)
				}
			}
		})
	}
}
