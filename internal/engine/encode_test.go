package engine

// Direct proof that FFmpegEncoder.Encode assembles the args TRANSCODE-3 promises
// (colour propagation, derived pix_fmt, -fps_mode passthrough) - asserted against
// the actual argv ffmpeg receives, via a capturing fake "ffmpeg" wrapper script.
// This is a stronger anti-advisory proof for -fps_mode passthrough specifically
// than an end-to-end packet-count comparison: this build of ffmpeg already
// defaults to passthrough-like behaviour for many inputs, so a packet-count
// fixture alone would not reliably RED if the flag were dropped - inspecting the
// literal command line does.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/probe"
)

// captureFFmpeg writes a fake "ffmpeg" shell script to dir that logs its argv to
// argvLog (one arg per line, invocations separated by "---") and then delegates to
// the real ffmpeg so the encode still produces a valid output file (verifyOutput
// isn't exercised by these tests, but a real output keeps the fixture honest).
func captureFFmpeg(t *testing.T, dir, realFFmpeg string) (fakeFFmpeg, argvLog string) {
	t.Helper()
	fakeFFmpeg = filepath.Join(dir, "fake-ffmpeg.sh")
	argvLog = filepath.Join(dir, "argv.log")
	script := "#!/bin/sh\n" +
		"{\n" +
		"  for a in \"$@\"; do printf '%s\\n' \"$a\"; done\n" +
		"  printf -- '---\\n'\n" +
		"} >> \"" + argvLog + "\"\n" +
		"exec \"" + realFFmpeg + "\" \"$@\"\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return fakeFFmpeg, argvLog
}

func readArgv(t *testing.T, argvLog string) []string {
	t.Helper()
	b, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	// Only the first invocation matters for these tests.
	first := strings.SplitN(string(b), "---\n", 2)[0]
	var args []string
	for _, l := range strings.Split(first, "\n") {
		if l != "" {
			args = append(args, l)
		}
	}
	return args
}

func hasArgPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

// TestEncode_FpsModePassthroughWired proves -fps_mode passthrough and -enc_time_base:v demux
// are present on every CPU encode invocation. REDS if either is ever dropped from
// FFmpegEncoder.Encode - a VFR source would otherwise silently be forced to CFR, or have its
// timestamps rounded onto the frame rate the demuxer guessed (docs/design/encode-plan.md#timestamps).
func TestEncode_FpsModePassthroughWired(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")

	fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
	cfg := baseCfg(d)
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	if err := enc.Encode(context.Background(), src, out, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	args := readArgv(t, argvLog)
	if !hasArgPair(args, "-fps_mode", "passthrough") {
		t.Errorf("ffmpeg argv missing -fps_mode passthrough: %v", args)
	}
	if !hasArgPair(args, "-enc_time_base:v", "demux") {
		t.Errorf("ffmpeg argv missing -enc_time_base:v demux: %v", args)
	}
}

// TestEncode_SingleVideoStreamArgvUnchanged is the no-regression half of the
// attached-picture work, and it is asserted against the literal command line because
// that is the only way to prove an ABSENCE: a source carrying one video stream - every
// ordinary file in a library - must get the argv this encoder has always built, with no
// per-stream copy option added to it.
//
// The second arm is what stops the first from being vacuous. "No -c:v:N option appears"
// is satisfied trivially by an encoder that can never emit one, so the identical encoder
// over a source that DOES carry an attached picture must emit exactly `-c:v:1 copy` -
// and only then does its absence above mean anything.
func TestEncode_SingleVideoStreamArgvUnchanged(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)

	t.Run("one video stream", func(t *testing.T) {
		d := t.TempDir()
		src := filepath.Join(d, "movie.mkv")
		mkH264(t, realFFmpeg, src, "3M")

		fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
		cfg := baseCfg(d)
		prober := probe.New(realFFmpeg, realFFprobe)
		enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

		out := filepath.Join(d, "out.mkv")
		if err := enc.Encode(context.Background(), src, out, nil); err != nil {
			t.Fatalf("Encode: %v", err)
		}
		args := readArgv(t, argvLog)

		// The graded property, in its own words: no per-stream video option at all.
		for i, a := range args {
			if strings.HasPrefix(a, "-c:v:") {
				t.Errorf("argv[%d] = %q - a single-video-stream source must get no per-stream "+
					"copy option: %v", i, a, args)
			}
		}
		// And the whole command line is the one that predates attached pictures being
		// handled at all. A legitimate change to the encoder's argv updates this list;
		// an accidental one reds here, which is the point of writing it out.
		want := []string{
			"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
			"-i", src,
			"-map", "0", "-map", "-0:d?",
			"-c", "copy", "-c:v", "libx265",
			"-pix_fmt", "yuv420p10le",
			"-color_range", "tv",
			"-fps_mode", "passthrough",
			"-enc_time_base:v", "demux",
			"-preset", "ultrafast",
			"-crf", "22",
			"-x265-params", "log-level=error",
			"-f", "matroska",
			"-max_muxing_queue_size", "128", "-muxing_queue_data_threshold", "52428800",
			"-thread_queue_size", "8", "-max_interleave_delta", "0",
			"--", out,
		}
		if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("the single-video-stream argv changed.\n got: %v\nwant: %v", args, want)
		}
	})

	t.Run("an attached picture does get its own copy option", func(t *testing.T) {
		d := t.TempDir()
		src := filepath.Join(d, "movie.mp4")
		mkMP4WithCoverArt(t, realFFmpeg, realFFprobe, src, "3M")

		fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
		cfg := baseCfg(d)
		prober := probe.New(realFFmpeg, realFFprobe)
		enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

		out := filepath.Join(d, "out.mp4")
		if err := enc.Encode(context.Background(), src, out, nil); err != nil {
			t.Fatalf("Encode: %v", err)
		}
		args := readArgv(t, argvLog)
		if !hasArgPair(args, "-c:v:1", "copy") {
			t.Fatalf("argv missing -c:v:1 copy for the attached picture at v:1: %v", args)
		}
		// It must OVERRIDE the blanket -c:v, so it has to come after it.
		blanket, perStream := -1, -1
		for i, a := range args {
			if a == "-c:v" && blanket < 0 {
				blanket = i
			}
			if a == "-c:v:1" {
				perStream = i
			}
		}
		if blanket < 0 || perStream < blanket {
			t.Errorf("-c:v:1 (at %d) must come after the blanket -c:v (at %d), which is what it "+
				"overrides: %v", perStream, blanket, args)
		}
	})
}

