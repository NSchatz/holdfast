package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/procwatch"
	"github.com/NSchatz/holdfast/internal/store"
)

// quickLooks is a watch that looks often and never calls an encode of these tests stuck.
var quickLooks = procwatch.Options{Every: 50 * time.Millisecond}

// pacedFFmpeg is the real ffmpeg, reading a source at twice its own speed: how much of the film is
// encoded between two looks then depends on the film and not on the machine.
func pacedFFmpeg(t *testing.T, ffmpeg string) string {
	t.Helper()
	real, err := exec.LookPath(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "paced-ffmpeg")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("#!/bin/sh\nexec '%s' -readrate 2 \"$@\"\n", real)), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// encodeAround is the production encoder with something done around each encode, while its working file
// is the test's to look at.
type encodeAround struct {
	FFmpegEncoder
	around func(out string, encode func() error) error
}

func (e encodeAround) ForProfile(p config.Profile) Encoder {
	e.FFmpegEncoder = e.FFmpegEncoder.ForProfile(p).(FFmpegEncoder)
	return e
}

func (e encodeAround) ForStreamPlan(p *StreamPlan) Encoder {
	e.FFmpegEncoder = e.FFmpegEncoder.ForStreamPlan(p).(FFmpegEncoder)
	return e
}

func (e encodeAround) ForEncodePlan(p *EncodePlan) Encoder {
	e.FFmpegEncoder = e.FFmpegEncoder.ForEncodePlan(p).(FFmpegEncoder)
	return e
}

func (e encodeAround) EncodeWithProgress(ctx context.Context, in, out string, props *probe.VideoProps, sink ProgressSink) error {
	return e.around(out, func() error { return e.FFmpegEncoder.EncodeWithProgress(ctx, in, out, props, sink) })
}

