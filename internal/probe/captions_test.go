package probe

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

// sei is an H.264 or HEVC registered SEI message of A/53 caption data as filter_units hands it on:
// its type, a size that is right but for extra, and n pairs under flags.
func sei(flags byte, n, extra int) string {
	return "\x06\x04" + string(rune(3*n+11+extra)) + "\xb5\x00\x31GA94\x03" + string([]byte{flags | byte(n), 0xff}) +
		strings.Repeat("\xfc\x94\x2c", n) + "\xff\x80"
}

// dvd is a DVD's caption user data for n frames.
func dvd(n int) string {
	return "\x00\x00\x01\xb2CC\x01\xf8\x9e" + strings.Repeat("\xff\x94\x2c\xfe\x80\x80", n)
}

const (
	a53User  = "\x00\x00\x01\xb2GA94\x03\x42\xff\xfc\x94\x2c\xfd\x80\x80\xff"
	scteUser = "\x00\x00\x01\xb2\x03\x81\x10\x00\x00\x00\x00\x00\x00\x00\x00"
	dishUser = "\x00\x00\x01\xb2\x05\x02\x00\x00\x00\x00\x00\x02\x09\x94\x2c\x04\x00\x00\x00\x00"
)

// TestCountCaptions: the count of what each codec's units hold, in every form ffmpeg's decoder
// reads captions from, wherever a read or a window of the scan ends.
func TestCountCaptions(t *testing.T) {
	other := "\x06\x05\x20" + strings.Repeat("x264 options ", 40)
	for name, tc := range map[string]struct {
		codec, units string
		want         Captions
	}{
		"none":                          {"h264", other, Captions{}},
		"nothing at all":                {"h264", "", Captions{}},
		"h264":                          {"h264", sei(0x40, 2, 0) + other + sei(0x40, 20, 0), Captions{2, 22, 22, 20}},
		"h264, padded":                  {"h264", sei(0x40, 2, 3), Captions{1, 2, 2, 2}},
		"h264, a size of two bytes":     {"h264", "\x06\x04\xff\x05" + sei(0x40, 31, 0)[3:], Captions{1, 31, 31, 31}},
		"h264, too short for its count": {"h264", sei(0x40, 2, -1), Captions{}},
		"h264, not for processing":      {"h264", sei(0x00, 2, 0), Captions{}},
		"h264, no pairs":                {"h264", sei(0x40, 0, 0), Captions{}},
		"hevc":                          {"hevc", sei(0x40, 25, 0), Captions{1, 25, 25, 25}},
		"av1":                           {"av1", "\x2a\x17\x04" + sei(0x40, 2, 0)[3:], Captions{1, 2, 2, 2}},
		"mpeg2 broadcast":               {"mpeg2video", a53User + a53User, Captions{2, 4, 4, 2}},
		"mpeg2 DVD":                     {"mpeg2video", dvd(15) + dvd(18), Captions{2, 66, 66, 36}},
		"mpeg2 cable":                   {"mpeg2video", scteUser, Captions{1, 2, 2, 2}},
		"mpeg2 satellite":               {"mpeg2video", dishUser, Captions{1, 1, 1, 1}},
		"mpeg2, one form of two":        {"mpeg2video", a53User + scteUser + a53User, Captions{2, 4, 4, 2}},
		"mpeg2, other user data":        {"mpeg2video", "\x00\x00\x01\xb2DTG1\x41\xf9\x00\x00" + "\x00\x00\x01\xb2\x03", Captions{}},
		"the lead is the first 48":      {"h264", strings.Repeat(sei(0x40, 2, 0), 50), Captions{50, 100, 96, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			whole, err := countCaptions(strings.NewReader(tc.units), tc.codec)
			if err != nil || whole != tc.want {
				t.Errorf("counted %+v (%v), want %+v", whole, err, tc.want)
			}
			if bytewise, err := countCaptions(iotest.OneByteReader(strings.NewReader(tc.units)), tc.codec); err != nil || bytewise != tc.want {
				t.Errorf("a byte at a time: counted %+v (%v), want %+v", bytewise, err, tc.want)
			}
		})
	}
	// A message at every offset around the end of a window, after units that hold none.
	for pad := captionWindow - 160; pad < captionWindow+16; pad++ {
		got, err := countCaptions(strings.NewReader(strings.Repeat("p", pad)+sei(0x40, 31, 0)+other), "h264")
		if want := (Captions{1, 31, 31, 31}); err != nil || got != want {
			t.Fatalf("a message %d bytes in: counted %+v (%v), want %+v", pad, got, err, want)
		}
	}
	if _, err := countCaptions(iotest.ErrReader(iotest.ErrTimeout), "h264"); err == nil {
		t.Error("a read that failed is counted as no captions")
	}
}

// TestCaptions_AFileThatCannotBeReadIsNotOneWithout runs the pinned ffmpeg: each codec's units are
// ones its filter takes, a film without captions has none, and a file that cannot be read, or not
// to its end, is an error. A film that has them, late ones included, goes through a whole job in
// internal/engine (TestCaptions_TheClosedCaptionsInsideTheVideoSurviveTheReplacement).
func TestCaptions_AFileThatCannotBeReadIsNotOneWithout(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("the pinned ffmpeg is required: %v", err)
	}
	p, dir := New(ffmpeg, "ffprobe"), t.TempDir()
	mk := func(name string, args ...string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		args = append([]string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=2:size=64x48:rate=12"}, args...)
		if out, err := exec.Command(ffmpeg, append(args, "--", path)...).CombinedOutput(); err != nil {
			t.Fatalf("make %s: %v\n%s", name, err, out)
		}
		return path
	}
	for codec, args := range map[string][]string{
		"h264":       {"-c:v", "libx264", "-preset", "ultrafast"},
		"hevc":       {"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error"},
		"mpeg2video": {"-c:v", "mpeg2video"},
		"av1":        {"-c:v", "libsvtav1", "-preset", "13", "-svtav1-params", "lp=1"},
	} {
		if !CanCarryCaptions(codec) {
			t.Errorf("%s is said to carry none", codec)
		}
		if got, err := p.Captions(context.Background(), mk(codec+".mkv", args...), codec); err != nil || got != (Captions{}) {
			t.Errorf("%s without captions: %+v, %v", codec, got, err)
		}
	}
	if CanCarryCaptions("vc1") {
		t.Error("vc1 is said to carry captions this build can read")
	}
	if _, err := p.Captions(context.Background(), filepath.Join(dir, "h264.mkv"), "vc1"); err == nil {
		t.Error("a codec no caption can be read from has none, and no error says so")
	}
	if _, err := p.Captions(context.Background(), filepath.Join(dir, "missing.mkv"), "h264"); err == nil || !strings.Contains(err.Error(), "No such file") {
		t.Errorf("a missing file: err = %v, want what ffmpeg said of it", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Captions(ctx, filepath.Join(dir, "h264.mkv"), "h264"); err == nil {
		t.Error("a cancelled read is counted as no captions")
	}
}
