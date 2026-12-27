package engine

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/audio"
	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// THE COPIED TRACKS, ON FILES NO ENCODE IS NEEDED FOR (docs/design/swap.md#copied-tracks): each
// output is a stream copy by the arguments a job copies its tracks with, into the container a job
// names, so what the muxers do to a faithful copy is what they do to a job's. The faults through
// whole jobs are in copied_jobs_test.go.

// copiedClips makes the sources: every kind of track a library's containers carry.
type copiedClips struct {
	t           *testing.T
	ffmpeg, dir string
}

func (c copiedClips) at(name string) string { return filepath.Join(c.dir, name) }

// run runs ffmpeg with args, whose last is the file it writes.
func (c copiedClips) run(args ...string) string {
	c.t.Helper()
	out := args[len(args)-1]
	ff(c.t, c.ffmpeg, append(append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args[:len(args)-1]...), "--", out)...)
	return out
}

// source makes a file of three seconds from a video, a mono sound and a 5.1 sound, its inputs 0 to
// 2; args adds inputs, maps them and names the other codecs.
func (c copiedClips) source(name, video string, args ...string) string {
	return c.run(append(append([]string{"-f", "lavfi", "-i", "testsrc2=duration=3:size=64x48:rate=10",
		"-f", "lavfi", "-i", "aevalsrc='0.3*sin(2*PI*(300+90*t)*t)':d=3:s=48000",
		"-f", "lavfi", "-i", "aevalsrc='0.3*sin(2*PI*(500+90*t)*t)':d=3:s=48000,aformat=channel_layouts=5.1(side)"},
		args...), "-c:v", video, "-g", "10", c.at(name))...)
}

