package vmaf

// Which frame of the source each frame of the output is compared with, through real ffmpeg and
// real libvmaf (docs/design/quality-gate.md#pairing).

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The shipped floors: min_vmaf and vmaf_min_pool.
const (
	shippedMean = 95.0
	shippedMin  = 60.0
)

func passesTheFloors(r Result) bool { return r.HarmonicMean >= shippedMean && r.Min >= shippedMin }

// pairingFrames is how many frames each clip below carries.
const pairingFrames = 48

// pairingSource writes a moving picture of pairingFrames frames at rate, with an AAC track, into
// dir. At a rate over 1001 its frames do not fall on whole milliseconds, which is what Matroska
// stores, and AAC's 21 ms lead over the picture is more than a frame at 59.94 fps: a container
// either counts it in its start or does not.
func pairingSource(t *testing.T, bin, dir, rate, ext string) string {
	t.Helper()
	src := filepath.Join(dir, "source."+ext)
	mustFF(t, bin, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate="+rate, "-f", "lavfi", "-i", "sine=duration=2",
		"-frames:v", strconv.Itoa(pairingFrames), "-shortest", "-c:v", "libx264", "-preset", "ultrafast", "-crf", "10",
		"-pix_fmt", "yuv420p", "-c:a", "aac", src)
	return src
}

// pairingEncode encodes src the way an encode of this program does, every frame at its own time
// (docs/design/encode-plan.md#timestamps), with vf, if any, between the source and the encoder.
func pairingEncode(t *testing.T, bin, src, out, vf string) {
	t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", src, "-map", "0", "-c", "copy",
		"-c:v", "libx265", "-preset", "ultrafast", "-crf", "8", "-x265-params", "log-level=error",
		"-pix_fmt", "yuv420p10le", "-fps_mode", "passthrough", "-enc_time_base:v", "demux"}
	if vf != "" {
		args = append(args, "-vf", vf)
	}
	mustFF(t, bin, append(args, out)...)
}

func mustScore(t *testing.T, bin string, r Request) Result {
	t.Helper()
	res, err := Score(context.Background(), bin, r)
	if err != nil {
		t.Fatalf("Score(%s): %v", filepath.Base(r.Distorted), err)
	}
	return res
}

// TestScore_TheContainerDoesNotMoveTheFigures: one encode, its packets copied into every kind of
// container, is the same pictures in the same order, so every copy scores what the encode scores
// in the source's own container, to the last digit. Matroska rounds each frame's time to a
// millisecond; MPEG-TS counts the sound's lead in the container's start and MP4 does not; a file
// without its sound, or whose first stream was left out, starts somewhere else.
func TestScore_TheContainerDoesNotMoveTheFigures(t *testing.T) {
	bin := ffmpegBin()
	if _, err := exec.LookPath(bin); err != nil {
		t.Fatalf("::error:: ffmpeg required for the frame-pairing proof: %v", err)
	}
	dir := t.TempDir()
	src := pairingSource(t, bin, dir, "60000/1001", "mp4")
	out := filepath.Join(dir, "out.mp4")
	pairingEncode(t, bin, src, out, "")
	want := mustScore(t, bin, req(out, src))
	if !passesTheFloors(want) {
		t.Fatalf("fixture drifted: a faithful encode scores %.2f, worst frame %.2f, in its source's own container",
			want.HarmonicMean, want.Min)
	}

	t.Run("and the figures are what pairing by time gives where both files keep one clock", func(t *testing.T) {
		logPath := filepath.Join(dir, "by-time.json")
		graph := BuildFilter(req(out, src), logPath)
		byTime := strings.ReplaceAll(graph, numberFrames+",", "")
		if strings.Count(graph, numberFrames) != 2 || strings.Contains(byTime, NumberFilter) {
			t.Fatalf("the graph does not number the frames of both sides once each: %s", graph)
		}
		mustFF(t, bin, "-hide_banner", "-nostdin", "-loglevel", "error", "-y", "-i", out, "-i", src,
			"-lavfi", byTime, "-f", "null", "-")
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		var log vmafLog
		if err := json.Unmarshal(raw, &log); err != nil {
			t.Fatal(err)
		}
		if v := log.PooledMetrics.VMAF; *v.HarmonicMean != want.HarmonicMean || *v.Min != want.Min {
			t.Errorf("paired by time these two files score %.4f, worst frame %.4f, and Score says %.4f and %.4f: "+
				"the figures of an ordinary job moved", *v.HarmonicMean, *v.Min, want.HarmonicMean, want.Min)
		}
	})

	for _, tc := range []struct {
		name, file string
		args       []string
	}{
		{"Matroska", "a.mkv", []string{"-map", "0"}},
		{"MPEG-TS", "b.ts", []string{"-map", "0"}},
		{"MOV", "c.mov", []string{"-map", "0"}},
		{"Matroska, its sound left out", "d.mkv", []string{"-map", "0:v"}},
		{"Matroska, its picture 30 ms after the start", "e.mkv", []string{"-map", "0:v", "-output_ts_offset", "0.030"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := filepath.Join(dir, tc.file)
			mustFF(t, bin, append(append([]string{"-hide_banner", "-loglevel", "error", "-y", "-i", out}, tc.args...),
				"-c", "copy", f)...)
			if got := mustScore(t, bin, req(f, src)); got != want {
				t.Errorf("the same pictures score %.4f, worst frame %.4f, chroma %.4f, want the %.4f, %.4f and %.4f they "+
					"score in the source's container: a frame was compared with another frame of the source",
					got.HarmonicMean, got.Min, got.ChromaMin, want.HarmonicMean, want.Min, want.ChromaMin)
			}
		})
	}
}

