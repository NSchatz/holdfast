package hwprobe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/version"
)

// tools fails loud (never skips) if ffmpeg is missing - a skip here would be a
// false green for the capability-detection proof, mirroring the engine package's
// own fixture-suite discipline.
func tools(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg = os.Getenv("HOLDFAST_FFMPEG")
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	ffprobe = os.Getenv("HOLDFAST_FFPROBE")
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	for _, b := range []string{ffmpeg, ffprobe} {
		if _, err := exec.LookPath(b); err != nil {
			t.Fatalf("::error:: %q not found - the capability-detection proof requires real ffmpeg+ffprobe: %v", b, err)
		}
	}
	return ffmpeg, ffprobe
}

// standIn is an EncodeFunc for this package's own tests: a plain software encode at the
// probe's pixel format. It is NOT the probe production runs - that is engine.ProbeEncode,
// the job's own derivation and command line, graded in internal/engine - so what these
// tests grade is Available's reading of an output, not the argv a job builds.
func standIn(ffmpeg string) EncodeFunc {
	return func(ctx context.Context, spec encoder.Spec, pixelFormat, src, out string) error {
		return exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-y",
			"-i", src, "-c:v", spec.FFmpegCodec, "-pix_fmt", pixelFormat, "--", out).Run()
	}
}

// recording counts the probe's encodes and the formats it asked for.
type recording struct {
	mu      sync.Mutex
	formats []string
}

func (r *recording) wrap(inner EncodeFunc) EncodeFunc {
	return func(ctx context.Context, spec encoder.Spec, pixelFormat, src, out string) error {
		r.mu.Lock()
		r.formats = append(r.formats, pixelFormat)
		r.mu.Unlock()
		return inner(ctx, spec, pixelFormat, src, out)
	}
}

func TestAvailable_ProbesAt8And10BitsFromALosslessClipOfThatFormat(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, _ := encoder.Lookup("cpu")
	var rec recording
	var sources []string
	check := func(ctx context.Context, spec encoder.Spec, pixelFormat, src, out string) error {
		sources = append(sources, src)
		// The clip handed over is exactly the format the probe asks for, losslessly.
		got, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,pix_fmt", "-of", "csv=p=0", src).Output()
		if err != nil {
			t.Fatalf("probing the probe clip: %v", err)
		}
		if want := "ffv1," + pixelFormat; strings.TrimSpace(string(got)) != want {
			t.Errorf("probe clip = %q, want %q", strings.TrimSpace(string(got)), want)
		}
		return standIn(ffmpeg)(ctx, spec, pixelFormat, src, out)
	}
	c := Available(context.Background(), ffmpeg, ffprobe, spec, rec.wrap(check))
	if strings.Join(rec.formats, " ") != "yuv420p yuv420p10le" {
		t.Errorf("probe formats = %v, want [yuv420p yuv420p10le]", rec.formats)
	}
	if !c.EightBit || !c.TenBit || c.Reason != "" || c.Key != "cpu" {
		t.Errorf("Available(cpu) = %+v", c)
	}
	for _, src := range sources {
		if _, err := os.Stat(src); err == nil {
			t.Errorf("the probe left %s behind", src)
		}
	}
}

// The failure the old probe could not see: a VAAPI command line that uploads 10-bit frames as
// 8-bit surfaces writes a real HEVC file, so a codec-only check passed it. The 10-bit probe
// reads the output's depth and refuses it.
func TestAvailable_AnEncodeThatCutsTenBitsToEightFailsTheTenBitProbe(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, _ := encoder.Lookup("cpu")
	cutsDepth := func(ctx context.Context, spec encoder.Spec, pixelFormat, src, out string) error {
		return standIn(ffmpeg)(ctx, spec, "yuv420p", src, out)
	}
	c := Available(context.Background(), ffmpeg, ffprobe, spec, cutsDepth)
	if !c.EightBit || c.TenBit {
		t.Fatalf("Available = %+v, want 8-bit only", c)
	}
	if !c.Usable() {
		t.Error("an encoder usable at 8 bits is not Usable")
	}
	for _, want := range []string{"10-bit", `"yuv420p"`, "not 10-bit"} {
		if !strings.Contains(c.Reason, want) {
			t.Errorf("Reason %q does not name %q", c.Reason, want)
		}
	}
	if strings.Contains(c.Reason, "8-bit:") {
		t.Errorf("Reason %q names the depth that passed", c.Reason)
	}
}

func TestAvailable_AnOutputOfAnotherCodecIsNotTheEncoder(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, _ := encoder.Lookup("cpu")
	wrongCodec := func(ctx context.Context, _ encoder.Spec, pixelFormat, src, out string) error {
		av1, _ := encoder.Lookup("svtav1")
		return standIn(ffmpeg)(ctx, av1, pixelFormat, src, out)
	}
	c := Available(context.Background(), ffmpeg, ffprobe, spec, wrongCodec)
	if c.Usable() {
		t.Fatalf("Available = %+v, want unusable", c)
	}
	if !strings.Contains(c.Reason, `codec is "av1", not hevc`) {
		t.Errorf("Reason = %q", c.Reason)
	}
}