// text writes three cues with a gap before each.
func (c copiedClips) text(name string) string {
	c.t.Helper()
	if err := os.WriteFile(c.at(name), []byte("1\n00:00:00,300 --> 00:00:00,700\nOne\n\n2\n00:00:01,000 --> 00:00:01,500\nTwo\n\n"+
		"3\n00:00:02,000 --> 00:00:02,400\nThree\n\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	return c.at(name)
}

// pgs writes a PGS subtitle file of n display sets, one every half second, each of the four
// segments a transport stream carries in packets of their own (presentation, window, palette and
// end) and none of the bitmaps, which no gate looks at.
func (c copiedClips) pgs(name string, n int) string {
	c.t.Helper()
	var b []byte
	for i := range n {
		at := uint32(90000/2*i + 9000)
		for _, seg := range []struct {
			kind byte
			body []byte
		}{
			{0x16, []byte{2, 208, 2, 64, 0x10, 0, byte(i), 0x80, 0, 0, 0}},
			{0x17, []byte{1, 0, 0, 100, 1, 224, 0, 200, 0, 24}},
			{0x14, []byte{0, 0, 1, 16, 128, 128, 255, 2, byte(100 + i), 128, 128, 255}},
			{0x80, nil},
		} {
			b = append(b, 'P', 'G')
			b = binary.BigEndian.AppendUint32(b, at)
			b = append(b, 0, 0, 0, 0, seg.kind)
			b = append(binary.BigEndian.AppendUint16(b, uint16(len(seg.body))), seg.body...)
		}
	}
	if err := os.WriteFile(c.at(name), b, 0o600); err != nil {
		c.t.Fatal(err)
	}
	return c.at(name)
}

// contentLog is an ffmpeg that logs a line for each run that reads what tracks hold.
func contentLog(t *testing.T, real string) (wrapper string, runs func() int) {
	t.Helper()
	d := t.TempDir()
	wrapper, log := filepath.Join(d, "ffmpeg"), filepath.Join(d, "log")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\necho run >> '"+log+"'\nexec '"+real+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper, func() int {
		b, _ := os.ReadFile(log)
		_ = os.Remove(log)
		return strings.Count(string(b), "run")
	}
}

// copiedPlan is the plan of a job that copies the tracks of src prof keeps.
func copiedPlan(t *testing.T, eng *Engine, src, out string, prof config.Profile) *EncodePlan {
	t.Helper()
	return &EncodePlan{Source: src, Output: out, Profile: prof, Streams: planFor(t, eng, src, prof)}
}

// copied writes job's output with the arguments a job copies its tracks with.
func (c copiedClips) copied(job *EncodePlan, more ...string) string {
	c.t.Helper()
	container := outputContainers[strings.TrimPrefix(filepath.Ext(job.Output), ".")]
	args := append([]string{"-i", job.Source}, job.Streams.MapArgs()...)
	return c.run(append(append(append(args, "-c", "copy"), more...), append(container.args(), job.Output)...)...)
}

// gateCopied runs the gate over job as verifyAgainst does.
func gateCopied(t *testing.T, eng *Engine, job *EncodePlan) (store.FailureClass, error) {
	t.Helper()
	out := streamsOf(t, eng, job.Output)
	source, listing := eng.packetListings(job, out)
	return eng.copiedTracks(context.Background(), job, out, source, listing)
}

// TestCopiedTracks_AFaithfulCopyPasses copies every kind of track into every container a job
// writes it into, and the gate passes each. rewritten says the muxer writes other packets than
// the source's, so what the tracks hold is read, once from each file; nowhere else is anything
// but the two listings run.
func TestCopiedTracks_AFaithfulCopyPasses(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	wrapper, contents := contentLog(t, ffmpeg)
	eng := &Engine{Probe: probe.New(wrapper, ffprobe)}
	c := copiedClips{t: t, ffmpeg: ffmpeg, dir: t.TempDir()}
	srt := c.text("a.srt")

	film := c.source("film.mkv", "libx264", "-i", srt, "-i", srt, "-map", "0", "-map", "1", "-map", "2", "-map", "1", "-map", "3", "-map", "4",
		"-c:a:0", "aac", "-c:a:1", "ac3", "-c:a:2", "libopus", "-c:s:0", "srt", "-c:s:1", "ass", "-metadata:s:a:0", "language=eng",
		"-metadata:s:a:1", "language=eng", "-metadata:s:a:2", "language=fre", "-metadata:s:s:0", "language=eng",
		"-metadata:s:s:1", "language=fre", "-disposition:a:1", "comment")
	sound := c.source("sound.mkv", "libx264", "-map", "0", "-map", "1", "-map", "2", "-map", "2", "-c:a:0", "aac", "-c:a:1", "ac3", "-c:a:2", "eac3")
	timed := c.source("film.mp4", "libx264", "-i", srt, "-i", srt, "-map", "0", "-map", "1", "-map", "3", "-map", "4", "-c:a", "aac", "-c:s", "mov_text")
	pcm := c.source("pcm.mov", "libx264", "-map", "0", "-map", "1", "-map", "2", "-c:a:0", "pcm_s24le", "-c:a:1", "pcm_s16be")
	mpeg := c.source("film.mpg", "mpeg2video", "-map", "0", "-map", "2", "-map", "1", "-c:a:0", "ac3", "-c:a:1", "mp2")
	avi := c.source("film.avi", "mpeg4", "-map", "0", "-map", "1", "-map", "1", "-c:a:0", "mp3", "-q:a:0", "2", "-c:a:1", "adpcm_ms")
	asf := c.source("film.wmv", "wmv2", "-map", "0", "-map", "1", "-c:a", "wmav2")
	web := c.source("film.webm", "libvpx", "-map", "0", "-map", "1", "-map", "1", "-c:a:0", "libopus", "-c:a:1", "libvorbis")
	flv := c.source("film.flv", "libx264", "-map", "0", "-map", "1", "-c:a", "aac")
	// A recording: AAC with an ADTS header on every packet, and AC-3 that begins inside a frame.
	raw, err := os.ReadFile(c.run("-i", sound, "-map", "0:a:1", "-c", "copy", c.at("whole.ac3")))
	if err != nil || len(raw) < 137 {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.at("cut.ac3"), raw[137:], 0o600); err != nil {
		t.Fatal(err)
	}
	air := c.run("-i", sound, "-f", "ac3", "-i", c.at("cut.ac3"), "-map", "0:v", "-map", "0:a:0", "-map", "1", "-c", "copy", c.at("air.ts"))
	disc := c.run("-i", sound, "-i", c.pgs("a.sup", 6), "-map", "0:v", "-map", "0:a:1", "-map", "1", "-c", "copy", c.at("disc.m2ts"))
	late := c.run("-i", film, "-itsoffset", "0.7", "-i", film, "-map", "0:v", "-map", "1:a", "-map", "1:s", "-c", "copy", c.at("late.mkv"))
	early := c.run("-i", film, "-itsoffset", "0.7", "-i", film, "-map", "1:v", "-map", "0:a", "-map", "0:s", "-c", "copy", c.at("early.mkv"))
	cut := c.run("-ss", "1.25", "-i", timed, "-map", "0", "-c", "copy", c.at("cut.mp4"))

	selected := config.Profile{AudioLanguages: []string{"fre"}, SubtitleLanguages: []string{"fre"}}
	dropped := false
	for _, tc := range []struct {
		src, ext  string
		prof      config.Profile
		pairs     int
		rewritten bool
	}{
		{src: film, ext: "mkv", pairs: 5},
		{src: film, ext: "mkv", prof: selected, pairs: 2},
		{src: film, ext: "mkv", prof: config.Profile{KeepCommentary: &dropped}, pairs: 4},
		{src: late, ext: "mkv", pairs: 5},
		{src: early, ext: "mkv", pairs: 5},
		{src: sound, ext: "mp4", pairs: 3},
		{src: sound, ext: "mov", pairs: 3},
		{src: sound, ext: "ts", pairs: 3, rewritten: true},
		{src: sound, ext: "m2ts", pairs: 3, rewritten: true},
		{src: timed, ext: "mp4", pairs: 3},
		{src: timed, ext: "mov", pairs: 3},
		{src: timed, ext: "m4v", pairs: 3},
		{src: cut, ext: "mp4", pairs: 3},
		{src: pcm, ext: "mov", pairs: 2},
		{src: pcm, ext: "mkv", pairs: 2},
		{src: mpeg, ext: "mpg", pairs: 2},
		{src: mpeg, ext: "vob", pairs: 2},
		{src: avi, ext: "avi", pairs: 2},
		{src: avi, ext: "mkv", pairs: 2},
		{src: asf, ext: "wmv", pairs: 1},
		{src: asf, ext: "mkv", pairs: 1},
		{src: web, ext: "webm", pairs: 2},
		{src: web, ext: "mkv", pairs: 2},
		{src: flv, ext: "flv", pairs: 1},
		{src: flv, ext: "mp4", pairs: 1},
		{src: air, ext: "ts", pairs: 2},
		{src: air, ext: "mkv", pairs: 2, rewritten: true},
		{src: air, ext: "mp4", pairs: 2, rewritten: true},
		{src: disc, ext: "m2ts", pairs: 2},
		{src: disc, ext: "mkv", pairs: 2, rewritten: true},
	} {
		name := filepath.Base(tc.src) + " to " + tc.ext
		if tc.pairs < 5 && tc.src == film {
			name += " selected"
		}
		t.Run(name, func(t *testing.T) {
			job := copiedPlan(t, eng, tc.src, filepath.Join(t.TempDir(), "out."+tc.ext), tc.prof)
			copiedClips{t: t, ffmpeg: ffmpeg, dir: c.dir}.copied(job)
			if pairs, err := job.copiedPairs(streamsOf(t, eng, job.Output)); err != nil || len(pairs) != tc.pairs {
				t.Fatalf("%d tracks compared (%v), want %d", len(pairs), err, tc.pairs)
			}
			_ = contents()
			if class, err := gateCopied(t, eng, job); err != nil {
				t.Errorf("a faithful copy was refused (%s): %v", class, err)
			}
			want := 0
			if tc.rewritten {
				want = 2
			}
			if n := contents(); n != want {
				t.Errorf("%d ffmpeg runs read what the tracks hold, want %d", n, want)
			}
		})
	}
}

// TestCopiedTracks_RefusesACopyThatIsNotTheSources: the pairs a plain packet comparison cannot
// settle, where what the tracks hold has to be told apart, and the pairs no comparison is made
// of. The refusal names the track by its place in the SOURCE.
func TestCopiedTracks_RefusesACopyThatIsNotTheSources(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	eng := &Engine{Probe: probe.New(ffmpeg, ffprobe)}
	c := copiedClips{t: t, ffmpeg: ffmpeg, dir: t.TempDir()}
	sound := c.source("sound.mkv", "libx264", "-map", "0", "-map", "1", "-map", "2", "-map", "1", "-c:a:0", "aac", "-c:a:1", "ac3", "-c:a:2", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fre", "-metadata:s:a:2", "language=fre", "-metadata:s:a:2", "title=Studio")
	air := c.run("-i", sound, "-map", "0", "-c", "copy", c.at("air.ts"))
	disc := c.run("-i", sound, "-i", c.pgs("a.sup", 6), "-map", "0:v", "-map", "0:a:1", "-map", "1", "-c", "copy", c.at("disc.m2ts"))
	asf := c.source("film.wmv", "wmv2", "-map", "0", "-map", "1", "-c:a", "wmav2")
	drop := func(stream, when string) []string {
		return []string{"-bsf:" + stream, "noise=amount=0:drop='" + when + "'"}
	}
	fre := config.Profile{AudioLanguages: []string{"fre"}}
	for _, tc := range []struct {
		name, src, ext string
		prof           config.Profile
		args           []string
		want           string
	}{
		{"AAC that stops half way, in another container", air, "mkv", config.Profile{}, drop("a:0", `gte(n\,70)`),
			"audio track 1 (eng, mono): the source has 142 packets"},
		{"AAC without one packet, in another container", air, "mp4", config.Profile{}, drop("a:2", `eq(n\,70)`), "audio track 3 (fre, mono): the source has "},
		{"AC-3 without one packet, in another container", air, "mp4", config.Profile{}, drop("a:1", `eq(n\,40)`), "audio track 2 (fre, 5.1): the source has "},
		{"a selection's second track", sound, "mkv", fre, drop("a:1", `eq(n\,70)`), `audio track 3 (fre, mono, "Studio"): the source has `},
		{"PGS without its last picture", disc, "mkv", config.Profile{}, drop("s:0", `gte(n\,20)`), "subtitle track 1: the source has 24 packets"},
		{"PGS of the same length and other bytes", disc, "mkv", config.Profile{}, []string{"-bsf:s:0", "noise=amount=9"}, "what they hold is not the same either"},
		{"a codec the container has no name for", asf, "mov", config.Profile{}, nil,
			"audio track 1 (mono): its codec is wmav2, and in the replacement it reads back as one ffprobe has no name for"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := copiedPlan(t, eng, tc.src, filepath.Join(t.TempDir(), "out."+tc.ext), tc.prof)
			copiedClips{t: t, ffmpeg: ffmpeg, dir: c.dir}.copied(job, tc.args...)
			class, err := gateCopied(t, eng, job)
			if err == nil || class != store.FailureDeterministic || !strings.Contains(err.Error(), "a copied track is not the source's: ") ||
				!strings.Contains(err.Error(), tc.want) || !strings.HasSuffix(err.Error(), ". The source is kept") {
				t.Errorf("class %q, err %v; want a deterministic refusal with %q", class, err, tc.want)
			}
		})
	}
}

// TestCopiedPairs: a track the plan re-encodes keeps its place and is no pair, a track the plan
// adds comes after the copies, a cover picture and a font are no tracks, and an output one track
// short pairs nothing.
func TestCopiedPairs(t *testing.T) {
	stream := func(i int, typ string) probe.Stream { return probe.Stream{Index: i, Type: typ} }
	src := []probe.Stream{stream(0, probe.TypeVideo), stream(1, probe.TypeAudio), stream(2, probe.TypeSubtitle), stream(3, probe.TypeAudio),
		stream(4, probe.TypeAudio), stream(5, probe.TypeSubtitle), stream(6, probe.TypeAttachment)}
	src[1].Commentary = true
	out := []probe.Stream{stream(0, probe.TypeVideo), stream(1, probe.TypeAudio), stream(2, probe.TypeAudio), stream(3, probe.TypeAudio),
		stream(4, probe.TypeSubtitle), stream(5, probe.TypeSubtitle), stream(6, probe.TypeAttachment)}
	drop := false
	job := &EncodePlan{Streams: DeriveStreamPlan(src, config.Profile{KeepCommentary: &drop}, "h264"), AudioTracks: audio.Plan{Ops: []audio.Op{
		{Source: audio.Source{Index: 3}, Action: audio.ActionReencoded, Output: 0},
		{Source: audio.Source{Index: 4}, Action: audio.ActionKept, Output: 1},
		{Source: audio.Source{Index: 4}, Action: audio.ActionAdded, Output: 2},
	}}}
	type pair struct{ at, from, to int }
	pairs, err := job.copiedPairs(out)
	var got []pair
	for _, p := range pairs {
		got = append(got, pair{p.Position, p.Source.Stream.Index, p.Output.Stream.Index})
	}
	// The source's third audio track is the output's second; the commentary was its first.
	if want := []pair{{1, 2, 4}, {3, 4, 2}, {2, 5, 5}}; err != nil || len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("pairs = %+v, %v; want %+v", got, err, want)
	}
	if pairs, err := job.copiedPairs(out[:5]); err == nil || pairs != nil || !strings.Contains(err.Error(), "a copied track is missing: "+
		"the output has 1 subtitle streams, and the source's stream 5 has to be one more") {
		t.Errorf("an output one subtitle track short: %+v, %v", pairs, err)
	}
	if class, err := (&Engine{}).copiedTracks(context.Background(), job, out[:5], nil, nil); err == nil || class != store.FailureDeterministic {
		t.Errorf("an output one subtitle track short: %q, %v; want a deterministic refusal", class, err)
	}
	if pairs, err := (&EncodePlan{Streams: DeriveStreamPlan(src[:1], config.Profile{}, "h264")}).copiedPairs(out); err != nil || pairs != nil {
		t.Errorf("a source of one video stream: %+v, %v; want no pair", pairs, err)
	}
}

