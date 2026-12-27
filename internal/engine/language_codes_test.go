package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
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