// TestEncode_ColorArgsWiredForHDR10 proves DeriveColorArgs' output actually reaches
// the ffmpeg command line (both the -color_* flags and the x265-params colour
// suffix) for an HDR10 source. REDS if the colour-args wiring in Encode is removed
// or the x265Color suffix stops being appended.
func TestEncode_ColorArgsWiredForHDR10(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264HDR10(t, realFFmpeg, src, "3M")

	fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
	cfg := baseCfg(d)
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	if err := enc.Encode(context.Background(), src, out, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	args := readArgv(t, argvLog)
	if !hasArgPair(args, "-color_primaries", "bt2020") {
		t.Errorf("ffmpeg argv missing -color_primaries bt2020: %v", args)
	}
	if !hasArgPair(args, "-color_trc", "smpte2084") {
		t.Errorf("ffmpeg argv missing -color_trc smpte2084: %v", args)
	}
	found := false
	for _, a := range args {
		if strings.Contains(a, "master-display=") && strings.Contains(a, "max-cll=") {
			found = true
		}
	}
	if !found {
		t.Errorf("ffmpeg argv missing x265-params master-display/max-cll: %v", args)
	}
}

// TestEncode_PixFmtAutoDerivesFromSource proves the "auto" PixelFormat sentinel
// actually derives the output -pix_fmt from the source (not a fixed default). REDS
// if PixelFormatAuto()'s wiring into Encode is removed.
func TestEncode_PixFmtAutoDerivesFromSource(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264Chroma422(t, realFFmpeg, src, "3M")

	fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
	cfg := baseCfg(d)
	cfg.PixelFormat = "auto"
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	if err := enc.Encode(context.Background(), src, out, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	args := readArgv(t, argvLog)
	if !hasArgPair(args, "-pix_fmt", "yuv422p10le") {
		t.Errorf("ffmpeg argv missing -pix_fmt yuv422p10le (auto-derived from 4:2:2 source): %v", args)
	}
}

// TestEncode_ExoticPixFmtRefusesToEncode is the encoder-side defence-in-depth
// backstop: even if the engine's skip guard were bypassed, Encode itself must
// refuse an unrecognized/exotic source pix_fmt rather than silently subsampling.
func TestEncode_ExoticPixFmtRefusesToEncode(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	// yuv411p (4:1:1, via ffv1 - libx264/libx265 don't support it, so ffv1 is the
	// only way to actually land this pix_fmt on disk) is not 4:2:0/4:2:2/4:4:4 ->
	// DerivePixFmt returns ok=false.
	ff(t, realFFmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi",
		"-i", "testsrc2=duration=1:size=320x240:rate=10",
		"-c:v", "ffv1", "-pix_fmt", "yuv411p", "--", src)

	cfg := baseCfg(d)
	cfg.PixelFormat = "auto"
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: realFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	err := enc.Encode(context.Background(), src, out, nil)
	if err == nil {
		t.Fatal("Encode succeeded on an exotic pix_fmt source - should have refused")
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Error("Encode wrote an output despite refusing the exotic pix_fmt")
	}
}

// TestEncode_RefusesASourceWhoseVideoStreamShapeIsNotEstablished is the second
// encoder-side backstop and the same shape as the one above. The engine's source-shape
// guard skips a file whose video streams ffprobe could not establish; if that guard were
// ever bypassed - or this EXPORTED encoder called directly, in which case it builds its
// own snapshot - Encode must refuse rather than encode on a guess about whether one of
// those streams is artwork that has to be carried unencoded rather than re-encoded.
//
// The fake ffprobe refuses exactly the stream-shape question and hands every other one to
// the real binary, so the encode reaches this backstop with a derived pix_fmt and colour
// tags in hand: what it refuses is the unknown shape and nothing else.
func TestEncode_RefusesASourceWhoseVideoStreamShapeIsNotEstablished(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")

	blind := delegatingFFprobe(t, d, realFFprobe, probe.VideoStreamEntries, "")
	cfg := baseCfg(d)
	enc := FFmpegEncoder{FFmpeg: realFFmpeg, Cfg: cfg, Probe: probe.New(realFFmpeg, blind)}

	out := filepath.Join(d, "out.mkv")
	err := enc.Encode(context.Background(), src, out, nil)
	if err == nil {
		t.Fatal("Encode succeeded on a source whose video-stream shape ffprobe could not establish - " +
			"an unknown shape must fail safe, not default to the common one")
	}
	if !strings.Contains(err.Error(), "video streams") {
		t.Errorf("the refusal does not say what could not be established: %v", err)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Error("Encode wrote an output despite refusing the unestablished stream shape")
	}

	// Anti-vacuity: the same encoder over the same source with a WORKING probe encodes.
	// Without it, a refusal caused by anything else about this fixture would read as proof.
	working := FFmpegEncoder{FFmpeg: realFFmpeg, Cfg: cfg, Probe: probe.New(realFFmpeg, realFFprobe), X265: oneFrameThread}
	control := filepath.Join(d, "control.mkv")
	if cerr := working.Encode(context.Background(), src, control, nil); cerr != nil {
		t.Fatalf("the control encode failed, so the refusal above proves nothing: %v", cerr)
	}
}

// TestEncode_UnknownEncoderErrors proves Encode refuses an unrecognized
// Cfg.Encoder rather than silently falling back to any default codec.
func TestEncode_UnknownEncoderErrors(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")

	cfg := baseCfg(d)
	cfg.Encoder = "not_a_real_encoder"
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: realFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	if err := enc.Encode(context.Background(), src, out, nil); err == nil {
		t.Fatal("Encode succeeded with an unknown encoder key - should have refused")
	}
}

// TestEncode_SVTAV1WiresCodecColorAndPreset proves the SVT-AV1 path selects the
// correct ffmpeg codec, still applies the universal -color_*/-fps_mode passthrough
// args, uses the numeric preset mapping, and - critically - does NOT append
// x265-params (that mechanism is libx265-only; AV1 HDR10 static-metadata carriage
// is out of scope, see encode.go's buildArgs doc comment).
func TestEncode_SVTAV1WiresCodecColorAndPreset(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264SDR(t, realFFmpeg, src, "3M")

	fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
	cfg := baseCfg(d)
	cfg.Encoder = "svtav1"
	cfg.Preset = "fast" // -> numeric 10
	cfg.CRF = 30
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	if err := enc.Encode(context.Background(), src, out, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	args := readArgv(t, argvLog)
	if !hasArgPair(args, "-c:v", "libsvtav1") {
		t.Errorf("ffmpeg argv missing -c:v libsvtav1: %v", args)
	}
	if !hasArgPair(args, "-preset", "10") {
		t.Errorf("ffmpeg argv missing -preset 10 (mapped from Preset=fast): %v", args)
	}
	if !hasArgPair(args, "-crf", "30") {
		t.Errorf("ffmpeg argv missing -crf 30: %v", args)
	}
	if !hasArgPair(args, "-colorspace", "bt709") {
		t.Errorf("ffmpeg argv missing universal -colorspace bt709: %v", args)
	}
	if !hasArgPair(args, "-fps_mode", "passthrough") || !hasArgPair(args, "-enc_time_base:v", "demux") {
		t.Errorf("ffmpeg argv missing universal -fps_mode passthrough -enc_time_base:v demux: %v", args)
	}
	for _, a := range args {
		if a == "-x265-params" {
			t.Errorf("ffmpeg argv unexpectedly includes -x265-params for an svtav1 encode: %v", args)
		}
	}
}

// TestBuildArgs_HardwareEncoderShapes is a unit test (no real ffmpeg invocation
// needed - pure function) proving buildArgs assembles the documented arg shape
// for each hardware Spec. These encoders are gated behind capability detection
// and cannot be run end-to-end in this container (no GPU/device), so this is the
// direct proof that the arg-builder logic itself is wired as designed; combined
// with TestHardwareEncoders_AvailabilityTable's honest runtime skip, both the
// "what would we send" and "do we ever send it without checking" halves of the
// hardware story are covered.
func TestBuildArgs_HardwareEncoderShapes(t *testing.T) {
	cfg := config.Transcode{CRF: 23, Preset: "slow"}

	nvencSpec, _ := encoder.Lookup("nvenc")
	nvencArgs := buildArgs(nvencSpec, cfg, "yuv420p10le", nil, "")
	if !hasArgPair(nvencArgs, "-cq", "23") || !hasArgPair(nvencArgs, "-rc", "vbr") {
		t.Errorf("nvenc buildArgs missing -rc vbr / -cq 23: %v", nvencArgs)
	}

	av1NvencSpec, _ := encoder.Lookup("av1_nvenc")
	av1NvencArgs := buildArgs(av1NvencSpec, cfg, "yuv420p10le", nil, "")
	if !hasArgPair(av1NvencArgs, "-cq", "23") {
		t.Errorf("av1_nvenc buildArgs missing -cq 23: %v", av1NvencArgs)
	}

	qsvSpec, _ := encoder.Lookup("qsv")
	qsvArgs := buildArgs(qsvSpec, cfg, "yuv420p10le", nil, "")
	if !hasArgPair(qsvArgs, "-global_quality", "23") {
		t.Errorf("qsv buildArgs missing -global_quality 23: %v", qsvArgs)
	}

	vaapiSpec, _ := encoder.Lookup("vaapi")
	vaapiArgs := buildArgs(vaapiSpec, cfg, "nv12", nil, "")
	if !hasArgPair(vaapiArgs, "-qp", "23") {
		t.Errorf("vaapi buildArgs missing -qp 23: %v", vaapiArgs)
	}
	foundHwupload := false
	for _, a := range vaapiArgs {
		if strings.Contains(a, "hwupload") {
			foundHwupload = true
		}
	}
	if !foundHwupload {
		t.Errorf("vaapi buildArgs missing hwupload filter: %v", vaapiArgs)
	}

	amfSpec, _ := encoder.Lookup("amf")
	amfArgs := buildArgs(amfSpec, cfg, "yuv420p10le", nil, "")
	if !hasArgPair(amfArgs, "-qp_i", "23") || !hasArgPair(amfArgs, "-qp_p", "23") {
		t.Errorf("amf buildArgs missing -qp_i/-qp_p 23: %v", amfArgs)
	}

	// Every hardware Spec still gets the universal args (pix_fmt/fps_mode), and
	// none of them get x265-params (libx265-only).
	for _, args := range [][]string{nvencArgs, av1NvencArgs, qsvArgs, vaapiArgs, amfArgs} {
		if !hasArgPair(args, "-fps_mode", "passthrough") || !hasArgPair(args, "-enc_time_base:v", "demux") {
			t.Errorf("hardware buildArgs missing universal -fps_mode passthrough -enc_time_base:v demux: %v", args)
		}
		for _, a := range args {
			if a == "-x265-params" {
				t.Errorf("hardware buildArgs unexpectedly includes -x265-params: %v", args)
			}
		}
	}
}

// TestEncode_VaapiDeviceFlagPrecedesInput proves the -vaapi_device global option
// is placed BEFORE -i in the assembled argv. This matters: -vaapi_device
// establishes the hardware device context that the hwupload filter (added by
// buildArgs) needs, so if it landed after -i (as it would from a naive
// buildArgs-only assembly) ffmpeg would reject the command. Untestable via a real
// encode in this container (no VAAPI device), so this inspects the argv directly
// - the same "capture what ffmpeg would receive" technique the other Encode wiring
// tests use, applied to a fake ffmpeg that just echoes argv (no real run needed
// since a real VAAPI encode would fail here regardless).
func TestEncode_VaapiDeviceFlagPrecedesInput(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")

	// A fake ffmpeg that just logs argv and exits 0 without touching real VAAPI -
	// this test proves ARG ORDER, not that vaapi actually encodes (which needs a
	// real device this container doesn't have).
	fakeFFmpeg := filepath.Join(d, "fake-ffmpeg-noop.sh")
	argvLog := filepath.Join(d, "argv.log")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\"; done >> \"" + argvLog + "\"\n" +
		"printf -- '---\\n' >> \"" + argvLog + "\"\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	cfg := baseCfg(d)
	cfg.Encoder = "vaapi"
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

	out := filepath.Join(d, "out.mkv")
	if err := enc.Encode(context.Background(), src, out, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	args := readArgv(t, argvLog)
	deviceIdx, inputIdx := -1, -1
	for i, a := range args {
		if a == "-vaapi_device" {
			deviceIdx = i
		}
		if a == "-i" {
			inputIdx = i
		}
	}
	if deviceIdx == -1 {
		t.Fatalf("ffmpeg argv missing -vaapi_device: %v", args)
	}
	if inputIdx == -1 {
		t.Fatalf("ffmpeg argv missing -i: %v", args)
	}
	if deviceIdx > inputIdx {
		t.Errorf("-vaapi_device (index %d) must precede -i (index %d): %v", deviceIdx, inputIdx, args)
	}
}

// --- live progress collection (S0030) ----------------------------------------
//
// The claim under test is that collecting progress is ADDITIVE. holdfast deletes a
// source once its replacement is judged faithful, and the error EncodeWithProgress
// returns is what the engine turns into a failed job's reason - so a collector that
// swallowed a non-zero exit would hand a failed encode to the verify gate as a
// candidate, and one that took stdout for itself would empty the failure text an
// operator reads. Every unhappy path below is driven for real against a fake ffmpeg.

// collectProgress is a concurrency-safe ProgressSink that records every report.
type collectProgress struct {
	mu  sync.Mutex
	got []Progress
}

func (c *collectProgress) sink(p Progress) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, p)
}

func (c *collectProgress) all() []Progress {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Progress, len(c.got))
	copy(out, c.got)
	return out
}

// progressFake writes a fake "ffmpeg" that: emits progressPayload on fd 3 IF the caller
// supplied one (so the same script is usable with and without progress collection),
// writes the given stdout/stderr text, and exits with code exitCode. The payload goes
// through a file so no shell quoting can distort the progress stream under test.
//
// "The caller supplied one" means fd 3 is open FOR WRITING, and the probe reads exactly
// that. `( : >&3 )` proves only that fd 3 is OPEN: a redirection does not check the access
// mode, so a READ-ONLY fd 3 inherited from whatever launched the test passed it. Plain
// `flock <lock> <cmd>` is such a launcher - it hands its lock file to the child as fd 3 and
// every descendant inherits it - and the fake then wrote the payload into a read-only
// descriptor, so `cat: write error: Bad file descriptor` joined the no-progress failure
// text and TestEncodeWithProgress_FailurePathIsByteIdentical went red for a reason that
// was not about the code. The access mode is the low two bits of the octal flags in the
// shell's own /proc/<pid>/fdinfo/3: 1 is O_WRONLY and 2 is O_RDWR. With no fd 3 there is no
// such file, the flags are empty, and the block is skipped. Production is not affected:
// the real ffmpeg writes to fd 3 only when told `-progress pipe:3`, and runFFmpeg passes
// that only with ExtraFiles[0], the pipe's write end, which os/exec places at fd 3 over
// anything inherited (TestProgressFake_OnlyAWritableFd3IsAProgressChannel).
func progressFake(t *testing.T, dir, name, progressPayload, stdoutText, stderrText string, exitCode int) string {
	t.Helper()
	payload := filepath.Join(dir, name+".progress")
	if err := os.WriteFile(payload, []byte(progressPayload), 0o644); err != nil {
		t.Fatalf("write progress payload: %v", err)
	}
	script := "#!/bin/sh\n" +
		"fd3flags=$(sed -n 's/^flags:[[:space:]]*//p' /proc/$$/fdinfo/3 2>/dev/null)\n" +
		"case $(( ${fd3flags:-0} & 3 )) in 1|2) cat \"" + payload + "\" >&3 ;; esac\n" +
		"printf '%s' '" + stdoutText + "'\n" +
		"printf '%s' '" + stderrText + "' >&2\n" +
		fmt.Sprintf("exit %d\n", exitCode)
	path := filepath.Join(dir, name+".sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return path
}

// oneReport is a documented-shape progress report, verbatim in the key set ffmpeg 8.0.1
// was MEASURED to emit (see scanProgressStream's doc comment for the captured sample).
// out_time_ms deliberately carries the SAME microsecond value out_time_us does, because
// that is what the real build emits - reading it as its name suggests is the unit trap
// this fixture exists to keep closed.
func oneReport(us int64, terminator string) string {
	return fmt.Sprintf(
		"frame=27\nfps=0.00\nstream_0_0_q=26.1\nbitrate=   9.4kbits/s\ntotal_size=2942\n"+
			"out_time_us=%d\nout_time_ms=%d\nout_time=%s\ndup_frames=0\ndrop_frames=0\nspeed=   5x\n"+
			"progress=%s\n",
		us, us, clockOf(us), terminator)
}

func clockOf(us int64) string {
	sec := us / 1e6
	return fmt.Sprintf("%02d:%02d:%02d.%06d", sec/3600, (sec/60)%60, sec%60, us%1e6)
}

// TestScanProgressStream_ParsesTheDocumentedShape is the parser proof (AC2/AC3/AC6). The
// documentation guarantees only the line shape and that "progress" is the LAST key of a
// report; every other key here was measured off the real build. So: a report is
// published at its terminator and nowhere else, out_time_us is read as MICROSECONDS, the
// mis-named out_time_ms is never read, and a report whose keys are all unrecognised (or
// which never reaches a terminator) publishes nothing at all.
func TestScanProgressStream_ParsesTheDocumentedShape(t *testing.T) {
	t.Run("two reports, microseconds", func(t *testing.T) {
		var got []float64
		scanProgressStream(strings.NewReader(oneReport(2_500_000, "continue")+oneReport(5_800_000, "end")),
			func(sec float64) { got = append(got, sec) })
		want := []float64{2.5, 5.8}
		if len(got) != len(want) {
			t.Fatalf("got %v reports, want %v", got, want)
		}
		for i := range want {
			if math.Abs(got[i]-want[i]) > 1e-9 {
				t.Errorf("report %d = %vs, want %vs - out_time_us is microseconds", i, got[i], want[i])
			}
		}
	})

	t.Run("out_time_ms is never read as milliseconds", func(t *testing.T) {
		// The real build emits out_time_ms=2500000 at the 2.5s mark. Reading that key as
		// its name suggests would report 2500s, and on a two-hour film would peg every
		// encode near 0% for its whole run.
		var got []float64
		scanProgressStream(strings.NewReader("out_time_ms=2500000\nprogress=continue\n"),
			func(sec float64) { got = append(got, sec) })
		if len(got) != 0 {
			t.Fatalf("out_time_ms alone produced %v - it is mis-named and must not be parsed", got)
		}
	})

	t.Run("out_time is the fallback when out_time_us is absent", func(t *testing.T) {
		var got []float64
		scanProgressStream(strings.NewReader("out_time=01:02:03.500000\nprogress=end\n"),
			func(sec float64) { got = append(got, sec) })
		if len(got) != 1 || math.Abs(got[0]-3723.5) > 1e-6 {
			t.Fatalf("out_time fallback gave %v, want [3723.5]", got)
		}
	})

	t.Run("no terminator publishes nothing", func(t *testing.T) {
		var got []float64
		scanProgressStream(strings.NewReader("out_time_us=9000000\n"), func(sec float64) { got = append(got, sec) })
		if len(got) != 0 {
			t.Fatalf("a report with no progress= terminator published %v - a half-written final block is not a position", got)
		}
	})

	t.Run("unrecognised keys are no progress at all", func(t *testing.T) {
		var got []float64
		scanProgressStream(strings.NewReader("elapsed_ticks=4\nwhat=ever\nprogress=end\n"),
			func(sec float64) { got = append(got, sec) })
		if len(got) != 0 {
			t.Fatalf("an unrecognised key set published %v - it must read as no progress reported", got)
		}
	})

	t.Run("garbage is no progress at all", func(t *testing.T) {
		var got []float64
		scanProgressStream(strings.NewReader("\x00\x01 not even lines "), func(sec float64) { got = append(got, sec) })
		if len(got) != 0 {
			t.Fatalf("garbage published %v", got)
		}
	})

	// The two below are the parser-level half of AC6's "never an encode stalled". This
	// reader is one end of a pipe whose other end a RUNNING encoder holds, so "stop
	// reading" is not a way to give up on unparseable bytes - it is a way to fill the
	// pipe, block the encoder's next write forever and wedge the worker. Both cases
	// therefore assert the stream was consumed to EOF, not merely that nothing bogus
	// was published.
	t.Run("an over-long line is discarded and the stream keeps parsing", func(t *testing.T) {
		var got []float64
		r := strings.NewReader(strings.Repeat("a", 512*1024) + "\n" + oneReport(4_000_000, "end"))
		scanProgressStream(r, func(sec float64) { got = append(got, sec) })
		if r.Len() != 0 {
			t.Errorf("%d bytes were left unread - on a real pipe the encoder would block writing them", r.Len())
		}
		if len(got) != 1 || math.Abs(got[0]-4) > 1e-9 {
			t.Fatalf("got %v, want [4] - an unusable line may cost its own report and never the reports after it", got)
		}
	})

	t.Run("a stream with no newline at all is still consumed to EOF", func(t *testing.T) {
		var got []float64
		r := strings.NewReader(strings.Repeat("z", 512*1024)) // past every buffer, no line ever ends
		scanProgressStream(r, func(sec float64) { got = append(got, sec) })
		if r.Len() != 0 {
			t.Errorf("the reader stopped with %d bytes still in the stream - that is how the encoder gets stalled", r.Len())
		}
		if len(got) != 0 {
			t.Fatalf("a stream with no report in it published %v", got)
		}
	})
}

// TestEncodeWithProgress_ReportsRealPositionsAgainstTheSource is AC2 end to end against
// the REAL ffmpeg the rest of the safety suite runs on: the option actually reaches the
// command line, the stream actually arrives on its own descriptor, and the positions it
// carries are real positions in the source timeline - measured by the encoder, not
// estimated from elapsed time. This is the test that would red if a future ffmpeg
// renamed or re-united the keys the parser was pinned to.
func TestEncodeWithProgress_ReportsRealPositionsAgainstTheSource(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264Long(t, realFFmpeg, src, "3M") // 10s @ 24fps

	fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
	cfg := baseCfg(d)
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober}

	var c collectProgress
	out := filepath.Join(d, "out.mkv")
	if err := enc.EncodeWithProgress(context.Background(), src, out, nil, c.sink); err != nil {
		t.Fatalf("EncodeWithProgress: %v", err)
	}

	args := readArgv(t, argvLog)
	if !hasArgPair(args, "-progress", "pipe:3") {
		t.Fatalf("ffmpeg argv missing -progress pipe:3 (and it must be pipe:3, not pipe:1 - stdout is captured error text): %v", args)
	}

	reports := c.all()
	if len(reports) == 0 {
		t.Fatal("a real encode reported no progress at all - the documented -progress stream was not collected")
	}
	srcDur, ok := prober.DurationSec(context.Background(), src)
	if !ok || srcDur <= 0 {
		t.Fatalf("fixture duration unknown (%v, %v)", srcDur, ok)
	}
	last := reports[len(reports)-1].PositionSec
	if last <= 0 {
		t.Errorf("final reported position is %vs - a running encode must report a real position", last)
	}
	// The final report lands at the end of the encode, so it is the source duration to
	// within the container's own rounding. A position wildly off it is a UNIT error.
	if last < srcDur*0.9 || last > srcDur*1.1 {
		t.Errorf("final reported position %vs is not the source duration %vs - the progress unit is wrong", last, srcDur)
	}
	for i, r := range reports {
		if r.PositionSec < 0 {
			t.Errorf("report %d has a negative position %v", i, r.PositionSec)
		}
	}
}

// TestProgressFake_OnlyAWritableFd3IsAProgressChannel proves the fixture the progress
// tests stand on. progressFake must write its payload to fd 3 when fd 3 is the progress
// channel - a pipe's write end, which is how runFFmpeg hands it over - and must leave fd 3
// alone when it is anything else, above all a READ-ONLY fd 3 inherited from a launcher
// (plain `flock <lock> <cmd>` gives every descendant its lock file as fd 3). The fake's
// stdout, stderr and exit status must not change with what fd 3 is, because the tests built
// on it compare failure text byte for byte. No ffmpeg is involved, and the inherited
// read-only fd is built here rather than borrowed from a launcher, so this reds on the
// probe itself wherever the engine tests run.
func TestProgressFake_OnlyAWritableFd3IsAProgressChannel(t *testing.T) {
	d := t.TempDir()
	const payload = "out_time_us=1000000\nprogress=continue\n"
	const stdoutText = "a line on stdout"
	const stderrText = "a line on stderr"
	fake := progressFake(t, d, "probe", payload, stdoutText, stderrText, 3)

	// run executes the fake with fd3 at fd 3 (nil: no ExtraFiles at all) and returns what it
	// printed on stdout and on stderr, separately.
	run := func(t *testing.T, fd3 *os.File) (stdout, stderr string) {
		t.Helper()
		cmd := exec.Command(fake)
		var o, e strings.Builder
		cmd.Stdout, cmd.Stderr = &o, &e
		if fd3 != nil {
			cmd.ExtraFiles = []*os.File{fd3}
		}
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
			t.Fatalf("the fake must exit 3 whatever fd 3 is, got %v (stderr %q)", err, e.String())
		}
		return o.String(), e.String()
	}
	unchanged := func(t *testing.T, stdout, stderr string) {
		t.Helper()
		if stdout != stdoutText || stderr != stderrText {
			t.Errorf("the fake's own output changed with what fd 3 is.\n stdout: %q, want %q\n stderr: %q, want %q",
				stdout, stdoutText, stderr, stderrText)
		}
	}

	t.Run("a pipe's write end at fd 3 receives the payload", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		got := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(pr)
			got <- string(b)
		}()
		stdout, stderr := run(t, pw)
		// The child has exited, so ours is the last write end: closing it is the reader's EOF.
		_ = pw.Close()
		if g := <-got; g != payload {
			t.Errorf("fd 3 received %q, want the payload %q", g, payload)
		}
		unchanged(t, stdout, stderr)
	})

	t.Run("a read-only fd 3 is not a progress channel", func(t *testing.T) {
		// What plain `flock <lock> <cmd>` hands a child: a file opened for READING, at fd 3.
		lock := filepath.Join(d, "heavy.lock")
		if err := os.WriteFile(lock, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		ro, err := os.Open(lock)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		stdout, stderr := run(t, ro)
		unchanged(t, stdout, stderr)
	})

	t.Run("no ExtraFiles changes nothing, whatever the test process inherited", func(t *testing.T) {
		// With no ExtraFiles the child has no fd 3 - or, under a launcher such as plain
		// flock, the test process's own inherited read-only one. Either way it is not a
		// progress channel.
		stdout, stderr := run(t, nil)
		unchanged(t, stdout, stderr)
	})
}