// TestCopiedTracks_AReadThatDidNotRunIsTransient: a listing ffprobe did not produce, or a file
// ffmpeg did not read whole, keeps the source and says nothing about the output; a listing
// ffprobe printed and no reader can read is its answer.
func TestCopiedTracks_AReadThatDidNotRunIsTransient(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	c := copiedClips{t: t, ffmpeg: ffmpeg, dir: t.TempDir()}
	src := c.source("air.ts", "libx264", "-map", "0", "-map", "1", "-c:a", "aac")
	real := &Engine{Probe: probe.New(ffmpeg, ffprobe)}
	job := copiedPlan(t, real, src, c.at("out.mkv"), config.Profile{})
	c.copied(job)
	if class, err := gateCopied(t, real, job); err != nil {
		t.Fatalf("the copy itself is refused (%s): %v", class, err)
	}
	// fake is the real binary but for a run one of whose arguments is like pattern.
	fake := func(name, binary, pattern, then string) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\ncase \"$*\" in "+pattern+") "+then+" ;; esac\nexec '"+binary+"' \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	fail := "echo broken >&2; exit 1"
	for _, tc := range []struct {
		name            string
		ffmpeg, ffprobe string
		class           store.FailureClass
		want            string
	}{
		{"the source's listing", ffmpeg, fake("ffprobe", ffprobe, "*packet=*' "+src+"'", fail), store.FailureTransient, "the source's packets could not be listed"},
		{"the output's listing", ffmpeg, fake("ffprobe", ffprobe, "*packet=*'file:"+job.Output+"'", fail), store.FailureTransient, "the output's packets could not be listed"},
		{"a listing nobody can read", ffmpeg, fake("ffprobe", ffprobe, "*packet=*'file:"+job.Output+"'", "echo 'frame|pts=0'; exit 0"),
			store.FailureDeterministic, "the output's packets could not be listed"},
		{"what the source's hold", fake("ffmpeg", ffmpeg, "*' "+src+" '*streamhash*", fail), ffprobe, store.FailureTransient, "what the source's hold could not be read"},
		{"what the output's hold", fake("ffmpeg", ffmpeg, "*' "+job.Output+" '*streamhash*", fail), ffprobe, store.FailureTransient, "what the output's hold could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class, err := gateCopied(t, &Engine{Probe: probe.New(tc.ffmpeg, tc.ffprobe)}, job)
			if err == nil || class != tc.class || !strings.Contains(err.Error(), tc.want) || !strings.HasSuffix(err.Error(), "The source is kept") {
				t.Errorf("class %q, err %v; want %s with %q", class, err, tc.class, tc.want)
			}
		})
	}
}