// A hardware encoder with no device can exit 0 and write nothing; one that fails writes
// nothing either. Neither is available, and the reason says which.
func TestAvailable_NoOutputIsUnavailableWhateverTheExitCode(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, _ := encoder.Lookup("nvenc")
	silent := func(context.Context, encoder.Spec, string, string, string) error { return nil }
	c := Available(context.Background(), ffmpeg, ffprobe, spec, silent)
	if c.Usable() || !strings.Contains(c.Reason, "wrote no output") {
		t.Errorf("exit-0-no-output: %+v", c)
	}
	failing := func(context.Context, encoder.Spec, string, string, string) error {
		return errors.New("\n  Device creation failed: -5\nmore detail")
	}
	c = Available(context.Background(), ffmpeg, ffprobe, spec, failing)
	if c.Usable() || !strings.Contains(c.Reason, "the encode failed: Device creation failed: -5") ||
		strings.Contains(c.Reason, "more detail") {
		t.Errorf("failing: %+v", c)
	}
	empty := func(_ context.Context, _ encoder.Spec, _ string, _ string, out string) error {
		return os.WriteFile(out, nil, 0o644)
	}
	if c = Available(context.Background(), ffmpeg, ffprobe, spec, empty); c.Usable() {
		t.Errorf("an empty output file is available: %+v", c)
	}
}

func TestAvailable_AProbeClipThatCannotBeMadeIsUnavailable(t *testing.T) {
	_, ffprobe := tools(t)
	spec, _ := encoder.Lookup("cpu")
	var rec recording
	c := Available(context.Background(), "/nonexistent/ffmpeg", ffprobe, spec,
		rec.wrap(func(context.Context, encoder.Spec, string, string, string) error { return nil }))
	if c.Usable() || !strings.Contains(c.Reason, "cannot make the probe clip") || len(rec.formats) != 0 {
		t.Errorf("Available with no ffmpeg = %+v, encodes %v", c, rec.formats)
	}
}

// P3, approved at Checkpoint T: `amf` in the image is refused, before anything runs, with
// the reason named; outside the image it is probed as before. It is never read as `vaapi`.
func TestAvailable_AMFInTheImageIsRefusedWithTheReasonAndNeverProbed(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	amf, _ := encoder.Lookup("amf")
	orig := version.Packaging
	t.Cleanup(func() { version.Packaging = orig })

	version.Packaging = version.PackagingImage
	var rec recording
	c := Available(context.Background(), ffmpeg, ffprobe, amf,
		rec.wrap(func(context.Context, encoder.Spec, string, string, string) error { return nil }))
	if c.Usable() || len(rec.formats) != 0 {
		t.Fatalf("amf in the image: %+v, probed %v", c, rec.formats)
	}
	for _, want := range []string{`"amf"`, "container image", "AMDGPU PRO EULA", "redistribute",
		`"encoder: vaapi"`, "docs/design/hardware.md#amf"} {
		if !strings.Contains(c.Reason, want) {
			t.Errorf("reason %q does not name %q", c.Reason, want)
		}
	}
	_, _, err := RequireAvailable(context.Background(), ffmpeg, ffprobe, "amf",
		rec.wrap(func(context.Context, encoder.Spec, string, string, string) error { return nil }))
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "AMDGPU PRO EULA") || len(rec.formats) != 0 {
		t.Errorf("RequireAvailable(amf) in the image = %v, probed %v", err, rec.formats)
	}

	version.Packaging = ""
	rec = recording{}
	c = Available(context.Background(), ffmpeg, ffprobe, amf,
		rec.wrap(func(context.Context, encoder.Spec, string, string, string) error { return nil }))
	if len(rec.formats) != 2 || strings.Contains(c.Reason, "EULA") {
		t.Errorf("amf outside the image was not probed: %+v, probed %v", c, rec.formats)
	}
}

func TestRequireAvailable_AnUnusableEncoderNamesTheReason(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, c, err := RequireAvailable(context.Background(), ffmpeg, ffprobe, "nvenc",
		func(context.Context, encoder.Spec, string, string, string) error { return errors.New("no CUDA device") })
	if !errors.Is(err, ErrUnavailable) || spec.Key != "nvenc" || c.Usable() {
		t.Fatalf("RequireAvailable = %+v, %+v, %v", spec, c, err)
	}
	if !strings.Contains(err.Error(), `encoder "nvenc"`) || !strings.Contains(err.Error(), "no CUDA device") {
		t.Errorf("error %q does not carry the key and the reason", err)
	}
}

