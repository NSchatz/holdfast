package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// An ffprobe that gives no answer - it cannot start, it is killed, a library of its own is missing
// for a moment - has shown nothing about the film, whichever of the probes before the encode it was.
// The film is a failure the next scan tries again, and the row and the log say how ffprobe ended and
// the first line it wrote.
//
// The two stream lists made it a skip for good, `multi-video-stream` and `unreadable-stream-list`,
// which no scan looks at again; so did a root that needs the source's height, as
// `undetermined-source-height`. The scalar probe's failure was counted, and its cause thrown away.
func TestProcessFile_AProbeWithoutAnAnswerIsNoVerdictAboutTheFilm(t *testing.T) {
	const scalar = "stream=codec_name,bit_rate,field_order,codec_tag_string,pix_fmt,width,height,color_primaries,color_transfer," +
		"color_space,color_range:format=duration,format_name"
	for _, tc := range []struct {
		name, entries, missing string
		mutate                 func(*config.Config, string)
	}{
		{"the scalar fields", scalar, FailUnreadable, nil},
		{"the scalar fields, under a root that needs the height", scalar, FailUnreadable,
			func(c *config.Config, _ string) { c.MaxHeight = 240; c.UndoWindowHours = 1 }},
		{"the video streams", "stream=index:stream_disposition=attached_pic", "the video streams could not be listed", nil},
		{"every stream", probe.StreamEntries, "the streams could not be listed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHostRig(t, "film.mkv", tc.mutate)
			dir := t.TempDir()
			// It fails for one moment: the first time it is asked.
			once := "[ -e '" + dir + "/asked' ] || { : > '" + dir + "/asked'; echo 'ffprobe: cannot open a shared library' >&2; echo more >&2; exit 127; }"
			r.eng.Probe = probe.New(r.eng.Probe.FFmpeg, ffprobeThat(t, dir, r.ffprobe, tc.entries, "", once))

			r.pass(t)
			row, ok := ledgerRowFor(t, r.ts, r.src)
			want := tc.missing + ": ffprobe: exit status 127: ffprobe: cannot open a shared library"
			if !ok || row.Status != store.Failed || row.FailCount != 1 || row.Outcome.Reason != want {
				t.Fatalf("row = %s %q with %d failure(s) (found %v), want failed %q with one", row.Status, row.Outcome.Reason, row.FailCount, ok, want)
			}
			if logs := r.logs.String(); !strings.Contains(logs, "exit status 127: ffprobe: cannot open a shared library") {
				t.Errorf("the log does not say what stopped ffprobe:\n%s", logs)
			}
			if encoded(r.rec, r.src) || !exists(filepath.Join(dir, "asked")) {
				t.Fatal("the probe under test was never asked, or the film was encoded without its answer")
			}
			r.swapped(t)
		})
	}
}