// TestPacketListings_OnlyAJobThatCopiedATrackListsEveryStream: a job with no copied track runs
// the listing of the video alone, which hashes nothing.
func TestPacketListings_OnlyAJobThatCopiedATrackListsEveryStream(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	c := copiedClips{t: t, ffmpeg: ffmpeg, dir: t.TempDir()}
	eng := &Engine{Probe: probe.New(ffmpeg, ffprobe)}
	for _, tc := range []struct {
		file   string
		tracks int
	}{{c.source("silent.mkv", "libx264", "-map", "0"), 0}, {c.source("sound.mkv", "libx264", "-map", "0", "-map", "1", "-c:a", "aac"), 1}} {
		job := copiedPlan(t, eng, tc.file, tc.file, config.Profile{})
		source, out := eng.packetListings(job, streamsOf(t, eng, tc.file))
		for name, l := range map[string]*packetListing{"source": source, "output": out} {
			if (l.streams != nil) != (tc.tracks > 0) {
				t.Errorf("%s of %s: every stream listed is %v", name, filepath.Base(tc.file), l.streams != nil)
			}
			video, err := l.timestamps(context.Background())
			tracks, tracksErr := l.tracks(context.Background())
			if err != nil || tracksErr != nil || len(video.Packets) != 30 || len(tracks) != tc.tracks {
				t.Errorf("%s of %s: %d video packets (%v) and %d tracks (%v), want 30 and %d", name, filepath.Base(tc.file),
					len(video.Packets), err, len(tracks), tracksErr, tc.tracks)
			}
		}
		if class, err := eng.copiedTracks(context.Background(), job, streamsOf(t, eng, tc.file), source, out); err != nil {
			t.Errorf("%s against itself: %s, %v", filepath.Base(tc.file), class, err)
		}
	}
}