func TestCapability_Carries(t *testing.T) {
	both := Capability{EightBit: true, TenBit: true}
	eight := Capability{EightBit: true}
	ten := Capability{TenBit: true}
	cases := []struct {
		c    Capability
		fmt  string
		want bool
	}{
		{both, "yuv420p", true}, {both, "yuv420p10le", true},
		{eight, "yuv420p", true}, {eight, "yuv420p10le", false}, {eight, "p010le", false},
		{ten, "yuv420p", false}, {ten, "yuv420p10le", true}, {ten, "yuv444p12le", true},
		{ten, "nv12", false}, {eight, "nv12", true},
		{both, "not-a-format", false}, {both, "", false},
	}
	for _, tc := range cases {
		if got := tc.c.Carries(tc.fmt); got != tc.want {
			t.Errorf("%+v.Carries(%q) = %v, want %v", tc.c, tc.fmt, got, tc.want)
		}
	}
	if (Capability{}).Usable() || !eight.Usable() || !ten.Usable() {
		t.Error("Usable is not EightBit || TenBit")
	}
}

// A failed encode is not a working encoder even where it left a faithful-looking file behind:
// the probe requires the encode to succeed AND its output to be faithful.
func TestAvailable_AnEncodeThatFailsIsUnavailableEvenWithAGoodOutput(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, _ := encoder.Lookup("cpu")
	failsAfterWriting := func(ctx context.Context, spec encoder.Spec, pixelFormat, src, out string) error {
		if err := standIn(ffmpeg)(ctx, spec, pixelFormat, src, out); err != nil {
			t.Fatalf("the stand-in encode itself failed: %v", err)
		}
		return errors.New("exit status 1\nthe device went away")
	}
	c := Available(context.Background(), ffmpeg, ffprobe, spec, failsAfterWriting)
	if c.Usable() || !strings.Contains(c.Reason, "the encode failed: exit status 1") {
		t.Errorf("an encode that failed after writing a good file = %+v, want unusable", c)
	}
}

// TestAvailable_CPURealEncoderIsTrue proves Available says yes for a real,
// always-encodable CPU spec (libx265). REDS if the temp-file-and-ffprobe check is
// broken in a way that false-negatives a working encoder.
func TestAvailable_CPURealEncoderIsTrue(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, ok := encoder.Lookup("cpu")
	if !ok {
		t.Fatal("encoder.Lookup(cpu) failed")
	}
	if c := Available(context.Background(), ffmpeg, ffprobe, spec, standIn(ffmpeg)); !c.EightBit || !c.TenBit {
		t.Errorf("Available(cpu/libx265) = %+v, want usable at 8 and 10 bits - libx265 always works", c)
	}
}

// TestAvailable_SVTAV1RealEncoderIsTrue proves Available says yes for the other
// fully-testable-in-this-container encoder, SVT-AV1 (CPU-only, no device needed).
func TestAvailable_SVTAV1RealEncoderIsTrue(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, ok := encoder.Lookup("svtav1")
	if !ok {
		t.Fatal("encoder.Lookup(svtav1) failed")
	}
	if c := Available(context.Background(), ffmpeg, ffprobe, spec, standIn(ffmpeg)); !c.EightBit || !c.TenBit {
		t.Errorf("Available(svtav1/libsvtav1) = %+v, want usable at 8 and 10 bits - libsvtav1 runs on CPU", c)
	}
}

// TestAvailable_BogusCodecIsFalse proves Available says no for a codec name
// ffmpeg has never heard of - the base case a naive exit-code check would also
// catch, kept here as the negative control for the two real-encoder positives
// above.
func TestAvailable_BogusCodecIsFalse(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec := encoder.Spec{Key: "bogus", FFmpegCodec: "definitely_not_a_codec", TargetCodec: "hevc"}
	if c := Available(context.Background(), ffmpeg, ffprobe, spec, standIn(ffmpeg)); c.Usable() {
		t.Errorf("Available(bogus codec) = %+v, want unusable", c)
	}
}

// TestRequireAvailable_UnknownKeyErrors proves an unknown encoder key fails loud
// with a clear error rather than silently doing nothing.
func TestRequireAvailable_UnknownKeyErrors(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	if _, _, err := RequireAvailable(context.Background(), ffmpeg, ffprobe, "not_a_real_encoder", standIn(ffmpeg)); err == nil {
		t.Error("RequireAvailable(unknown key) = nil error, want an error")
	}
}

// TestRequireAvailable_CPUSucceeds proves the happy path: a known, working
// encoder resolves cleanly with no error.
func TestRequireAvailable_CPUSucceeds(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	spec, _, err := RequireAvailable(context.Background(), ffmpeg, ffprobe, "cpu", standIn(ffmpeg))
	if err != nil {
		t.Fatalf("RequireAvailable(cpu): %v", err)
	}
	if spec.TargetCodec != "hevc" {
		t.Errorf("spec.TargetCodec = %q, want hevc", spec.TargetCodec)
	}
}
