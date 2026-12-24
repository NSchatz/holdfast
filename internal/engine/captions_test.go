package engine

import (
	"bytes"
	"context"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// CLOSED CAPTIONS INSIDE THE VIDEO (docs/design/encode-plan.md#closed-captions): a film whose
// pictures carry CEA-608 captions, through a whole job, with the text read back off the
// replacement by ffmpeg's own caption decoder.

// line21 is the CEA-608 byte pairs that put text on the screen: a pop-on caption, its control
// codes sent twice as a broadcast sends them, every byte with odd parity.
func line21(text string) [][2]byte {
	pairs := [][2]byte{{0x14, 0x20}, {0x14, 0x20}, {0x14, 0x2e}, {0x14, 0x2e}, {0x14, 0x70}, {0x14, 0x70}}
	for i := 0; i+1 < len(text); i += 2 {
		pairs = append(pairs, [2]byte{text[i], text[i+1]})
	}
	pairs = append(pairs, [2]byte{0x14, 0x2f}, [2]byte{0x14, 0x2f})
	for i := range pairs {
		for j, b := range pairs[i] {
			if bits.OnesCount8(b)%2 == 0 {
				pairs[i][j] |= 0x80
			}
		}
	}
	return pairs
}

// mkCaptioned writes an H.264 film of 48 pictures at 12 fps with a caption message ahead of every
// picture from the one numbered from on, as a broadcast carries them: one pair for the first
// field, and an empty one for the second.
func mkCaptioned(t *testing.T, ffmpeg, path string, from int) {
	t.Helper()
	dir := t.TempDir()
	bare, captioned := filepath.Join(dir, "bare.h264"), filepath.Join(dir, "captioned.h264")
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=4:size=320x240:rate=12",
		"-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-b:v", "8M", "-pix_fmt", "yuv420p", "-f", "h264", "--", bare)
	b, err := os.ReadFile(bare)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	text, picture := line21("HOLDFAST CAPTION"), 0
	for _, nal := range bytes.Split(b, []byte{0, 0, 1})[1:] {
		nal = bytes.TrimRight(nal, "\x00")
		if kind := nal[0] & 0x1f; (kind == 1 || kind == 5) && nal[1]&0x80 != 0 { // a picture's first slice
			if picture >= from {
				pair := [2]byte{0x80, 0x80}
				if n := picture - from; n < len(text) {
					pair = text[n]
				}
				out = append(out, 0, 0, 0, 1, 0x06, 0x04, 17, 0xb5, 0x00, 0x31, 'G', 'A', '9', '4', 0x03, 0x42, 0xff,
					0xfc, pair[0], pair[1], 0xfd, 0x80, 0x80, 0xff, 0x80)
			}
			picture++
		}
		out = append(append(out, 0, 0, 0, 1), nal...)
	}
	if picture != 48 {
		t.Fatalf("the fixture has %d pictures, want 48", picture)
	}
	if err := os.WriteFile(captioned, out, 0o644); err != nil {
		t.Fatal(err)
	}
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-r", "12", "-i", captioned, "-c", "copy", "--", path)
}

// captionText is the captions a player reads out of path's video, as ffmpeg's decoder writes them:
// when each is on the screen, and what it says.
func captionText(t *testing.T, ffmpeg, path string) string {
	t.Helper()
	cmd := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-f", "lavfi",
		"-i", "movie="+filepath.Base(path)+"[out0+subcc]", "-map", "0:1", "-f", "srt", "-")
	cmd.Dir = filepath.Dir(path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("read the captions of %s: %v\n%s", path, err, out)
	}
	return string(out)
}

// TestCaptions_TheClosedCaptionsInsideTheVideoSurviveTheReplacement: a film whose captions begin
// three quarters of the way in - past anything a probe of its start could see - is replaced, and
// the replacement says the same words at the same times.
func TestCaptions_TheClosedCaptionsInsideTheVideoSurviveTheReplacement(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	root := t.TempDir()
	src := filepath.Join(root, "film.mkv")
	mkCaptioned(t, ffmpeg, src, 30)
	want := captionText(t, ffmpeg, src)
	if !strings.Contains(want, "HOLDFAST CAPTION") {
		t.Fatalf("the fixture carries no caption: %q", want)
	}
	eng := buildEngine(t, ffmpeg, ffprobe, root, nil, nil)
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := codecOf(t, ffprobe, src); got != "hevc" {
		t.Fatalf("the film was not replaced (codec %q)", got)
	}
	if got := captionText(t, ffmpeg, src); got != want {
		t.Errorf("the replacement's captions are %q, the film's were %q", got, want)
	}
}

