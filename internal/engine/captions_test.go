package engine

import (
	"bytes"
	"context"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
