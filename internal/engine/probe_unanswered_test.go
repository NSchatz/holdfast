package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// What the first two of the three probes ahead of an encode ask for; the third is probe.StreamEntries.
const (
	scalarEntries = "stream=codec_name,bit_rate,field_order,codec_tag_string,pix_fmt,width,height,color_primaries,color_transfer," +
		"color_space,color_range:format=duration,format_name"
	videoStreamEntries = "stream=index:stream_disposition=attached_pic"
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
	for _, tc := range []struct {
		name, entries, missing string
		mutate                 func(*config.Config, string)
	}{
		{"the scalar fields", scalarEntries, FailUnreadable, nil},
		{"the scalar fields, under a root that needs the height", scalarEntries, FailUnreadable,
			func(c *config.Config, _ string) { c.MaxHeight = 240; c.UndoWindowHours = 1 }},
		{"the video streams", videoStreamEntries, "the video streams could not be listed", nil},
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

// A run that is stopped stops its ffprobe, which is no failure of the film: the row stays where the
// claim put it, for the recovery of the next start, and nothing is said about the film.
func TestProcessFile_AnInterruptedProbeIsNotAFailure(t *testing.T) {
	for _, entries := range []string{scalarEntries, videoStreamEntries, probe.StreamEntries} {
		t.Run(entries, func(t *testing.T) {
			r := newHostRig(t, "film.mkv", nil)
			dir := t.TempDir()
			asked := filepath.Join(dir, "asked")
			r.eng.Probe = probe.New(r.eng.Probe.FFmpeg, ffprobeThat(t, dir, r.ffprobe, entries, "", ": > '"+asked+"'; exec sleep 60"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				for !exists(asked) && ctx.Err() == nil {
					time.Sleep(5 * time.Millisecond)
				}
				cancel()
			}()
			if err := r.eng.ProcessFile(ctx, "w0", r.src); !errors.Is(err, context.Canceled) {
				t.Errorf("ProcessFile = %v, want the interruption", err)
			}
			if row, ok := ledgerRowFor(t, r.ts, r.src); !exists(asked) || !ok || !row.Status.Active() || strings.Contains(r.logs.String(), "FAIL") {
				t.Errorf("row = %s %q (found %v), want it active and no failure said:\n%s", row.Status, row.Outcome.Reason, ok, r.logs.String())
			}
		})
	}
}