// TestEncodeWithProgress_FailurePathIsByteIdentical is AC4, and it is the blast-radius
// guard for this whole change. The SAME fake ffmpeg is run twice - once with progress
// collection, once without - and the two errors must be the same string: same wrapped
// exit status, same captured text. It also proves stdout is still captured (progress
// went to fd 3, not pipe:1) and that a failure still produces no output file.
func TestEncodeWithProgress_FailurePathIsByteIdentical(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")

	const stderrText = "Conversion failed! x265 [error]: encoder blew up"
	const stdoutText = "a line that ffmpeg put on stdout"
	fake := progressFake(t, d, "failing", oneReport(1_000_000, "continue"), stdoutText, stderrText, 3)

	cfg := baseCfg(d)
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{FFmpeg: fake, Cfg: cfg, Probe: prober}

	var c collectProgress
	withErr := enc.EncodeWithProgress(context.Background(), src, filepath.Join(d, "a.mkv"), nil, c.sink)
	withoutErr := enc.Encode(context.Background(), src, filepath.Join(d, "b.mkv"), nil)

	if withErr == nil || withoutErr == nil {
		t.Fatalf("a non-zero ffmpeg exit must be an error (with=%v without=%v)", withErr, withoutErr)
	}
	if withErr.Error() != withoutErr.Error() {
		t.Errorf("progress collection changed the failure text.\n with progress: %q\n without:       %q", withErr.Error(), withoutErr.Error())
	}
	// The exit status itself still surfaces, wrapped, so errors.As still finds it.
	var exitErr *exec.ExitError
	if !errors.As(withErr, &exitErr) {
		t.Fatalf("the ffmpeg exit status no longer surfaces as an *exec.ExitError: %v", withErr)
	}
	if exitErr.ExitCode() != 3 {
		t.Errorf("exit code = %d, want 3", exitErr.ExitCode())
	}
	if !strings.Contains(withErr.Error(), stderrText) {
		t.Errorf("the captured stderr is missing from the failure reason: %q", withErr.Error())
	}
	if !strings.Contains(withErr.Error(), stdoutText) {
		t.Errorf("stdout is no longer captured - the progress stream must not take pipe:1: %q", withErr.Error())
	}
	// And progress really was collected on that failing run, so the equality above is
	// not vacuously true of a run that quietly did nothing.
	if len(c.all()) == 0 {
		t.Error("no progress was collected on the failing run - the equality proof would be vacuous")
	}
}

