package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
	"github.com/NSchatz/holdfast/internal/vmaf"
)

// One language goes by more than one code. A Matroska file carries `ger` where an MP4 file
// carries `deu`, and a file muxed from a web stream can carry `de` or `pt-BR`. A list names a
// LANGUAGE, so it keeps a track whichever of them the file wrote. What does not change is the
// output: its tag still has to be the source's own, letter for letter.

// TestStreamSelection_KeepsALanguageUnderAnyOfItsCodes is a whole run over a real file. Every
// language but Japanese is listed, none of them the way the file spells it, so a build that
// compares the text drops the lot and the original goes with them.
func TestStreamSelection_KeepsALanguageUnderAnyOfItsCodes(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv")
	src := filepath.Join(roots[0], "ep.mkv")
	mkSourceWithStreams(t, ffmpeg, src,
		audioStream("eng"), audioStream("ger"), audioStream("fra"), audioStream("pt-BR"), audioStream("jpn"),
		subtitleStream("ger"), subtitleStream("ces"), subtitleStream("jpn"))

	run := runSelection(t, ffmpeg, ffprobe, selectionCfg(t, roots[0],
		"    audio_languages: [eng, deu, fre, por]\n    subtitle_languages: [deu, cze]\n"), nil)

	row := run.doneRow(t, src)
	out := streamsOf(t, run.eng, src)
	for typ, want := range map[string]string{
		probe.TypeAudio:    "eng ger fra pt-BR",
		probe.TypeSubtitle: "ger ces",
	} {
		if got := strings.Join(sourceTagsOfType(out, typ), " "); got != want {
			t.Errorf("the replacement carries %s [%s], want [%s]: every language but Japanese is listed, "+
				"and each keeps the tag the source wrote", typ, got, want)
		}
	}
	if row.SelectionNotApplied != "" {
		t.Errorf("the selection was not applied (%q), so this case proves nothing about what it keeps",
			row.SelectionNotApplied)
	}
	if d := row.DroppedStreams.Streams(); len(d) != 2 || d[0].Language != "jpn" || d[1].Language != "jpn" {
		t.Errorf("the row records %+v as dropped, want the two Japanese tracks", d)
	}
}

// TestStreamPlan_AListNamesALanguage holds the derivation to it for both list keys: any code of
// a listed language is found, whatever a list does not name is dropped as before, and what says
// nothing about its language is kept as before.
func TestStreamPlan_AListNamesALanguage(t *testing.T) {
	for _, c := range []struct {
		list, tag string
		kept      bool
	}{
		{"deu", "ger", true}, {"ger", "deu", true}, {"GER", "deu", true}, {"fre", "fra", true}, {"zho", "chi", true},
		{"deu", "de", true}, {"ger", "de-at", true}, {"por", "pt-br", true},
		{"ger", "ger", true}, {"xyz", "xyz", true}, {"deu", "", true}, {"deu", "und", true},
		{"deu", "dut", false}, {"slv", "slo", false}, {"nor", "nob", false}, {"eng", "xyz", false},
		{"deu", "german", false}, {"eng", "mul", false},
	} {
		for key, typ := range map[string]string{"audio_languages": probe.TypeAudio, "subtitle_languages": probe.TypeSubtitle} {
			// The untagged track is always kept, so the never-a-silent-file fallback cannot be
			// what keeps the other.
			plan := DeriveStreamPlan([]probe.Stream{{Index: 0, Type: probe.TypeVideo}, {Index: 1, Type: typ},
				{Index: 2, Type: typ, Language: c.tag}}, selectionProfile(t, "    "+key+": ["+c.list+"]\n"), "h264")
			if kept := len(plan.Dropped()) == 0; kept != c.kept {
				t.Errorf("%s: [%s] keeps a track tagged %q: %v, want %v", key, c.list, c.tag, kept, c.kept)
			}
		}
	}
}

// TestIntendedMap_AnotherCodeIsNotTheSourcesTag keeps the output's gate on the text: `deu` where
// the source said `ger` is a tag somebody changed, though a list reads the two as one.
func TestIntendedMap_AnotherCodeIsNotTheSourcesTag(t *testing.T) {
	stream := func(lang string) []probe.Stream {
		return []probe.Stream{{Index: 0, Type: probe.TypeVideo}, {Index: 1, Type: probe.TypeAudio, Language: lang}}
	}
	plan := DeriveStreamPlan(stream("ger"), selectionProfile(t, "    audio_languages: [deu]\n"), "h264")
	if err := plan.CheckOutput(stream("ger")); err != nil {
		t.Errorf("the source's own tag is refused: %v", err)
	}
	for _, other := range []string{"deu", "de", "ger-at", ""} {
		if err := plan.CheckOutput(stream(other)); err == nil || !strings.Contains(err.Error(), "is missing audio (ger)") {
			t.Errorf("an output tagged %q where the source has `ger`: %v, want it refused as missing audio (ger)", other, err)
		}
	}
}

