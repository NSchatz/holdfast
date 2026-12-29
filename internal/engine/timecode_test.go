package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// mkTimecode writes an H.264 and AAC file whose video is linked to a timecode track, in
// broadcast's drop-frame time.
func mkTimecode(t *testing.T, ffmpeg, path string) {
	t.Helper()
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=30000/1001",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-b:v", "8M", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-timecode", "01:02:03;04", "--", path)
}

// TestProcessFile_ATimecodeIsKeptInMatroska: Matroska has no timecode track and keeps the
// timecode as a tag of the video, which it spells its own way.
func TestProcessFile_ATimecodeIsKeptInMatroska(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	mkTimecode(t, ffmpeg, filepath.Join(d, "movie.mp4"))
	ts := run(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.ContainerExt = "mkv" })
	if !ledgerHas(t, ts, store.Done, "movie.mkv") {
		rows, _ := ts.List(context.Background(), nil, 0)
		t.Fatalf("not encoded: %+v", rows)
	}
	streams, ok := probe.New(ffmpeg, ffprobe).Streams(context.Background(), filepath.Join(d, "movie.mkv"))
	if !ok || len(streams) == 0 || streams[0].Timecode != "01:02:03;04" {
		t.Errorf("the replacement's streams are %+v, want the source's timecode on the video", streams)
	}
}

// timecodeTracks is the timecode of each timecode track a file carries.
func timecodeTracks(t *testing.T, ffmpeg, ffprobe, path string) []string {
	t.Helper()
	streams, ok := probe.New(ffmpeg, ffprobe).Streams(context.Background(), path)
	if !ok {
		t.Fatalf("the streams of %s could not be read", path)
	}
	var tracks []string
	for _, s := range streams {
		if s.TimecodeTrack {
			tracks = append(tracks, s.Timecode)
		}
	}
	return tracks
}

// TestProcessFile_ATimecodeTrackIsKept: an MP4 or MOV with a timecode track is encoded, not
// skipped as multi-video-stream, and its replacement has the same timecode track.
func TestProcessFile_ATimecodeTrackIsKept(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, name := range []string{"movie.mp4", "movie.mov"} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			src := filepath.Join(d, name)
			mkTimecode(t, ffmpeg, src)
			if got := timecodeTracks(t, ffmpeg, ffprobe, src); len(got) != 1 || got[0] != "01:02:03;04" {
				t.Fatalf("the fixture's timecode tracks are %q, so it proves nothing", got)
			}
			ts := run(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.ContainerExt = "source" })
			if !ledgerHas(t, ts, store.Done, name) {
				t.Fatalf("not encoded: skip reason %q", skipReason(t, ts, name))
			}
			if got := codecOf(t, ffprobe, src); got != "hevc" {
				t.Fatalf("the file is still %q", got)
			}
			if got := timecodeTracks(t, ffmpeg, ffprobe, src); len(got) != 1 || got[0] != "01:02:03;04" {
				t.Errorf("the replacement's timecode tracks are %q, want the source's 01:02:03;04", got)
			}
		})
	}
}

// TestProcessFile_ATransportStreamIsStillSkipped: a video listed under a programme is a shape
// nobody established, so the file is left as it is.
func TestProcessFile_ATransportStreamIsStillSkipped(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.ts")
	mkH264(t, ffmpeg, src, "8M")
	before := md5f(t, src)
	ts := run(t, ffmpeg, ffprobe, d, nil, nil)
	if got := skipReason(t, ts, "movie.ts"); got != SkipMultiVideoStream {
		t.Errorf("skip reason = %q, want %q", got, SkipMultiVideoStream)
	}
	if md5f(t, src) != before {
		t.Error("the source changed")
	}
}

// TestIntendedMap_RejectsAnOutputWithoutTheTimecode: the timecode track is a data stream, which
// no tally counts, so the plan holds the output to its timecode.
func TestIntendedMap_RejectsAnOutputWithoutTheTimecode(t *testing.T) {
	video := func(timecode string) probe.Stream {
		return probe.Stream{Type: probe.TypeVideo, Codec: "h264", Timecode: timecode}
	}
	track := probe.Stream{Index: 1, Type: probe.TypeData, Timecode: "01:00:00:00", TimecodeTrack: true}
	for name, tc := range map[string]struct {
		source  []probe.Stream
		output  probe.Stream
		refused bool
	}{
		"kept":                         {[]probe.Stream{video("01:00:00:00"), track}, video("01:00:00:00"), false},
		"lost":                         {[]probe.Stream{video("01:00:00:00"), track}, video(""), true},
		"changed":                      {[]probe.Stream{video("01:00:00:00"), track}, video("00:00:00:00"), true},
		"a tag with no timecode track": {[]probe.Stream{video("01:00:00:00")}, video(""), false},
		"a track of another timecode":  {[]probe.Stream{video(""), track}, video(""), false},
	} {
		t.Run(name, func(t *testing.T) {
			err := DeriveStreamPlan(tc.source, config.Profile{}, "h264").CheckOutput([]probe.Stream{tc.output})
			if (err != nil) != tc.refused {
				t.Fatalf("CheckOutput = %v, want refused %v", err, tc.refused)
			}
			if err != nil && !strings.Contains(err.Error(), "01:00:00:00") {
				t.Errorf("the refusal does not name the timecode: %v", err)
			}
		})
	}
}