// mkDVDCaptioned writes an MPEG-2 film of 48 pictures whose captions travel as a DVD's do: in the
// user data ahead of each GOP, the line 21 data of all its frames at once.
func mkDVDCaptioned(gop int) func(t *testing.T, ffmpeg, path string) {
	return func(t *testing.T, ffmpeg, path string) {
		t.Helper()
		dir := t.TempDir()
		bare, captioned := filepath.Join(dir, "bare.m2v"), filepath.Join(dir, "captioned.m2v")
		ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=24",
			"-c:v", "mpeg2video", "-bf", "0", "-g", strconv.Itoa(gop), "-b:v", "8M", "-pix_fmt", "yuv420p", "-f", "mpeg2video", "--", bare)
		b, err := os.ReadFile(bare)
		if err != nil {
			t.Fatal(err)
		}
		text := line21("HOLDFAST CAPTION")
		units := bytes.Split(b, []byte{0, 0, 1})
		var out []byte
		for _, unit := range units[1:] {
			out = append(append(out, 0, 0, 1), unit...)
			if unit[0] != 0xb8 { // a GOP header
				continue
			}
			out = append(out, 0, 0, 1, 0xb2, 'C', 'C', 0x01, 0xf8, 0x80|byte(gop)<<1)
			for range gop {
				pair := [2]byte{0x80, 0x80}
				if len(text) > 0 {
					pair, text = text[0], text[1:]
				}
				out = append(out, 0xff, pair[0], pair[1], 0xfe, 0x80, 0x80)
			}
		}
		if err := os.WriteFile(captioned, out, 0o644); err != nil {
			t.Fatal(err)
		}
		ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-r", "24", "-i", captioned, "-c", "copy",
			"-bsf:v", "setts=dts=N:pts=N:time_base=1/24", "--", path)
	}
}

// captionJob is one job over a film made by mkSrc, and what it left.
type captionJob struct {
	src, before string
	// text is what the captions of the film said before the job.
	text, log string
	st        *testStore
	events    []Event
}

// runCaptionJob runs one job with holdfast's own encoder, or with enc where it is set. The
// prober runs scan where it is set, in ffmpeg's place.
func runCaptionJob(t *testing.T, mkSrc func(t *testing.T, ffmpeg, path string), enc Encoder, scan string,
	mutate func(*config.Config)) captionJob {
	t.Helper()
	ffmpeg, ffprobe := tools(t)
	root := t.TempDir()
	job := captionJob{src: filepath.Join(root, "film.mkv"), st: newTestStore(t, root)}
	mkSrc(t, ffmpeg, job.src)
	job.before, job.text = md5f(t, job.src), captionText(t, ffmpeg, job.src)
	cfg := baseCfg(root)
	cfg.VmafEnable = boolPtr(false)
	if mutate != nil {
		mutate(&cfg)
	}
	if enc == nil {
		enc = FFmpegEncoder{FFmpeg: ffmpeg, Cfg: cfg, Probe: probe.New(ffmpeg, ffprobe)}
	}
	if scan == "" {
		scan = ffmpeg
	}
	var log bytes.Buffer
	var seen collector
	eng := New(cfg, probe.New(scan, ffprobe), enc, job.st, captureLogger(&log))
	eng.Observer = seen.observe
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	job.log, job.events = log.String(), seen.snapshot()
	return job
}

// captioned is a film whose every picture carries a caption message.
func captioned(t *testing.T, ffmpeg, path string) { mkCaptioned(t, ffmpeg, path, 0) }

// writesCaptions stands in for an encoder that writes the captions it is handed, and the plain
// gopEncoder for one that does not: each is libx265 at this configuration's pixel format.
func writesCaptions(ffmpeg string) Encoder {
	return EncoderFunc(func(ctx context.Context, in, out string, _ *probe.VideoProps) error {
		return exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-y", "-i", in, "-map", "0",
			"-c", "copy", "-c:v", "libx265", "-a53cc", "1", "-preset", "ultrafast", "-crf", "30", "-pix_fmt", "yuv420p10le",
			"-x265-params", "log-level=error", "-f", "matroska", "--", out).Run()
	})
}