// TestEncodeWithProgress_SilentOrMalformedStreamChangesNothing is AC6: an encoder that
// reports nothing, or nonsense, still finishes exactly as it would with no progress
// collection at all. Silence reads as unknown, never as stalled and never as an error.
func TestEncodeWithProgress_SilentOrMalformedStreamChangesNothing(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")
	cfg := baseCfg(d)
	prober := probe.New(realFFmpeg, realFFprobe)

	cases := []struct {
		name    string
		payload string
	}{
		{"silent", ""},
		{"malformed", "\x00\x01garbage with no newline and no keys"},
		{"partial", "out_time_us=1200000\n"}, // no terminator: never a published position
		{"unknown keys", "position_ticks=7\nprogress=end\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := progressFake(t, d, "ok-"+strings.ReplaceAll(tc.name, " ", "-"), tc.payload, "", "", 0)
			enc := FFmpegEncoder{FFmpeg: fake, Cfg: cfg, Probe: prober}
			var c collectProgress
			if err := enc.EncodeWithProgress(context.Background(), src, filepath.Join(d, "out.mkv"), nil, c.sink); err != nil {
				t.Fatalf("a zero-exit encode must succeed regardless of its progress stream: %v", err)
			}
			if got := c.all(); len(got) != 0 {
				t.Errorf("published %v from a %s progress stream - an unusable stream is NO progress, never a guess", got, tc.name)
			}
		})
	}
}