// TestTooLarge_ANoisyFilmAtALowQualityNumberIsStoppedEarly: a noisy film whose output passes the
// source's size a quarter of the way in is not encoded to its end. The job is the size gate's
// rejection, final at the first attempt, and nothing is left behind.
func TestTooLarge_ANoisyFilmAtALowQualityNumberIsStoppedEarly(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi",
		"-i", "testsrc2=duration=24:size=160x120:rate=10,noise=alls=60:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "40", "-pix_fmt", "yuv420p", "--", src)
	before := s0157Identify(t, src)

	cfg := baseCfg(d)
	cfg.CRF = 4
	encodes, encoded := 0, 0
	enc := encodeAround{
		FFmpegEncoder: FFmpegEncoder{FFmpeg: pacedFFmpeg(t, ffmpeg), Cfg: cfg, Probe: probe.New(ffmpeg, ffprobe),
			X265: encoder.X265Parallelism{Pools: 2, FrameThreads: 1}, stall: quickLooks},
		around: func(out string, encode func() error) error {
			err := encode()
			encodes++
			encoded = frameCount(t, ffprobe, out)
			return err
		},
	}
	eng := buildEngine(t, ffmpeg, ffprobe, d, enc, func(c *config.Config) { c.CRF = 4 })
	eng.Observer = func(Event) {}
	for range 2 {
		if err := eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	o, status, ok := outcomeFor(t, eng.Store.(*testStore), src)
	total := frameCount(t, ffprobe, src)
	t.Logf("%d of %d frames were encoded: %s", encoded, total, o.Reason)
	if encoded == 0 || encoded > total/2 {
		t.Error("want some of the frames and no more than half")
	}
	if encodes != 1 {
		t.Errorf("two scans encoded the film %d times, want once", encodes)
	}
	if !ok || status != store.Failed || o.FailureClass != store.FailureDeterministic {
		t.Fatalf("%v, status %q, class %q, reason %q; want failed and final", ok, status, o.FailureClass, o.Reason)
	}
	if !strings.Contains(o.Reason, "size-increase reject") || !strings.Contains(o.Reason, "stopped early") {
		t.Errorf("reason %q, want the size gate's, stopped early", o.Reason)
	}
	if after := s0157Identify(t, src); after != before {
		t.Errorf("the source changed: %+v, was %+v", after, before)
	}
	if left := listDir(t, d); len(left) != 1 {
		t.Errorf("the library holds %v, want the source alone", left)
	}
}

// TestLargestAccepted_IsTheSizeGatesOwnRule: the one size the gate and the watch share is the last one
// that the rule beside min_savings_percent in config.example.yaml lets through. A source whose size is
// not known has none.
func TestLargestAccepted_IsTheSizeGatesOwnRule(t *testing.T) {
	for percent := range 100 {
		prof := config.Profile{MinSavingsPercent: percent}
		for _, sin := range []int64{1, 2, 3, 99, 100, 101, 1000, 4097, 1032970, 8_589_934_597, 1<<45 + 1} {
			accepts := func(sout int64) bool {
				return float64(sout) <= float64(sin)*(1-float64(percent)/100.0) && sout < sin
			}
			if most := largestAccepted(sin, prof); !accepts(most) || accepts(most+1) {
				t.Errorf("a source of %d bytes at %d%%: %d is not the largest size accepted", sin, percent, most)
			}
		}
		if most := largestAccepted(0, prof); most >= 0 {
			t.Errorf("a source of unknown size at %d%%: %d, want nothing accepted", percent, most)
		}
	}
}

// padMP4 makes an MP4 exactly size bytes long, in one write, with an atom that every reader skips.
func padMP4(path string, size int64) error {
	n := size - probe.FileSize(path)
	if n < 8 {
		return fmt.Errorf("%s would need %d more bytes to have %d, and an atom has 8 at least", path, n, size)
	}
	atom := binary.BigEndian.AppendUint32(nil, uint32(n))
	atom = append(append(atom, "free"...), make([]byte, n-8)...)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(atom)
	return errors.Join(err, f.Close())
}

// TestTooLarge_TheWatchAndTheGateHaveOneLimit: an output of exactly the size the gate accepts is
// swapped in, however often it was looked at while ffmpeg ran. One byte more is refused: by the gate,
// in the words it always had, once ffmpeg has finished, and by the watch while it runs. Each encode is
// a real one, padded to its size.
func TestTooLarge_TheWatchAndTheGateHaveOneLimit(t *testing.T) {
	const byTheGate = "size-increase reject (in=%dB out=%dB min_savings=20%%)"
	const early = ": stopped early, 1.0s into the film of 2.0s, because the unfinished output was already over the %dB this gate accepts"
	for _, tc := range []struct {
		name   string
		over   int64 // how far over the limit the output is
		script s0157Script
		every  time.Duration
		remux  bool
		early  bool
	}{
		{name: "exactly at the limit, looked at ten times", script: s0157Script{Hold: "500ms"}},
		{name: "one byte over, finished before the first look", over: 1, script: s0157Script{Hold: "0s"}, every: time.Hour},
		{name: "one byte over, finished as it was asked to stop", over: 1, script: s0157Script{TermExit0: true}},
		{name: "one byte over, still running", over: 1, script: s0157Script{Report: true}, early: true},
		{name: "one byte over, still running, a remux", over: 1, script: s0157Script{Report: true}, remux: true, early: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := s0157Setup(t, nil, MemoryBound{}, func(c *config.Config) {
				c.ContainerExt, c.MinSavingsPercent, c.RemuxOnly = "mp4", 20, &tc.remux
			})
			before := s0157Identify(t, r.src)
			limit := before.size * 80 / 100
			tc.script.EncodeFirst, tc.script.PadTo = true, limit+tc.over
			enc := r.eng.Enc.(FFmpegEncoder)
			enc.FFmpeg, enc.stall = s0157StandIn(t, &tc.script), quickLooks
			if tc.every > 0 {
				enc.stall.Every = tc.every
			}
			r.eng.Enc = enc
			r.process(t)

			j := r.row(t)
			if tc.over == 0 {
				if size := probe.FileSize(filepath.Join(r.root, "movie.mp4")); j.Status != store.Done || size != limit {
					t.Fatalf("status %q (%s), a new file of %d bytes; want done with %d", j.Status, j.Outcome.Reason, size, limit)
				}
				return
			}
			want := fmt.Sprintf(byTheGate, before.size, limit+tc.over)
			if tc.early {
				want += fmt.Sprintf(early, limit)
			}
			if want = failureReason(store.FailureDeterministic, want); j.Status != store.Failed || j.Outcome.Reason != want {
				t.Errorf("status %q, reason %q; want failed with %q", j.Status, j.Outcome.Reason, want)
			}
			if j.Outcome.FailureClass != store.FailureDeterministic {
				t.Errorf("failure class %q, want %q", j.Outcome.FailureClass, store.FailureDeterministic)
			}
			if ev := r.failedEvent(t); ev.Gate != GateSize {
				t.Errorf("the failed event names gate %q, want %q", ev.Gate, GateSize)
			}
			r.assertSourceUntouched(t, before)
		})
	}
}

// TestTooLarge_AHardwareEncodeIsNotRunAgainInSoftware: under hw_fallback software, a hardware encode
// that was ended for its size has not failed, so nothing else is tried: not now, and not by a later
// scan.
func TestTooLarge_AHardwareEncodeIsNotRunAgainInSoftware(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d, bin := t.TempDir(), t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, ffmpeg, src, "8M")
	stub, log := filepath.Join(bin, "ffmpeg"), filepath.Join(bin, "encodes.log")
	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do out=$a; done\necho x >> '%s'\nhead -c %d /dev/zero > \"$out\"\nexec sleep 300\n",
		log, probe.FileSize(src))
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	eng := buildEngine(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) {
		c.Encoder, c.HWFallback = "vaapi", config.HWFallbackSoftware
		cfg = *c
	})
	eng.Enc = FFmpegEncoder{FFmpeg: stub, Cfg: cfg, Probe: probe.New(ffmpeg, ffprobe), stall: quickLooks}
	eng.Hardware = Hardware{"vaapi": usable(true, true)}
	for range 2 {
		if err := eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	o, status, ok := outcomeFor(t, eng.Store.(*testStore), src)
	if !ok || status != store.Failed || o.Encoder != "vaapi" || !strings.Contains(o.Reason, ": stopped early, because ") {
		t.Errorf("%v %q encoder %q reason %q, want failed with vaapi, stopped early", ok, status, o.Encoder, o.Reason)
	}
	if n := len(readLines(t, log)); n != 1 {
		t.Errorf("%d encodes ran, want 1", n)
	}
}

