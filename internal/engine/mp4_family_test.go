package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// THE MP4 FAMILY (docs/design/encode-plan.md#sample-entry): a film written back into the .m4v,
// .mp4 or .mov it came in is one the players of those files open. An .m4v is written at all -
// the muxer ffmpeg picks for that extension takes no HEVC - with every kind of stream it had,
// and HEVC is written under `hvc1`, the one tag Apple's players take, which is true of the file:
// its parameter sets are in the sample entry and nowhere else.

// mkM4VFilm writes an .m4v carrying one stream of every kind ffmpeg's ipod muxer takes (H.264,
// AAC, ALAC, AC-3, mov_text), the E-AC-3 it does not take but a downloaded film has, two
// chapters and cover art.
func mkM4VFilm(t *testing.T, ffmpeg, ffprobe, path string) {
	t.Helper()
	side := t.TempDir()
	srt, cover := filepath.Join(side, "s.srt"), filepath.Join(side, "cover.jpg")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,200 --> 00:00:01,000\nHello\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := chapterMeta(t, filepath.Join(side, "meta.txt"), [3]string{"0", "1000", "One"}, [3]string{"1000", "2000", "Two"})
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=1:size=160x120:rate=10",
		"-frames:v", "1", "-c:v", "mjpeg", "-pix_fmt", "yuvj420p", "--", cover)
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=10", "-f", "lavfi", "-i", "sine=duration=2:sample_rate=48000",
		"-i", srt, "-i", cover, "-i", meta,
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "2:s", "-map", "3:v",
		"-map_metadata", "4", "-map_chapters", "4",
		"-c:v:0", "libx264", "-preset", "ultrafast", "-b:v:0", "8M", "-pix_fmt:v:0", "yuv420p",
		"-c:a:0", "aac", "-c:a:1", "ac3", "-c:a:2", "eac3", "-c:a:3", "alac", "-c:s", "mov_text",
		"-c:v:1", "copy", "-disposition:v:1", "attached_pic", "-f", "mp4", "--", path)
	assertVideoStreamShape(t, ffprobe, path, []bool{false, true})
}

// streamKinds are the codecs of path's streams but data, in container order, without the film's.
func streamKinds(t *testing.T, prober *probe.Prober, path string) []string {
	t.Helper()
	streams, ok := prober.Streams(context.Background(), path)
	if !ok {
		t.Fatalf("the streams of %s cannot be read", path)
	}
	var kinds []string
	for _, s := range streams {
		if s.Type != "data" && (s.Type != probe.TypeVideo || s.AttachedPicture) {
			kinds = append(kinds, s.Type+" "+s.Codec)
		}
	}
	return kinds
}

// TestMP4Family_AnM4VFilmIsReplacedWithEveryStreamItHad: an H.264 .m4v goes through a whole job,
// every gate on, and its HEVC replacement carries the audio, the subtitles, the chapters and the
// cover art it had. Under the ipod muxer ffmpeg picks for the extension every such film failed:
// "Could not find tag for codec hevc in stream #0".
func TestMP4Family_AnM4VFilmIsReplacedWithEveryStreamItHad(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d, side := t.TempDir(), t.TempDir()
	src := filepath.Join(d, "film.m4v")
	mkM4VFilm(t, ffmpeg, ffprobe, src)
	prober := probe.New(ffmpeg, ffprobe)
	kinds := streamKinds(t, prober, src)
	want := []string{"audio aac", "audio ac3", "audio eac3", "audio alac", "subtitle mov_text", "video mjpeg"}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("the fixture carries %v, want %v", kinds, want)
	}
	chapters, ok := prober.Chapters(context.Background(), src)
	if !ok || len(chapters.Chapters) != 2 {
		t.Fatalf("the fixture's chapters are %+v (%v), want two", chapters, ok)
	}
	cover := extractVideoStream(t, ffmpeg, src, 1, filepath.Join(side, "source-cover.jpg"))

	ts := run(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) {
		c.ContainerExt = "source"
		c.VmafEnable = boolPtr(true)
		c.MinVmaf, c.VmafMinPool, c.VmafMinChroma = 90, 50, 25
	})

	if row := onlyRow(t, ts); row.Status != store.Done {
		t.Fatalf("status %q, want done: %s", row.Status, row.Outcome.Reason)
	}
	requireHVC1(t, ffprobe, src)
	if got := streamKinds(t, prober, src); !reflect.DeepEqual(got, want) {
		t.Errorf("the replacement carries %v, the film carried %v", got, want)
	}
	after, _ := prober.Chapters(context.Background(), src)
	if len(after.Chapters) != 2 || after.Chapters[0].Title != "One" || after.Chapters[1].Title != "Two" {
		t.Errorf("the replacement's chapters are %+v, want the film's two", after.Chapters)
	}
	if got := extractVideoStream(t, ffmpeg, src, 1, filepath.Join(side, "output-cover.jpg")); !bytes.Equal(got, cover) {
		t.Errorf("the cover art changed: %d bytes in, %d bytes out", len(cover), len(got))
	}
}