// TestEncodeWithProgress_UnstartableCollectionFallsBackToThePlainEncode is the other
// half of AC6: if the progress channel cannot be opened at all, the option is never
// passed and the encode runs exactly as it did before progress collection existed.
func TestEncodeWithProgress_UnstartableCollectionFallsBackToThePlainEncode(t *testing.T) {
	realFFmpeg, realFFprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, realFFmpeg, src, "3M")

	fakeFFmpeg, argvLog := captureFFmpeg(t, d, realFFmpeg)
	cfg := baseCfg(d)
	prober := probe.New(realFFmpeg, realFFprobe)
	enc := FFmpegEncoder{
		FFmpeg: fakeFFmpeg, Cfg: cfg, Probe: prober,
		newProgressPipe: func() (*os.File, *os.File, error) { return nil, nil, errors.New("no descriptors") },
	}

	var c collectProgress
	out := filepath.Join(d, "out.mkv")
	if err := enc.EncodeWithProgress(context.Background(), src, out, nil, c.sink); err != nil {
		t.Fatalf("an unopenable progress pipe must not fail the encode: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("the encode produced no output: %v", err)
	}
	args := readArgv(t, argvLog)
	for _, a := range args {
		if a == "-progress" {
			t.Fatalf("-progress was passed with no reader for it: %v", args)
		}
	}
	if got := c.all(); len(got) != 0 {
		t.Errorf("progress was reported with no pipe to report over: %v", got)
	}
}

