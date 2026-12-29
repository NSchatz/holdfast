package probe

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestVideoStreams_AListingBesideTheStreams: a programme or a stream group names the file's
// streams a second time. Only a video linked to a timecode ffmpeg writes again is established by
// it; every other such shape is not.
func TestVideoStreams_AListingBesideTheStreams(t *testing.T) {
	const (
		film    = `{"index": 0, "codec_type": "video", "avg_frame_rate": "24/1", "disposition": {"attached_pic": 0}, "tags": {"timecode": "01:00:00:00"}}`
		linked  = `{"index": 0, "codec_type": "video"}`
		tmcd    = `{"index": 2, "codec_type": "data", "codec_tag_string": "tmcd", "nb_frames": "1", "avg_frame_rate": "16000/667", "tags": {"timecode": "01:00:00:00"}}`
		program = `{"nb_streams": 2, "streams": [` + linked + `]}`
	)
	group := func(kind string, streams ...string) string {
		return `{"type": "` + kind + `", "streams": [` + strings.Join(streams, ", ") + "]}"
	}
	shape := func(programs, groups string, streams ...string) string {
		return `{"programs": [` + programs + `], "stream_groups": [` + groups + `], "streams": [` + strings.Join(streams, ", ") + "]}"
	}
	timecodeGroup := group("Track Reference", linked, tmcd)
	one := []VideoStream{{Index: 0}}
	for name, tc := range map[string]struct {
		answer string
		want   []VideoStream // nil where nothing is established
	}{
		"no listing":                         {shape("", "", film, audioRow), one},
		"a video and its timecode track":     {shape("", timecodeGroup, film, audioRow, tmcd), one},
		"a cover picture beside them":        {shape("", timecodeGroup, film, tmcd, videoRow(3, 1)), []VideoStream{{Index: 0}, {Index: 3, AttachedPicture: true}}},
		"two videos stay two":                {shape("", timecodeGroup, film, tmcd, videoRow(3, 0)), []VideoStream{{Index: 0}, {Index: 3}}},
		"a group with no video":              {shape("", group("IAMF Audio Element", audioRow), film, audioRow), one},
		"a programme with no video":          {shape(`{"nb_streams": 0, "streams": []}`, "", film), one},
		"a data stream beside no listing":    {shape("", "", film, `{"index": 1, "codec_type": "data"}`), one},
		"a programme's video":                {shape(program, "", film, audioRow), nil},
		"two programmes' videos":             {shape(program+", "+program, "", film, videoRow(3, 0)), nil},
		"a group of another kind":            {shape("", group("LCEVC (Split video and enhancement)", linked, tmcd), film, tmcd), nil},
		"a reference to no timecode track":   {shape("", group("Track Reference", linked, videoRow(1, 0)), film, videoRow(1, 0)), nil},
		"a second group of another kind":     {shape("", timecodeGroup+", "+group("Tile Grid", linked), film, tmcd), nil},
		"telemetry beside the timecode":      {shape("", timecodeGroup, film, tmcd, `{"index": 3, "codec_type": "data", "codec_tag_string": "gpmd"}`), nil},
		"a video without the timecode":       {shape("", timecodeGroup, videoRow(0, 0), tmcd), nil},
		"another timecode than the video's":  {shape("", timecodeGroup, film, strings.Replace(tmcd, "01:00", "02:00", 1)), nil},
		"a timecode track of half the rate":  {shape("", timecodeGroup, strings.Replace(film, "24/1", "48/1", 1), tmcd), nil},
		"a timecode track of no known rate":  {shape("", timecodeGroup, film, strings.Replace(tmcd, "16000/667", "0/0", 1)), nil},
		"a timecode track with two samples":  {shape("", timecodeGroup, film, strings.Replace(tmcd, `"1"`, `"2"`, 1)), nil},
		"a timecode track with a reel name":  {shape("", timecodeGroup, film, strings.Replace(tmcd, `"tags": {`, `"tags": {"reel_name": "A001", `, 1)), nil},
		"a cover picture ahead of the video": {shape("", timecodeGroup, videoRow(0, 1), strings.Replace(film, `"index": 0`, `"index": 4`, 1), tmcd), nil},
		"a stream named twice":               {shape("", "", film, film), nil},
		"no disposition":                     {shape("", "", linked), nil},
		"no index":                           {shape("", "", `{"codec_type": "video", "disposition": {"attached_pic": 0}}`), nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, established := parseVideoShape([]byte(tc.answer))
			if established != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("= %+v, established %v; want %+v", got, established, tc.want)
			}
		})
	}
}

// TestVideoStreams_RealListings: the same question of files the pinned ffmpeg writes.
func TestVideoStreams_RealListings(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("the pinned ffmpeg is required: %v", err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("the pinned ffprobe is required: %v", err)
	}
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.mkv")
	mk := func(name string, args ...string) string {
		t.Helper()
		f := filepath.Join(dir, name)
		args = append(append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...), "--", f)
		if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("make %s: %v\n%s", name, err, out)
		}
		return f
	}
	mk("plain.mkv", "-f", "lavfi", "-i", "testsrc2=duration=1:size=64x48:rate=24", "-f", "lavfi", "-i", "sine=duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	copied := func(name string, args ...string) string {
		return mk(name, append([]string{"-i", plain, "-map", "0", "-c", "copy"}, args...)...)
	}
	p := New(ffmpeg, ffprobe)
	for _, tc := range []struct {
		file        string
		established bool
	}{
		{plain, true},
		{copied("plain.mp4"), true},
		{copied("timecode.mp4", "-timecode", "01:00:00:00"), true},
		{copied("timecode.mov", "-timecode", "01:00:00:00"), true},
		{copied("programme.ts"), false},
		{copied("programme.m2ts", "-mpegts_m2ts_mode", "1"), false},
	} {
		got, established := p.VideoStreams(context.Background(), tc.file)
		if established != tc.established || (established && !reflect.DeepEqual(got, []VideoStream{{Index: 0}})) {
			t.Errorf("%s: %+v, established %v; want established %v", filepath.Base(tc.file), got, established, tc.established)
		}
	}
}