// hevcSampleEntry is what an MP4 or MOV says and does about its film's HEVC parameter sets: the
// sample entry's four-character code, whether its hvcC declares that it holds every one of them
// (array_completeness, ISO/IEC 14496-15), and how many are in the samples all the same.
type hevcSampleEntry struct {
	Code      string
	Complete  bool
	InSamples int
}

// hevcParameterSet says whether t is a VPS, SPS or PPS NAL unit type.
func hevcParameterSet(t byte) bool { return t == 32 || t == 33 || t == 34 }

// readHEVCSampleEntry reads path's first video track, which must be HEVC: the sample entry out of
// the file's own boxes, and the samples where ffprobe says they are.
func readHEVCSampleEntry(t *testing.T, ffprobe, path string) hevcSampleEntry {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := findBox(t, b, "moov", "trak", "mdia", "minf", "stbl", "stsd")[8:] // version, flags, entry count
	got := hevcSampleEntry{Code: string(entry[4:8]), Complete: true}
	hvcC := findBox(t, entry[8+78:binary.BigEndian.Uint32(entry)], "hvcC") // past the VisualSampleEntry fields
	sets, rest := 0, hvcC[23:]
	for range hvcC[22] { // numOfArrays
		typ, units := rest[0]&0x3f, int(binary.BigEndian.Uint16(rest[1:]))
		if hevcParameterSet(typ) {
			sets += units
			got.Complete = got.Complete && rest[0]&0x80 != 0
		}
		rest = rest[3:]
		for range units {
			rest = rest[2+int(binary.BigEndian.Uint16(rest)):]
		}
	}
	if sets < 3 {
		t.Fatalf("the sample entry of %s holds %d parameter sets, want a VPS, an SPS and a PPS", path, sets)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=size,pos",
		"-of", "csv=p=0", "--", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(out)) {
		size, pos, _ := strings.Cut(strings.TrimSpace(line), ",")
		n, _ := strconv.Atoi(size)
		at, err := strconv.Atoi(pos)
		if err != nil || n == 0 {
			t.Fatalf("packet %q of %s", line, path)
		}
		for s := b[at : at+n]; len(s) > 4; s = s[4+binary.BigEndian.Uint32(s):] {
			if hevcParameterSet(s[4] >> 1 & 0x3f) {
				got.InSamples++
			}
		}
	}
	return got
}

// requireHVC1 holds an HEVC film in an MP4, M4V or MOV to what Apple's players take: the code
// hvc1, and a file it is true of.
func requireHVC1(t *testing.T, ffprobe, path string) {
	t.Helper()
	if c := codecOf(t, ffprobe, path); c != "hevc" {
		t.Fatalf("%s is %q, want hevc", filepath.Base(path), c)
	}
	if got, want := readHEVCSampleEntry(t, ffprobe, path), (hevcSampleEntry{Code: "hvc1", Complete: true}); got != want {
		t.Errorf("%s: %+v, want %+v", filepath.Base(path), got, want)
	}
}