// TestSvtav1Preset_MapsPresetWords proves the config Preset word -> SVT-AV1
// numeric preset mapping matches the documented table, and that an unrecognized
// word falls back to the documented middle-ground default (8) rather than an
// extreme.
func TestSvtav1Preset_MapsPresetWords(t *testing.T) {
	cases := []struct {
		word string
		want int
	}{
		{"placebo", 2},
		{"veryslow", 2},
		{"slower", 4},
		{"slow", 6},
		{"medium", 8},
		{"fast", 10},
		{"faster", 11},
		{"veryfast", 11},
		{"superfast", 12},
		{"ultrafast", 12},
		{"", 8},
		{"not_a_real_preset", 8},
	}
	for _, tc := range cases {
		if got := svtav1Preset(tc.word); got != tc.want {
			t.Errorf("svtav1Preset(%q) = %d, want %d", tc.word, got, tc.want)
		}
	}
}

// --- stream selection: what the encode carries (S0088) ------------------------
//
// Every criterion here is graded on the ARGV the production encoder assembled and on the
// STREAMS the resulting file actually carries - never on a re-derivation of either. A map
// that agreed with the argv only in a test's own arithmetic would be the second derivation
// this whole design exists to prevent.

// TestStreamSelection_DefaultConfigurationBuildsTodaysEncodeCommand is [AC-1]: with none of
// the four keys configured, the encode carries exactly the streams it carried before they
// existed and builds the command this repository has always built.
//
// The map argv is asserted LITERALLY, because "the same encode command" is the criterion:
// `-map 0 -map -0:d?` is the form, and a build that spelled the same selection out stream by
// stream would carry the same streams while having changed the command for every install
// there is.
func TestStreamSelection_DefaultConfigurationBuildsTodaysEncodeCommand(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv")
	src := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, src, audioStream("eng"), audioStream("jpn"), subtitleStream("fre"))

	run := runSelection(t, ffmpeg, ffprobe, selectionCfg(t, roots[0], ""), nil)

	args := run.argv.forSource(t, src)
	if !argvHas(args, "-map", "0", "-map", "-0:d?") {
		t.Fatalf("the default encode no longer maps every stream but data: %v", args)
	}
	for _, s := range args {
		if strings.HasPrefix(s, "0:") {
			t.Fatalf("the default encode spelled its map out stream by stream (%q), so every "+
				"existing install's command has changed: %v", s, args)
		}
	}
	run.doneRow(t, src)
	if n := countByType(streamsOf(t, run.eng, src)); n["audio"] != 2 || n["subtitle"] != 1 || n["video"] != 1 {
		t.Fatalf("the replacement carries %v, want the source's 1 video, 2 audio and 1 subtitle", n)
	}
}