// failsTheScan is ffmpeg, but for the caption scan of a file whose name has part in it, which
// fails.
func failsTheScan(t *testing.T, ffmpeg, part string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in *" + part + "*filter_units*) echo cannot read it >&2; exit 1;; esac\n" +
		"exec " + ffmpeg + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCaptions_TheRowSaysWhatBecameOfThem: a film with captions is replaced whatever its encoder
// does with them, and its row says what that was: kept, lost with one warning that names the
// encoder, or unknown. A film without any, and a remux, say nothing.
func TestCaptions_TheRowSaysWhatBecameOfThem(t *testing.T) {
	ffmpeg, _ := tools(t)
	hardware := func(c *config.Config) { c.Encoder = "nvenc" }
	drops := gopEncoder(ffmpeg, closedGOPParams, "matroska", nil)(t)
	for name, tc := range map[string]struct {
		src     func(t *testing.T, ffmpeg, path string)
		enc     Encoder
		scan    string
		mutate  func(*config.Config)
		want    string
		warning string
	}{
		"libx265 is told to keep them":                  {src: captioned, want: CaptionsKept},
		"libsvtav1 writes none":                         {src: captioned, mutate: func(c *config.Config) { c.Encoder = "svtav1" }, want: CaptionsLost, warning: "encoder=svtav1"},
		"a hardware encoder that writes them":           {src: captioned, enc: writesCaptions(ffmpeg), mutate: hardware, want: CaptionsKept},
		"a hardware encoder that does not":              {src: captioned, enc: drops, mutate: hardware, want: CaptionsLost, warning: "encoder=nvenc"},
		"a DVD's":                                       {src: mkDVDCaptioned(12), want: CaptionsKept},
		"a DVD's, more on a picture than ffmpeg writes": {src: mkDVDCaptioned(16), want: CaptionsLost, warning: "more of them on one picture"},
		"a source that cannot be read for them":         {src: captioned, scan: failsTheScan(t, ffmpeg, ""), want: CaptionsUnknown, warning: "could not be read"},
		"a film without any":                            {src: func(t *testing.T, ffmpeg, path string) { mkH264(t, ffmpeg, path, "8M") }},
	} {
		t.Run(name, func(t *testing.T) {
			job := runCaptionJob(t, tc.src, tc.enc, tc.scan, tc.mutate)
			row := rowFor(t, job.st, job.src)
			if row.Status != store.Done {
				t.Fatalf("status %q, want done: %s", row.Status, row.Outcome.Reason)
			}
			if row.Outcome.ClosedCaptions != tc.want {
				t.Errorf("the row says %q, want %q", row.Outcome.ClosedCaptions, tc.want)
			}
			if got := captionText(t, ffmpeg, job.src); tc.want == CaptionsKept && got != job.text {
				t.Errorf("the replacement's captions are %q, the film's were %q", got, job.text)
			}
			var warned []string
			for line := range strings.Lines(job.log) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, "caption") {
					warned = append(warned, line)
				}
			}
			switch {
			case tc.warning == "" && len(warned) != 0:
				t.Errorf("it warned about captions: %v", warned)
			case tc.warning != "" && (len(warned) != 1 || !strings.Contains(warned[0], tc.warning)):
				t.Errorf("it warned %q, want one line with %q", warned, tc.warning)
			}
		})
	}
}

// TestCaptions_TheGateHoldsTheOutputToWhatTheCommandLinePromised: libx265 was told to write the
// captions, so an output of its plan without them is refused, for good, and the film that has them
// is kept. One whose captions could not be looked for is refused until they can be.
func TestCaptions_TheGateHoldsTheOutputToWhatTheCommandLinePromised(t *testing.T) {
	ffmpeg, _ := tools(t)
	t.Run("lost", func(t *testing.T) {
		job := runCaptionJob(t, captioned, gopEncoder(ffmpeg, closedGOPParams, "matroska", nil)(t), "", nil)
		requireRejectedBy(t, GateFidelity, store.FailureDeterministic, job.src, job.before, job.st, job.events,
			"output fidelity:", "closed-captions: want the source's 96 caption byte pairs, on 48 pictures, got 0, on 0",
			"The source is kept")
		if row := rowFor(t, job.st, job.src); row.Outcome.ClosedCaptions != CaptionsLost {
			t.Errorf("the row says %q, want %q", row.Outcome.ClosedCaptions, CaptionsLost)
		}
	})
	t.Run("not looked for", func(t *testing.T) {
		job := runCaptionJob(t, captioned, nil, failsTheScan(t, ffmpeg, TempSuffix), nil)
		requireRejectedBy(t, GateFidelity, store.FailureTransient, job.src, job.before, job.st, job.events,
			"output fidelity: the closed captions the plan declares could not be looked for", "The source is kept")
	})
}