// TestMP4Family_HEVCIsWrittenAsHVC1: an MP4 and a MOV come out of a whole job under hvc1, with
// their parameter sets in the sample entry only (the .m4v is the test above).
func TestMP4Family_HEVCIsWrittenAsHVC1(t *testing.T) {
	_, ffprobe := tools(t)
	for _, name := range []string{"film.mp4", "film.mov"} {
		t.Run(name, func(t *testing.T) {
			src, _, st, _ := gopRun(t, name, nil, nil)
			requireDone(t, src, st)
			requireHVC1(t, ffprobe, src)
		})
	}
}

// TestMP4Family_ParameterSetsAnEncoderRepeatsAreTakenOutOfTheSamples is the pinned ffmpeg's half
// of the promise hvc1 makes. An encoder may repeat its parameter sets in the stream whatever it
// is asked - libx265 does under Dolby Vision, VAAPI does at every IDR - and hvc1 says they are
// not there. The muxer takes them out under that code and leaves them in under hev1.
func TestMP4Family_ParameterSetsAnEncoderRepeatsAreTakenOutOfTheSamples(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for code, want := range map[string]hevcSampleEntry{
		"hvc1": {Code: "hvc1", Complete: true},
		"hev1": {Code: "hev1", InSamples: 6}, // a VPS, an SPS and a PPS at each of two keyframes
	} {
		t.Run(code, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.mp4")
			ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=1:size=160x120:rate=10",
				"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le",
				"-x265-params", "log-level=error:repeat-headers=1:keyint=5:min-keyint=5:scenecut=0", "-tag:v", code, "--", out)
			if got := readHEVCSampleEntry(t, ffprobe, out); got != want {
				t.Errorf("%+v, want %+v", got, want)
			}
		})
	}
}

// TestMP4Family_ARemuxKeepsTheCodeItsVideoCameUnder: a copy is not re-tagged. Its samples are the
// source's own, parameter sets included, so hvc1 on a film that came as hev1 would be a claim the
// file does not keep; and a film that came as hvc1 leaves as hvc1.
func TestMP4Family_ARemuxKeepsTheCodeItsVideoCameUnder(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for code, want := range map[string]hevcSampleEntry{
		"hvc1": {Code: "hvc1", Complete: true},
		"hev1": {Code: "hev1", InSamples: 6},
	} {
		t.Run(code, func(t *testing.T) {
			d := t.TempDir()
			src := filepath.Join(d, "film.mp4")
			ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=1:size=160x120:rate=10",
				"-f", "lavfi", "-i", "sine=duration=1", "-f", "lavfi", "-i", "sine=duration=1", "-map", "0", "-map", "1", "-map", "2",
				"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-c:a", "aac", "-b:a", "192k",
				"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fre",
				"-x265-params", "log-level=error:repeat-headers=1:keyint=5:min-keyint=5:scenecut=0", "-tag:v", code, "--", src)
			if got := readHEVCSampleEntry(t, ffprobe, src); got != want {
				t.Fatalf("the fixture is %+v, want %+v", got, want)
			}
			ts := run(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) {
				c.ContainerExt, c.RemuxOnly, c.AudioLanguages = "source", boolPtr(true), []string{"eng"}
			})
			if row := onlyRow(t, ts); row.Status != store.Done {
				t.Fatalf("status %q, want done: %s", row.Status, row.Outcome.Reason)
			}
			if got := readHEVCSampleEntry(t, ffprobe, src); got != want {
				t.Errorf("the remux wrote %+v, the film came as %+v", got, want)
			}
		})
	}
}