// TestStreamSelection_CarriesOnlyTheConfiguredLanguages is [AC-2]: a root with a language
// list carries forward only the streams of that type whose language matches one of its
// codes, compared case-insensitively, and a type with no list keeps every stream.
func TestStreamSelection_CarriesOnlyTheConfiguredLanguages(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv")
	src := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, src,
		audioStream("eng"), audioStream("jpn"), audioStream("fre"),
		subtitleStream("eng"), subtitleStream("jpn"))

	// ENG in upper case, deliberately: the comparison is case-insensitive, and a build that
	// compared raw text would carry no audio at all and then hit the never-a-silent-file
	// fallback, which from the outside looks like a pass.
	run := runSelection(t, ffmpeg, ffprobe,
		selectionCfg(t, roots[0], "    audio_languages: [ENG, fre]\n"), nil)

	out := streamsOf(t, run.eng, src)
	row := run.doneRow(t, src)
	if got := languagesOfType(out, "audio"); len(got) != 2 || got[0] != "eng" || got[1] != "fre" {
		t.Fatalf("the replacement carries audio %v, want [eng fre]: the jpn track was to be dropped "+
			"and the two listed ones kept", got)
	}
	// A type with NO list keeps everything, which is what an absent key has always meant.
	if got := languagesOfType(out, "subtitle"); len(got) != 2 {
		t.Fatalf("the replacement carries subtitles %v, want both: subtitle_languages was not set, "+
			"so no subtitle may be dropped", got)
	}
	if row.SelectionNotApplied != "" {
		t.Fatalf("the row says the selection was not applied (%q), so this case proves nothing "+
			"about what a selection carries", row.SelectionNotApplied)
	}
}

// TestStreamSelection_KeepsAnUntaggedStream is [AC-3]: a stream carrying no language tag, an
// empty one, or the undefined code `und` is kept whatever a language list says.
//
// The end-to-end half runs a real Matroska source whose second audio track was written with
// NO language tag - which the muxer stores as `und`, the spelling a real remux produces -
// against a list naming neither it nor the tagged track. The table beside it pins the other
// spellings at the derivation, where a container cannot be made to produce them on demand.
func TestStreamSelection_KeepsAnUntaggedStream(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv")
	src := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, src, audioStream("jpn"), audioStream(""), subtitleStream(""))

	run := runSelection(t, ffmpeg, ffprobe,
		selectionCfg(t, roots[0], "    audio_languages: [eng]\n    subtitle_languages: [eng]\n"), nil)

	out := streamsOf(t, run.eng, src)
	row := run.doneRow(t, src)
	got := languagesOfType(out, "audio")
	if len(got) != 1 || !(got[0] == "" || got[0] == "und") {
		t.Fatalf("the replacement carries audio %v, want exactly the UNTAGGED track: a list naming "+
			"eng must drop the jpn track and keep the untagged one", got)
	}
	if subs := languagesOfType(out, "subtitle"); len(subs) != 1 {
		t.Fatalf("the replacement carries subtitles %v, want the untagged one kept", subs)
	}
	// The fallback must NOT be what kept it: that would make this case prove AC-5 twice and
	// this criterion not at all.
	if row.SelectionNotApplied != "" {
		t.Fatalf("the untagged track survived only because the never-a-silent-file fallback fired "+
			"(%q); this case has to prove the untagged RULE", row.SelectionNotApplied)
	}

	for _, tag := range []string{"", "und", "UND", " und "} {
		plan := DeriveStreamPlan([]probe.Stream{
			{Index: 0, Type: probe.TypeVideo},
			{Index: 1, Type: probe.TypeAudio, Language: "jpn"},
			{Index: 2, Type: probe.TypeAudio, Language: tag},
		}, selectionProfile(t, "    audio_languages: [eng]\n"), "h264")
		if d := plan.Dropped(); len(d) != 1 || d[0].Index != 1 {
			t.Fatalf("with the second track tagged %q the plan dropped %v, want only the jpn track",
				tag, d)
		}
	}
}