// TestTooLarge_AnEncodeNoGateJudgesHasNoLimit: a start-time probe encodes a clip without a plan, and
// what it writes may be any size.
func TestTooLarge_AnEncodeNoGateJudgesHasNoLimit(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	src, out := filepath.Join(d, "clip.mkv"), filepath.Join(d, "out.mkv")
	mkH264(t, ffmpeg, src, "8M")
	enc := FFmpegEncoder{Cfg: baseCfg(d), Probe: probe.New(ffmpeg, ffprobe), stall: quickLooks}
	enc.FFmpeg = filepath.Join(t.TempDir(), "ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do out=$a; done\nhead -c %d /dev/zero > \"$out\"\nexec sleep 0.5\n",
		2*probe.FileSize(src))
	if err := os.WriteFile(enc.FFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(context.Background(), src, out, nil); err != nil {
		t.Errorf("the encode was not left to finish: %v", err)
	}
}

// TestTooLarge_ALeftoverAtTheWorkingPathEndsNothing: a file an earlier run left at the working path,
// where it could not be removed, is there until ffmpeg opens its output. However large, it is not this
// encode's, and the job is done.
func TestTooLarge_ALeftoverAtTheWorkingPathEndsNothing(t *testing.T) {
	r := s0157Setup(t, &s0157Script{Hold: "500ms", Then: "exec"}, MemoryBound{}, nil)
	enc := r.eng.Enc.(FFmpegEncoder)
	enc.stall = quickLooks
	r.eng.Enc = encodeAround{FFmpegEncoder: enc, around: func(out string, encode func() error) error {
		if err := os.WriteFile(out, make([]byte, 2*probe.FileSize(r.src)), 0o644); err != nil {
			t.Error(err)
		}
		return encode()
	}}
	r.process(t)
	if j := r.row(t); j.Status != store.Done {
		t.Errorf("status %q (%s), want done", j.Status, j.Outcome.Reason)
	}
}

// TestTooLarge_NoContainerShortensItsFile: the file ffmpeg writes only ever grows, in every container
// an encode can write and in an MP4 whose index is moved to the front at the end. That is what makes
// an unfinished file over the limit a proof.
func TestTooLarge_NoContainerShortensItsFile(t *testing.T) {
	ffmpeg, _ := tools(t)
	side := t.TempDir()
	// Three streams between them fit every container in the table, a few MB each.
	sources := []string{filepath.Join(side, "h264.mkv"), filepath.Join(side, "mpeg4.avi"), filepath.Join(side, "vp8.webm")}
	for i, codec := range [][]string{
		{"libx264", "-preset", "ultrafast", "-qp", "10"},
		{"mpeg4", "-q:v", "1"},
		{"libvpx", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "20M"},
	} {
		args := append([]string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi",
			"-i", "testsrc2=duration=3:size=320x240:rate=10,noise=alls=80:allf=t", "-c:v"}, codec...)
		ff(t, ffmpeg, append(args, "-pix_fmt", "yuv420p", "--", sources[i])...)
	}
	muxers := map[string][]string{"mp4 with its index in front": {"-f", "mp4", "-movflags", "+faststart"}}
	for ext, container := range outputContainers {
		muxers[ext] = container.args()
	}
	for name, muxer := range muxers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := filepath.Join(t.TempDir(), "out")
			for _, source := range sources {
				args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
					"-readrate", "4", "-i", source, "-c", "copy"}, muxer...)
				cmd := exec.Command(ffmpeg, append(args, "--", out)...)
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				ended := make(chan error, 1)
				go func() { ended <- cmd.Wait() }()
				sizes := []int64{0}
				look := func() {
					if size := probe.FileSize(out); size != sizes[len(sizes)-1] {
						sizes = append(sizes, size)
					}
				}
				var err error
				for running := true; running; look() {
					select {
					case err = <-ended:
						running = false
					case <-time.After(time.Millisecond):
					}
				}
				if err != nil { // the container does not take this stream
					_ = os.Remove(out)
					continue
				}
				for i, size := range sizes[1:] {
					if size < sizes[i] {
						t.Fatalf("the file went from %d bytes to %d: %v", sizes[i], size, sizes)
					}
				}
				if len(sizes) < 4 {
					t.Errorf("only the sizes %v were seen, too few to say anything", sizes)
				}
				return
			}
			t.Error("no stream this test writes fits the container, so nothing is known about it")
		})
	}
}