// TestCaptions_TheCommandLineNamesThemOnlyWhereTheSourceHasThem: the option goes to the encoders
// that take it, for a source that carries captions they can write whole, and for one that could
// not be read; and a node is leased it. Every other command line is what it was.
func TestCaptions_TheCommandLineNamesThemOnlyWhereTheSourceHasThem(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	src := filepath.Join(t.TempDir(), "film.mkv")
	mkH264(t, ffmpeg, src, "1M")
	props := probe.New(ffmpeg, ffprobe).VideoProps(context.Background(), src)
	some := sourceCaptions{Captions: probe.Captions{Messages: 100, Pairs: 200, LeadPairs: 96, Largest: maxCaptionPairs}}
	past := some
	past.Largest++
	for name, tc := range map[string]struct {
		encoder  string
		captions sourceCaptions
		remux    bool
		want     bool
	}{
		"libx265":                    {encoder: "cpu", captions: some, want: true},
		"libx264":                    {encoder: "x264", captions: some, want: true},
		"none in the source":         {encoder: "cpu"},
		"not known":                  {encoder: "cpu", captions: sourceCaptions{unknown: true}, want: true},
		"too many on one picture":    {encoder: "cpu", captions: past},
		"libsvtav1 has no option":    {encoder: "svtav1", captions: some},
		"hardware is left to ffmpeg": {encoder: "nvenc", captions: some},
		"a remux copies them":        {encoder: "cpu", captions: some, remux: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := baseCfg(filepath.Dir(src))
			cfg.Encoder, cfg.RemuxOnly = tc.encoder, boolPtr(tc.remux)
			prof := cfg.TopLevelProfile()
			plan, err := deriveEncodePlan(planInputs{settings: cfg.TranscodeIn(prof, src), prof: prof, source: src, output: "f.mkv",
				streams:  DeriveStreamPlan([]probe.Stream{{Type: probe.TypeVideo, Codec: "h264"}}, prof, "h264"),
				snapshot: func() (*probe.VideoProps, error) { return props, nil }, captions: tc.captions})
			if err != nil {
				t.Fatal(err)
			}
			_, body, err := plan.leaseArgs()
			if err != nil {
				t.Fatal(err)
			}
			if at := slices.Index(body, "-a53cc"); (at >= 0) != tc.want || (tc.want && body[at+1] != "1") {
				t.Errorf("the command line asks for captions: %v, want %v: %v", at >= 0, tc.want, body)
			}
			if tc.want {
				return
			}
			plan.Video.Captions.Keep = true
			if _, _, err := plan.leaseArgs(); tc.encoder != "cpu" || tc.remux {
				if err == nil || !strings.Contains(err.Error(), "closed captions") {
					t.Errorf("a plan that claims to keep them is built: %v", err)
				}
			}
		})
	}
}

// TestCaptions_AnOutputCarriesThemAllButTheStart: a decoder may never show the pictures an open GOP
// leads in with, and their captions go with them; nothing else may be missing.
func TestCaptions_AnOutputCarriesThemAllButTheStart(t *testing.T) {
	plan := CaptionPlan{Source: probe.Captions{Pairs: 1000, LeadPairs: 96}}
	short := CaptionPlan{Source: probe.Captions{Pairs: 40, LeadPairs: 40}}
	for name, tc := range map[string]struct {
		plan CaptionPlan
		out  int
		want bool
	}{
		"all":                        {plan, 1000, true},
		"all but the start":          {plan, 904, true},
		"one more":                   {plan, 903, false},
		"none":                       {plan, 0, false},
		"some of a few":              {short, 1, true},
		"none of a few":              {short, 0, false},
		"some where it is not known": {CaptionPlan{Unknown: true}, 1, true},
	} {
		if got := tc.plan.carriedBy(probe.Captions{Pairs: tc.out}); got != tc.want {
			t.Errorf("%s: carried = %v, want %v", name, got, tc.want)
		}
	}
}
