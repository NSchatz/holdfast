package engine

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
)

// The default track. A selection that drops the stream carrying the `default` disposition
// hands the flag on to the first kept stream of that type that is not commentary, preferring
// one the encode copies; a selection that keeps the source's default changes no disposition;
// an added track (a downmix, a kept original's re-encode) is never the default one; and a
// source with no default track of a type gains none, whatever ffmpeg would infer
// (docs/profiles.md#stream-selection).
//
// Each case runs a real source with real dispositions through the production encoder and
// reads the replacement's dispositions back with ffprobe, because what decides the outcome
// is the pinned ffmpeg's own disposition handling: it infers a default only where a type has
// two or more output streams, none default, and the command line sets no disposition, and its
// Matroska muxer writes the flag through as it is.

// defaultsOf is the `default` disposition of each stream of path that sel selects ("a", "s").
func defaultsOf(t *testing.T, ffprobe, path, sel string) []bool {
	t.Helper()
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", sel, "-show_entries",
		"stream_disposition=default", "-of", "json", "--", path).Output()
	if err != nil {
		t.Fatalf("ffprobe the dispositions of %s: %v", path, err)
	}
	var parsed struct {
		Streams []struct {
			Disposition map[string]int `json:"disposition"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("parse the dispositions of %s: %v", path, err)
	}
	d := []bool{}
	for _, s := range parsed.Streams {
		d = append(d, s.Disposition["default"] == 1)
	}
	return d
}

func TestStreamSelection_HandsOnADroppedDefaultTrack(t *testing.T) {
	cases := []struct {
		name  string
		specs []streamSpec
		root  string
		// wantAudio and wantSubs are the replacement's default dispositions, per stream of
		// the type in output order.
		wantAudio, wantSubs []bool
		// noDisposition says the encode's command line sets no disposition of the type.
		noDisposition []string
	}{
		{
			// The one kept track of each type had no default flag, and nothing infers one
			// for a single stream.
			name:      "dropped/one-kept",
			specs:     []streamSpec{asDefault(audioStream("jpn")), audioStream("eng"), asDefault(subtitleStream("jpn")), subtitleStream("eng")},
			root:      "    audio_languages: [eng]\n    subtitle_languages: [eng]\n",
			wantAudio: []bool{true},
			wantSubs:  []bool{true},
		},
		{
			// Left to ffmpeg, its inference marks the FIRST kept track - here a commentary.
			name: "dropped/commentary-first",
			specs: []streamSpec{asDefault(audioStream("jpn")), commentaryAudio("eng"), audioStream("eng"),
				audioStream("fre")},
			root:      "    audio_languages: [eng, fre]\n",
			wantAudio: []bool{false, true, false},
			wantSubs:  []bool{},
		},
		{
			// The source's default survives: no disposition is written, and every stream keeps
			// what the source gave it.
			name:          "kept/unchanged",
			specs:         []streamSpec{asDefault(audioStream("eng")), audioStream("jpn"), asDefault(subtitleStream("eng")), subtitleStream("jpn")},
			root:          "    audio_languages: [eng]\n",
			wantAudio:     []bool{true},
			wantSubs:      []bool{true, false},
			noDisposition: []string{"a", "s"},
		},
		{
			// Only a commentary track is kept: it is never made the default one.
			name:          "dropped/only-commentary-kept",
			specs:         []streamSpec{asDefault(audioStream("jpn")), commentaryAudio("eng")},
			root:          "    audio_languages: [eng]\n",
			wantAudio:     []bool{false},
			wantSubs:      []bool{},
			noDisposition: []string{"a"},
		},
		{
			// The downmix's own `-disposition:a:1 0` turns ffmpeg's inference off for the whole
			// command line, so left to ffmpeg this output has no default audio at all. The
			// kept track takes it; the added downmix never does.
			name:      "dropped/downmix-added",
			specs:     []streamSpec{asDefault(surroundAudio("jpn")), surroundAudio("eng")},
			root:      "    audio_languages: [eng]\n    audio_downmix: stereo\n    audio_codec: aac\n",
			wantAudio: []bool{true, false},
			wantSubs:  []bool{},
		},
		{
			// A track the encode copies is preferred over one re-encoded in its own place.
			name:      "dropped/reencoded-in-place",
			specs:     []streamSpec{asDefault(surroundAudio("jpn")), surroundAudio("eng"), audioStream("eng")},
			root:      "    audio_languages: [eng]\n    audio_reencode: on\n    audio_codec: ac3\n",
			wantAudio: []bool{false, true},
			wantSubs:  []bool{},
		},
		{
			// No default in the source and nothing dropped: left to ffmpeg, two tracks of a type
			// with none default get the first one marked. The replacement carries what the
			// source did, no default of either type.
			name: "none/nothing-dropped",
			specs: []streamSpec{asNotDefault(audioStream("eng")), asNotDefault(audioStream("jpn")),
				asNotDefault(subtitleStream("eng")), asNotDefault(subtitleStream("jpn"))},
			root:      "",
			wantAudio: []bool{false, false},
			wantSubs:  []bool{false, false},
		},
		{
			// No default in the source and a selection that keeps two of three tracks of each
			// type: still none.
			name: "none/two-kept",
			specs: []streamSpec{asNotDefault(audioStream("eng")), asNotDefault(audioStream("jpn")),
				asNotDefault(audioStream("fre")), asNotDefault(subtitleStream("eng")),
				asNotDefault(subtitleStream("jpn")), asNotDefault(subtitleStream("fre"))},
			root:      "    audio_languages: [eng, fre]\n    subtitle_languages: [eng, fre]\n",
			wantAudio: []bool{false, false},
			wantSubs:  []bool{false, false},
		},
		{
			// The default dropped and only commentary kept, two of it: nothing may take the
			// default, and left to ffmpeg the first commentary track would.
			name: "dropped/two-commentary-kept",
			specs: []streamSpec{asDefault(audioStream("jpn")), commentaryAudio("eng"),
				commentaryAudio("fre")},
			root:      "    audio_languages: [eng, fre]\n",
			wantAudio: []bool{false, false},
			wantSubs:  []bool{},
		},
		{
			// default_audio_language moves the default from the source's track to the first
			// kept track in that language that is not commentary; subtitles are untouched.
			name: "language/moves-the-default",
			specs: []streamSpec{asDefault(audioStream("jpn")), commentaryAudio("eng"), audioStream("eng"),
				audioStream("eng"), asDefault(subtitleStream("jpn")), subtitleStream("eng")},
			root:      "    default_audio_language: eng\n",
			wantAudio: []bool{false, false, true, false},
			wantSubs:  []bool{true, false},
		},
		{
			// A source with no default audio track gains the one the key names.
			name:      "language/no-default-in-the-source",
			specs:     []streamSpec{asNotDefault(audioStream("jpn")), asNotDefault(audioStream("eng"))},
			root:      "    default_audio_language: eng\n",
			wantAudio: []bool{false, true},
			wantSubs:  []bool{},
		},
		{
			// A track re-encoded in its own place is passed over for the copied one; the added
			// downmix is never the default.
			name:      "language/copied-over-re-encoded",
			specs:     []streamSpec{asDefault(surroundAudio("jpn")), surroundAudio("eng"), audioStream("eng")},
			root:      "    default_audio_language: eng\n    audio_reencode: on\n    audio_codec: ac3\n",
			wantAudio: []bool{false, false, true},
			wantSubs:  []bool{},
		},
		{
			// No kept track in the language: exactly what the unset key does, here the
			// hand-on to the first kept track once the selection dropped the default.
			name:      "language/none-kept-hand-on",
			specs:     []streamSpec{asDefault(audioStream("jpn")), audioStream("eng"), audioStream("fre")},
			root:      "    audio_languages: [eng, fre]\n    default_audio_language: ger\n",
			wantAudio: []bool{true, false},
			wantSubs:  []bool{},
		},
		{
			// No kept track in the language and nothing dropped: the source's flags, unchanged.
			name:          "language/none-kept-unchanged",
			specs:         []streamSpec{asDefault(audioStream("jpn")), audioStream("eng")},
			root:          "    default_audio_language: ger\n",
			wantAudio:     []bool{true, false},
			wantSubs:      []bool{},
			noDisposition: []string{"a"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ffmpeg, ffprobe := tools(t)
			_, roots := twoRoots(t, "films")
			src := filepath.Join(roots[0], "film.mkv")
			mkSourceWithStreams(t, ffmpeg, src, c.specs...)

			run := runSelection(t, ffmpeg, ffprobe, selectionCfg(t, roots[0], c.root), nil)
			args := run.argv.forSource(t, src)
			run.doneRow(t, src)

			if got := defaultsOf(t, ffprobe, src, "a"); !reflect.DeepEqual(got, c.wantAudio) {
				t.Errorf("the replacement's audio default dispositions are %v, want %v (argv %v)",
					got, c.wantAudio, args)
			}
			if got := defaultsOf(t, ffprobe, src, "s"); !reflect.DeepEqual(got, c.wantSubs) {
				t.Errorf("the replacement's subtitle default dispositions are %v, want %v (argv %v)",
					got, c.wantSubs, args)
			}
			for _, spec := range c.noDisposition {
				for _, a := range args {
					if strings.HasPrefix(a, "-disposition:"+spec+":") {
						t.Errorf("the encode set %s although the source's default survived or nothing "+
							"may take it: %v", a, args)
					}
				}
			}
		})
	}
}

// TestStreamPlan_DefaultDispositionArgs pins the rule at the derivation, for the shapes a
// container cannot be made to produce on demand.
func TestStreamPlan_DefaultDispositionArgs(t *testing.T) {
	v := probe.Stream{Index: 0, Type: probe.TypeVideo, Default: true}
	a := func(i int, lang string, dflt, comment bool) probe.Stream {
		return probe.Stream{Index: i, Type: probe.TypeAudio, Language: lang, Default: dflt, Commentary: comment}
	}
	s := func(i int, lang string, dflt bool) probe.Stream {
		return probe.Stream{Index: i, Type: probe.TypeSubtitle, Language: lang, Default: dflt}
	}
	cases := []struct {
		name    string
		streams []probe.Stream
		root    string
		inPlace map[int]bool
		want    []string
	}{
		{"nothing dropped", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false)}, "", nil, nil},
		{"default kept", []probe.Stream{v, a(1, "eng", true, false), a(2, "jpn", false, false)},
			"    audio_languages: [eng]\n", nil, nil},
		{"no default in the source", []probe.Stream{v, a(1, "jpn", false, false), a(2, "eng", false, false)},
			"    audio_languages: [eng]\n", nil, nil},
		{"audio default dropped", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false)},
			"    audio_languages: [eng]\n", nil, []string{"-disposition:a:0", "+default"}},
		{"commentary skipped", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, true), a(3, "eng", false, false)},
			"    audio_languages: [eng]\n", nil, []string{"-disposition:a:1", "+default"}},
		{"only commentary kept", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, true)},
			"    audio_languages: [eng]\n", nil, nil},
		{"copied preferred over re-encoded", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false), a(3, "eng", false, false)},
			"    audio_languages: [eng]\n", map[int]bool{2: true}, []string{"-disposition:a:1", "+default"}},
		{"re-encoded when nothing is copied", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false)},
			"    audio_languages: [eng]\n", map[int]bool{2: true}, []string{"-disposition:a:0", "+default"}},
		{"subtitle default dropped", []probe.Stream{v, a(1, "eng", true, false), s(2, "jpn", true), s(3, "fre", false), s(4, "eng", false)},
			"    subtitle_languages: [fre, eng]\n", nil, []string{"-disposition:s:0", "+default"}},
		{"both dropped", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false), s(3, "jpn", true), s(4, "eng", false)},
			"    audio_languages: [eng]\n    subtitle_languages: [eng]\n", nil,
			[]string{"-disposition:a:0", "+default", "-disposition:s:0", "+default"}},
		{"commentary dropped, default elsewhere kept", []probe.Stream{v, a(1, "eng", true, true), a(2, "eng", true, false)},
			"    keep_commentary: false\n", nil, nil},
		{"never-a-silent-file fallback", []probe.Stream{v, a(1, "jpn", true, false), s(2, "jpn", false)},
			"    audio_languages: [eng]\n    subtitle_languages: [eng]\n", nil, nil},
		// default_audio_language.
		{"language: the default moves to it", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false)},
			"    default_audio_language: eng\n", nil, []string{"-disposition:a:0", "-default", "-disposition:a:1", "+default"}},
		{"language: already the default", []probe.Stream{v, a(1, "eng", true, false), a(2, "jpn", false, false)},
			"    default_audio_language: ENG\n", nil, []string{"-disposition:a:0", "+default"}},
		{"language: commentary skipped", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, true), a(3, "eng", false, false)},
			"    default_audio_language: eng\n", nil,
			[]string{"-disposition:a:0", "-default", "-disposition:a:2", "+default"}},
		{"language: the first of two", []probe.Stream{v, a(1, "eng", false, false), a(2, "jpn", true, false), a(3, "jpn", true, false)},
			"    default_audio_language: jpn\n", nil,
			[]string{"-disposition:a:1", "+default", "-disposition:a:2", "-default"}},
		{"language: re-encoded in place is passed over", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false), a(3, "eng", false, false)},
			"    default_audio_language: eng\n", map[int]bool{2: true},
			[]string{"-disposition:a:0", "-default", "-disposition:a:2", "+default"}},
		{"language: only re-encoded in place, as if unset", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false)},
			"    default_audio_language: eng\n", map[int]bool{2: true}, nil},
		{"language: only commentary, as if unset", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, true)},
			"    default_audio_language: eng\n", nil, nil},
		{"language: none kept, hand-on as if unset", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false), a(3, "fre", false, false)},
			"    audio_languages: [eng, fre]\n    default_audio_language: ger\n", nil, []string{"-disposition:a:0", "+default"}},
		{"language: dropped by the selection, hand-on as if unset", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false)},
			"    audio_languages: [eng]\n    default_audio_language: jpn\n", nil, []string{"-disposition:a:0", "+default"}},
		{"language: with the subtitle hand-on", []probe.Stream{v, a(1, "jpn", true, false), a(2, "eng", false, false), s(3, "jpn", true), s(4, "eng", false)},
			"    subtitle_languages: [eng]\n    default_audio_language: eng\n", nil,
			[]string{"-disposition:a:0", "-default", "-disposition:a:1", "+default", "-disposition:s:0", "+default"}},
		{"language: the file's other code for it", []probe.Stream{v, a(1, "jpn", true, false), a(2, "ger", false, false)},
			"    default_audio_language: deu\n", nil, []string{"-disposition:a:0", "-default", "-disposition:a:1", "+default"}},
		{"language: an untagged track is not in it", []probe.Stream{v, a(1, "", true, false), a(2, "eng", false, false)},
			"    default_audio_language: eng\n", nil, []string{"-disposition:a:0", "-default", "-disposition:a:1", "+default"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DeriveStreamPlan(c.streams, selectionProfile(t, c.root), "h264").DefaultDispositionArgs(c.inPlace)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("DefaultDispositionArgs = %q, want %q", got, c.want)
			}
		})
	}
}

// TestStreamPlan_NoInferredDefaultArgs pins where ffmpeg's own default inference is switched
// off: a type with two or more output streams and none default, naming the stream ffmpeg would
// mark (the first that is not an attached picture).
func TestStreamPlan_NoInferredDefaultArgs(t *testing.T) {
	v := func(i int, dflt, pic bool) probe.Stream {
		return probe.Stream{Index: i, Type: probe.TypeVideo, Default: dflt, AttachedPicture: pic}
	}
	a := func(i int, lang string, dflt bool) probe.Stream {
		return probe.Stream{Index: i, Type: probe.TypeAudio, Language: lang, Default: dflt}
	}
	s := func(i int, lang string, dflt bool) probe.Stream {
		return probe.Stream{Index: i, Type: probe.TypeSubtitle, Language: lang, Default: dflt}
	}
	att := probe.Stream{Index: 9, Type: probe.TypeAttachment}
	att2 := probe.Stream{Index: 10, Type: probe.TypeAttachment}
	cases := []struct {
		name     string
		streams  []probe.Stream
		root     string
		attached bool
		want     []string
	}{
		{"one of each type", []probe.Stream{v(0, false, false), a(1, "eng", false), s(2, "eng", false)}, "", false, nil},
		{"two audio, one default", []probe.Stream{v(0, false, false), a(1, "eng", false), a(2, "jpn", true)}, "", false, nil},
		{"two audio, none default", []probe.Stream{v(0, false, false), a(1, "eng", false), a(2, "jpn", false)}, "", false,
			[]string{"-disposition:a:0", "-default"}},
		{"two subtitles, none default", []probe.Stream{v(0, true, false), a(1, "eng", true), s(2, "eng", false), s(3, "jpn", false)},
			"", false, []string{"-disposition:s:0", "-default"}},
		{"every type", []probe.Stream{v(0, false, false), v(1, false, false), a(2, "eng", false), a(3, "jpn", false),
			s(4, "eng", false), s(5, "jpn", false)}, "", false,
			[]string{"-disposition:v:0", "-default", "-disposition:a:0", "-default", "-disposition:s:0", "-default"}},
		{"selection leaves one", []probe.Stream{v(0, false, false), a(1, "eng", false), a(2, "jpn", false)},
			"    audio_languages: [eng]\n", false, nil},
		{"selection leaves two", []probe.Stream{v(0, false, false), a(1, "eng", false), a(2, "jpn", false), a(3, "fre", false)},
			"    audio_languages: [jpn, fre]\n", false, []string{"-disposition:a:0", "-default"}},
		{"picture first in the map", []probe.Stream{v(0, false, true), v(1, false, false), a(2, "eng", false)}, "", false,
			[]string{"-disposition:v:1", "-default"}},
		{"pictures carried as attachments", []probe.Stream{v(0, false, false), v(1, false, true), a(2, "eng", false)}, "", true, nil},
		{"only pictures besides none", []probe.Stream{v(0, false, true), v(1, false, true)}, "", false, nil},
		{"attachments are not a type it reads", []probe.Stream{v(0, false, false), a(1, "eng", false), att, att2}, "", false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DeriveStreamPlan(c.streams, selectionProfile(t, c.root), "h264").NoInferredDefaultArgs(c.attached)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("NoInferredDefaultArgs = %q, want %q", got, c.want)
			}
		})
	}
}

// TestPinnedFFmpeg_LeftAloneLosesOrMisplacesTheDefault pins the pinned ffmpeg's own
// disposition handling that DefaultDispositionArgs exists for, on the command lines this
// build wrote before it: a lone kept track is not made default, a command line that sets any
// disposition (an added track's `0`) infers none, and two or more kept tracks with none
// default get the FIRST marked, commentary or not. A pin whose ffmpeg stops doing any of this
// reds here, and the rule in docs/profiles.md#stream-selection is then to be read again.
func TestPinnedFFmpeg_LeftAloneLosesOrMisplacesTheDefault(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	// 0 video, 1 jpn (default), 2 eng commentary, 3 eng, 4 fre.
	mkSourceWithStreams(t, ffmpeg, src, asDefault(audioStream("jpn")), commentaryAudio("eng"),
		audioStream("eng"), audioStream("fre"))
	if got := defaultsOf(t, ffprobe, src, "a"); !reflect.DeepEqual(got, []bool{true, false, false, false}) {
		t.Fatalf("the fixture's audio default dispositions are %v, want only the first", got)
	}
	cases := []struct {
		name string
		args []string
		want []bool
	}{
		{"lone kept track", []string{"-map", "0:0", "-map", "0:3", "-c", "copy"}, []bool{false}},
		{"first kept is commentary", []string{"-map", "0:0", "-map", "0:2", "-map", "0:3", "-map", "0:4", "-c", "copy"},
			[]bool{true, false, false}},
		{"an added track's disposition", []string{"-map", "0:0", "-map", "0:3", "-map", "0:4", "-map", "0:3", "-c", "copy",
			"-disposition:a:2", "0"}, []bool{false, false, false}},
		// What NoInferredDefaultArgs relies on: `-default` on the stream the inference would
		// mark switches the inference off, and takes away nothing that stream carries.
		{"-default on the stream it would mark", []string{"-map", "0:0", "-map", "0:2", "-map", "0:3", "-map", "0:4",
			"-c", "copy", "-disposition:a:0", "-default"}, []bool{false, false, false}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := filepath.Join(dir, "out"+string(rune('0'+i))+".mkv")
			args := append([]string{"-hide_banner", "-loglevel", "error", "-y", "-i", src}, c.args...)
			ff(t, ffmpeg, append(args, "-f", "matroska", "--", out)...)
			got := defaultsOf(t, ffprobe, out, "a")
			t.Logf("pinned ffmpeg, %v: audio default dispositions %v", c.args, got)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("the pinned ffmpeg wrote audio default dispositions %v for %v, want %v", got, c.args, c.want)
			}
		})
	}
}
