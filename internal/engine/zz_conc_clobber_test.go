package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
)

// A distinct file that appears at the swap's target AFTER the one collision check and before the
// rename. Everything between the two (the copy back from scratch, the sidecars, the temp's fsync,
// the undo link) can take minutes on a big film.
func TestZZ_AFileThatAppearsAtTheTargetWhileTheCopyComesBackIsNotOverwritten(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, undo := range []float64{0, 24} {
		for _, where := range []string{"copy back", "temp fsync"} {
			t.Run(where, func(t *testing.T) {
				root, scratch := scratchDirs(t)
				src := filepath.Join(root, "film.mp4")
				mkH264(t, ffmpeg, src, "8M")
				srcSum := md5f(t, src)
				other := filepath.Join(t.TempDir(), "other.mkv")
				mkH264Mandelbrot(t, ffmpeg, other, "4M")
				otherSum := md5f(t, other)
				final := filepath.Join(root, "film.mkv")

				eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, root, nil, func(c *config.Config) {
					c.ContainerExt = "mkv"
					c.UndoWindowHours = int(undo)
					if where == "copy back" {
						c.ScratchDir = scratch
					}
				})
				landed := 0
				arrives := func() {
					if landed > 0 {
						return
					}
					landed++
					b, err := os.ReadFile(other)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(final, b, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if where == "copy back" {
					eng.afterCopyBack = func(string) error { arrives(); return nil }
				} else {
					eng.fsyncPath = func(p string) error {
						if strings.Contains(filepath.Base(p), TempMarker) {
							arrives()
						}
						return fsyncPath(p)
					}
				}
				if err := eng.RunOneshot(context.Background()); err != nil {
					t.Fatalf("RunOneshot: %v", err)
				}
				if landed != 1 {
					t.Fatalf("the other film landed %d times", landed)
				}
				out, status, ok := outcomeFor(t, ts, src)
				t.Logf("undo=%v: folder now %v; source row %v %q %q", undo, listDir(t, root), ok, status, out.Reason)
				outF, statusF, okF := outcomeFor(t, ts, final)
				t.Logf("final row: %v %q %q", okF, statusF, outF.Reason)
				if got := md5f(t, final); got != otherSum {
					t.Errorf("DATA LOSS: the distinct film that appeared at %s was overwritten (codec now %s)", final, codecOf(t, ffprobe, final))
				}
				if !exists(src) {
					t.Errorf("the source is gone too")
				} else if md5f(t, src) != srcSum {
					t.Errorf("the source changed")
				}
			})
		}
	}
}