// TestFidelityGate_RedsWhenTheSampleEntryIsLost: an output right in every way but its sample
// entry's code, which is hev1 as ffmpeg would have written it, is refused naming it, and the
// film Apple's players could open is kept.
func TestFidelityGate_RedsWhenTheSampleEntryIsLost(t *testing.T) {
	ffmpeg, _ := tools(t)
	asHEV1 := func(t *testing.T, out string) {
		b, err := os.ReadFile(out)
		if err != nil {
			t.Error(err)
			return
		}
		if n := bytes.Count(b, []byte("hvc1")); n != 1 {
			t.Errorf("the output names hvc1 %d times, want once", n)
			return
		}
		if err := os.WriteFile(out, bytes.Replace(b, []byte("hvc1"), []byte("hev1"), 1), 0o644); err != nil {
			t.Error(err)
		}
	}
	src, before, st, events := gopRun(t, "movie.mp4", gopEncoder(ffmpeg, closedGOPParams, "mp4", asHEV1), nil)
	requireRejectedBy(t, GateFidelity, store.FailureDeterministic, src, before, st, events,
		"output fidelity:", `sample-entry: want hvc1, got "hev1"`, "The source is kept")
}

// TestSampleEntry_GoesOnEachEncodedStreamAndNoOther: the command line names the code per stream.
// A cover picture that comes ahead of the film is copied and is not told it is HEVC, which the
// muxer would refuse the whole file for; an encoder of another codec and another container leave
// the code to ffmpeg; and a node is leased the same options.
func TestSampleEntry_GoesOnEachEncodedStreamAndNoOther(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	src := filepath.Join(t.TempDir(), "clip.mkv")
	mkH264(t, ffmpeg, src, "1M")
	props := probe.New(ffmpeg, ffprobe).VideoProps(context.Background(), src)
	planOf := func(t *testing.T, out, encoder string, streams ...probe.Stream) *EncodePlan {
		t.Helper()
		cfg := baseCfg(filepath.Dir(src))
		cfg.Encoder = encoder
		prof := cfg.TopLevelProfile()
		plan, err := deriveEncodePlan(planInputs{settings: cfg.TranscodeIn(prof, src), prof: prof, source: src, output: out,
			streams: DeriveStreamPlan(streams, prof, "h264"), snapshot: func() (*probe.VideoProps, error) { return props, nil }})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	film := probe.Stream{Index: 0, Type: probe.TypeVideo, Codec: "h264"}
	cover := probe.Stream{Index: 0, Type: probe.TypeVideo, Codec: "mjpeg", AttachedPicture: true}
	second := func(s probe.Stream) probe.Stream { s.Index = 1; return s }
	for _, tc := range []struct {
		name, out, encoder string
		streams            []probe.Stream
		want               []string
	}{
		{"an mp4", "f.mp4", "cpu", []probe.Stream{film}, []string{"-tag:v:0", "hvc1"}},
		{"an m4v", "f.m4v", "cpu", []probe.Stream{film}, []string{"-tag:v:0", "hvc1"}},
		{"a mov on hardware", "f.mov", "nvenc", []probe.Stream{film}, []string{"-tag:v:0", "hvc1"}},
		{"the cover after the film", "f.mp4", "cpu", []probe.Stream{film, second(cover)}, []string{"-tag:v:0", "hvc1"}},
		{"the cover before the film", "f.mp4", "cpu", []probe.Stream{cover, second(film)}, []string{"-tag:v:1", "hvc1"}},
		{"a matroska", "f.mkv", "cpu", []probe.Stream{film}, nil},
		{"av1", "f.mp4", "svtav1", []probe.Stream{film}, nil},
		{"h264", "f.mp4", "x264", []probe.Stream{film}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := planOf(t, tc.out, tc.encoder, tc.streams...)
			_, body, err := plan.leaseArgs()
			if err != nil {
				t.Fatal(err)
			}
			var tags []string
			for i, a := range body {
				if strings.HasPrefix(a, "-tag") {
					tags = append(tags, a, body[i+1])
				}
			}
			if !slices.Equal(tags, tc.want) {
				t.Errorf("the command line tags %v, want %v: %v", tags, tc.want, body)
			}
		})
	}
	t.Run("a plan that names another is refused", func(t *testing.T) {
		plan := planOf(t, "f.mp4", "cpu", film)
		plan.Video.SampleEntry = "hev1"
		if _, _, err := plan.leaseArgs(); err == nil || !strings.Contains(err.Error(), "the sample entry") {
			t.Errorf("err = %v, want the sample entry refused", err)
		}
	})
}