// TestScore_APictureOutOfItsPlaceIsRefused: a pairing that finds each output frame the source
// frame it looks most like would score these as perfect. Each is refused by the shipped floors
// though every picture in it is a faithful encode of some picture of the source.
//
// The first five keep the source's own set of times, so the timing check passes them and this gate
// is the only one that can see them. The last two it refuses first, by count.
func TestScore_APictureOutOfItsPlaceIsRefused(t *testing.T) {
	bin := ffmpegBin()
	if _, err := exec.LookPath(bin); err != nil {
		t.Fatalf("::error:: ffmpeg required for the frame-pairing proof: %v", err)
	}
	dir := t.TempDir()
	src := pairingSource(t, bin, dir, "24", "mkv")
	good := filepath.Join(dir, "good.mkv")
	pairingEncode(t, bin, src, good, "")
	if got := mustScore(t, bin, req(good, src)); !passesTheFloors(got) {
		t.Fatalf("fixture drifted: a faithful encode scores %.2f, worst frame %.2f", got.HarmonicMean, got.Min)
	}
	times := packetTimes(t, good)
	shown := append([]int64(nil), times...)
	sort.Slice(shown, func(i, j int) bool { return shown[i] < shown[j] })
	if len(times) != pairingFrames || sort.SliceIsSorted(times, func(i, j int) bool { return times[i] < times[j] }) {
		t.Fatalf("fixture drifted: want %d packets with B-frames among them, got the times %v", pairingFrames, times)
	}

	for _, tc := range []struct {
		name  string
		vf    string                       // the pictures put out of place before the encode
		times func(i int, own int64) int64 // or the faithful encode's packets given each other's times
	}{
		{name: "the first picture lost and the last one doubled, every time kept",
			vf: "trim=start_frame=1,tpad=stop=1:stop_mode=clone"},
		{name: "twelve frames that show the picture before",
			vf: "split[a][b];[b]tpad=start=1:start_mode=clone[c];" +
				"[a][c]overlay=enable='between(n,20,31)':format=yuv420,trim=end_frame=" + strconv.Itoa(pairingFrames)},
		{name: "one second frozen", vf: "split[a][b];[a][b]freezeframes=first=12:last=35:replace=12"},
		{name: "two neighbours with each other's times", times: func(_ int, own int64) int64 {
			switch own {
			case shown[20]:
				return shown[21]
			case shown[21]:
				return shown[20]
			}
			return own
		}},
		{name: "every picture timed in the order it is stored", times: func(i int, _ int64) int64 { return shown[i] }},
		{name: "one frame dropped", vf: "select='not(eq(n,20))'"},
		{name: "one frame doubled between two others",
			vf: "split[a][b];[b]select='eq(n,20)',setpts=PTS+0.02/TB[c];[a][c]interleave"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.mkv")
			if tc.vf != "" {
				pairingEncode(t, bin, src, out, tc.vf)
			} else {
				terms := make([]string, len(times))
				for i, own := range times {
					terms[i] = "eq(N," + strconv.Itoa(i) + ")*" + strconv.FormatInt(tc.times(i, own), 10)
				}
				mustFF(t, bin, "-hide_banner", "-loglevel", "error", "-y", "-i", good, "-map", "0", "-c", "copy",
					"-bsf:v", "setts=pts='"+strings.Join(terms, "+")+"'", out)
			}
			if got := mustScore(t, bin, req(out, src)); passesTheFloors(got) {
				t.Errorf("an output with a picture out of its place scores %.2f, worst frame %.2f, and passes the floors "+
					"of %.0f and %.0f", got.HarmonicMean, got.Min, shippedMean, shippedMin)
			}
		})
	}
}

// packetTimes is the presentation time of each of f's video packets, in the order they are stored.
func packetTimes(t *testing.T, f string) []int64 {
	t.Helper()
	bin := os.Getenv("HOLDFAST_FFPROBE")
	if bin == "" {
		bin = "ffprobe"
	}
	out, err := exec.Command(bin, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts",
		"-of", "csv=p=0", "--", f).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", f, err)
	}
	var times []int64
	for _, field := range strings.Fields(string(out)) {
		n, err := strconv.ParseInt(strings.Trim(field, ","), 10, 64)
		if err != nil {
			t.Fatalf("ffprobe %s: %v", f, err)
		}
		times = append(times, n)
	}
	return times
}