// TestStreamSelection_DropsOnlyContainerMarkedCommentary is [AC-4]: with keep_commentary
// false only the streams the CONTAINER marks as commentary are dropped, a title is never
// read as such a mark, and an absent key resolves to true.
func TestStreamSelection_DropsOnlyContainerMarkedCommentary(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv", "movies")
	marked := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, marked, audioStream("eng"), commentaryAudio("eng"))

	run := runSelection(t, ffmpeg, ffprobe,
		selectionCfg(t, roots[0], "    keep_commentary: false\n"), nil)
	run.doneRow(t, marked)
	if n := countByType(streamsOf(t, run.eng, marked)); n["audio"] != 1 {
		t.Fatalf("the replacement carries %d audio stream(s), want 1: the container-marked "+
			"commentary track was to be dropped", n["audio"])
	}

	// A TITLE is not a mark. The same two tracks, neither carrying the disposition, the
	// second titled "Director's Commentary": nothing may be dropped.
	titled := filepath.Join(roots[1], "film.mkv")
	mkSourceWithStreams(t, ffmpeg, titled, audioStream("eng"), audioStream("eng"))
	retitled := titled + ".titled.mkv"
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", titled, "-map", "0", "-c", "copy",
		"-metadata:s:a:1", "title=Director's Commentary", "--", retitled)
	if err := os.Rename(retitled, titled); err != nil {
		t.Fatalf("rename the titled fixture: %v", err)
	}
	run2 := runSelection(t, ffmpeg, ffprobe,
		selectionCfg(t, roots[1], "    keep_commentary: false\n"), nil)
	run2.doneRow(t, titled)
	if n := countByType(streamsOf(t, run2.eng, titled)); n["audio"] != 2 {
		t.Fatalf("the replacement carries %d audio stream(s), want 2: a TITLE is not a commentary "+
			"mark, and inferring one drops a main track on a mislabelled file", n["audio"])
	}

	// The absent key resolves to TRUE: the marked track survives.
	plan := DeriveStreamPlan([]probe.Stream{
		{Index: 0, Type: probe.TypeVideo},
		{Index: 1, Type: probe.TypeAudio, Language: "eng"},
		{Index: 2, Type: probe.TypeAudio, Language: "eng", Commentary: true},
	}, selectionProfile(t, ""), "h264")
	if d := plan.Dropped(); len(d) != 0 {
		t.Fatalf("with keep_commentary absent the plan dropped %v, want nothing: dropping a "+
			"commentary track is a choice and never a side effect of a language filter", d)
	}
}

// TestStreamSelection_NeverProducesAFileWithNoAudio is [AC-5]: a selection that would leave
// the output with zero audio streams is not applied to audio at all, the rest of the
// selection still applies, and the row records that it was not applied and why.
//
// The fixture is the case an operator actually creates: a foreign-language film under
// `audio_languages: [eng]`. Every audio track is Japanese, so applying the list would produce
// a silent file - a data loss no re-run undoes, because the source is deleted once the
// replacement passes every gate.
func TestStreamSelection_NeverProducesAFileWithNoAudio(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv")
	src := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, src,
		audioStream("jpn"), commentaryAudio("jpn"),
		subtitleStream("eng"), subtitleStream("jpn"))

	run := runSelection(t, ffmpeg, ffprobe,
		selectionCfg(t, roots[0],
			"    audio_languages: [eng]\n    subtitle_languages: [eng]\n    keep_commentary: false\n"), nil)

	out := streamsOf(t, run.eng, src)
	row := run.doneRow(t, src)
	n := countByType(out)
	if n["audio"] == 0 {
		t.Fatal("the replacement has NO AUDIO: a source that had audio must never become a silent " +
			"file, and the source it replaced is gone")
	}
	// EVERY audio stream, the commentary one included. A fallback that applied half of the
	// audio selection would still be applying the selection that produced a silent file.
	if n["audio"] != 2 {
		t.Fatalf("the replacement carries %d audio stream(s), want all 2 of the source's: the "+
			"fallback carries every audio stream forward, not a subset", n["audio"])
	}
	// The REST of the selection still applies: the jpn subtitle is still dropped.
	if got := languagesOfType(out, "subtitle"); len(got) != 1 || got[0] != "eng" {
		t.Fatalf("the replacement carries subtitles %v, want only [eng]: the audio fallback must "+
			"not disable the rest of the selection", got)
	}
	if row.SelectionNotApplied != SelectionNotAppliedNoAudio {
		t.Fatalf("selection_not_applied = %q, want %q: the row is where an operator finds out that "+
			"the list they configured was not applied to this file",
			row.SelectionNotApplied, SelectionNotAppliedNoAudio)
	}
	// And the row still records what WAS dropped, so neither fact hides the other.
	if !row.DroppedStreams.Recorded() {
		t.Fatal("the row recorded no dropped streams at all, so the subtitle this job dropped has " +
			"no record anywhere")
	}
	for _, s := range row.DroppedStreams.Streams() {
		if s.Type == "audio" {
			t.Fatalf("the row records an audio stream as dropped (%+v) on a job whose audio "+
				"selection was NOT applied", s)
		}
	}
}

// TestStreamSelection_RecordsADroppedStreamsLanguageAsTheSourceTaggedIt is [AC-10]'s "its
// language AS THE SOURCE TAGGED IT" clause, on a source that spells the tag in a case this
// build does not: a Matroska track tagged `JPN`.
//
// The two readings of that tag are not interchangeable here. The FOLDED one is what a
// language list is matched against, and it has to be, because AC-2 makes the match
// case-insensitive. The SOURCE's own spelling is what the row reports, because the dropped
// bytes are not recoverable from the replacement and this row is the only evidence they
// were ever there - evidence that quietly reports a value the source never wrote is a record
// of what this build compared against rather than of what it found.
//
// Both halves are asserted on one fixture, so a build that collapsed them into one value
// reds whichever way it collapsed them.
func TestStreamSelection_RecordsADroppedStreamsLanguageAsTheSourceTaggedIt(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv")
	src := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, src, audioStream("eng"), audioStream("JPN"))

	// The fixture premise: the container really did keep the source's own spelling, so the
	// case below is about what this build records and not about what the muxer wrote.
	pre := buildEngine(t, ffmpeg, ffprobe, roots[0], nil, nil)
	tagged := false
	for _, s := range streamsOf(t, pre, src) {
		if s.SourceLanguageTag == "JPN" {
			tagged = true
		}
	}
	if !tagged {
		t.Skip("this ffmpeg's Matroska muxer normalised the language tag, so the source does " +
			"not carry a spelling this build could report wrongly")
	}

	// AC-2's half, taken BEFORE the run swaps the source: the upper-cased tag still matches
	// a lower-cased list, so the folded form is what the selection reads.
	keeps := planFor(t, pre, src, selectionProfile(t, "    audio_languages: [jpn]\n"))
	if d := keeps.Dropped(); len(d) != 1 || d[0].Language != "eng" {
		t.Fatalf("under `audio_languages: [jpn]` the plan dropped %+v, want only the eng track: "+
			"the match is case-insensitive and a JPN-tagged track matches jpn", d)
	}

	run := runSelection(t, ffmpeg, ffprobe,
		selectionCfg(t, roots[0], "    audio_languages: [eng]\n"), nil)
	row := run.doneRow(t, src)
	if !row.DroppedStreams.Recorded() {
		t.Fatal("the row recorded no dropped streams at all, so the track this job dropped has " +
			"no record anywhere")
	}
	got := row.DroppedStreams.Streams()
	if len(got) != 1 || got[0].Type != "audio" {
		t.Fatalf("the row records %+v as dropped, want exactly the one audio track", got)
	}
	if got[0].Language != "JPN" {
		t.Errorf("the row records the dropped track's language as %q, want %q - the tag the "+
			"source itself carried. The bytes are gone; this row is the only record there is",
			got[0].Language, "JPN")
	}
}