// TestStreamSelection_SaysOnceWhichTracksAJobLeavesOut: the original goes with the swap, so the
// log names every track that goes with it, in one line for the job and none where all are kept.
func TestStreamSelection_SaysOnceWhichTracksAJobLeavesOut(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv", "movies")
	src, whole := filepath.Join(roots[0], "ep.mkv"), filepath.Join(roots[1], "film.mkv")
	mkSourceWithStreams(t, ffmpeg, src, audioStream("eng"), audioStream("GER"), commentaryAudio("eng"), subtitleStream("fre"))
	mkSourceWithStreams(t, ffmpeg, whole, audioStream("eng"), subtitleStream("fre"))
	cfg := selectionCfg(t, roots[0], "    audio_languages: [eng]\n    subtitle_languages: [eng]\n    keep_commentary: false\n"+
		"  - path: "+roots[1]+"\n")
	var logs safeLog
	prober := probe.New(ffmpeg, ffprobe)
	ts := newTestStore(t, filepath.Dir(roots[0]))
	eng := New(cfg, prober, FFmpegEncoder{FFmpeg: ffmpeg, Cfg: cfg, Probe: prober}, ts, logs.logger())
	eng.vmafScore = func(context.Context, vmaf.Request) (vmaf.Result, error) { return passing(), nil }
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
	for _, f := range []string{src, whole} {
		if j := (selectionRun{store: ts}).rowFor(t, f); j.Status != store.Done {
			t.Fatalf("status = %q for %s: %s", j.Status, f, j.Outcome.Reason)
		}
	}
	const want = `dropped="audio GER (stream 2), audio eng commentary (stream 3), subtitle fre (stream 4)"`
	if got := logs.String(); strings.Count(got, want) != 1 || strings.Count(got, "dropped=") != 1 {
		t.Errorf("want one line in the log with %s and no other naming a dropped track:\n%s", want, got)
	}
}

// TestPlan_ReadsTheStreamListOnlyWhereATrackCanBeDropped: a plan names the tracks a run would
// drop, and pays the extra ffprobe only under a root whose settings can drop one. Where that
// probe has no answer a run skips the file, so the plan does not call it eligible either.
func TestPlan_ReadsTheStreamListOnlyWhereATrackCanBeDropped(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	_, roots := twoRoots(t, "tv", "movies")
	src, other := filepath.Join(roots[0], "ep.mkv"), filepath.Join(roots[1], "film.mkv")
	for _, f := range []string{src, other} {
		mkSourceWithStreams(t, ffmpeg, f, audioStream("eng"), audioStream("ger"), audioStream("jpn"), subtitleStream("jpn"))
	}
	cfg := selectionCfg(t, roots[0], "    audio_languages: [eng, deu]\n  - path: "+roots[1]+"\n")
	pass := func(ffprobe string) map[string]PlanFile {
		eng := New(cfg, probe.New(ffmpeg, ffprobe), nil, newTestStore(t, t.TempDir()), discardLogger())
		files := map[string]PlanFile{}
		for _, f := range eng.Plan(context.Background(), PlanOptions{}).Files {
			files[f.Path] = f
		}
		return files
	}

	files := pass(ffprobe)
	if d := files[src].Dropped; len(d) != 1 || d[0].Language != "jpn" || d[0].Type != probe.TypeAudio {
		t.Errorf("under audio_languages: [eng, deu] the plan drops %+v, want the Japanese audio track alone", d)
	}
	if d := files[other].Dropped; len(d) != 0 || !files[other].Eligible() {
		t.Errorf("under a root that selects nothing: %+v, want an eligible file that loses no track", files[other])
	}

	blind := pass(blindToStreamList(t, t.TempDir(), ffprobe, ""))
	if g := blind[src].Guard; g != SkipUnreadableStreamList {
		t.Errorf("a file whose streams could not be listed has guard %q, want %q as a run gives it", g, SkipUnreadableStreamList)
	}
	if !blind[other].Eligible() {
		t.Errorf("the stream list was read under a root that selects nothing: guard %q", blind[other].Guard)
	}
}

// sourceTagsOfType lists one type's language tags as the file spells them, in container order.
func sourceTagsOfType(streams []probe.Stream, typ string) []string {
	var out []string
	for _, s := range streams {
		if s.Type == typ {
			out = append(out, s.SourceLanguageTag)
		}
	}
	return out
}
