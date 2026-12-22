package engine

import (
	"path/filepath"
	"sync"
	"testing"
)

// The coverage can be replaced while another goroutine is reading it: a health sweep runs
// beside whatever publishes the next one. Every sweep must see one whole coverage or the
// other, never a mixture. Under -race this is also the proof that the two do not race.
func TestCoverage_IsReplacedWholeUnderAReader(t *testing.T) {
	root := t.TempDir()
	a := []string{filepath.Join(root, "a1"), filepath.Join(root, "a2")}
	b := []string{filepath.Join(root, "b1"), filepath.Join(root, "b2")}
	for _, dir := range append(append([]string{}, a...), b...) {
		mustWrite(t, filepath.Join(dir, "film.mkv"))
	}
	e := coverageEngine(t, root, a)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				e.SetCoverage(b, nil)
				e.SetCoverage(a, nil)
			}
		}
	}()
	for range 200 {
		var seen []string
		e.HealthSources(func() bool { return false }, func(p string) bool {
			seen = append(seen, filepath.Base(filepath.Dir(p)))
			return true
		})
		if len(seen) != 2 || seen[0][0] != seen[1][0] {
			t.Errorf("one sweep read %v, want both directories of one coverage", seen)
			break
		}
	}
	close(stop)
	wg.Wait()
}

// The snapshot is the engine's own: a caller that goes on using the slice it handed over
// changes nothing a reader sees.
func TestCoverage_DoesNotAliasTheCallersSlice(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "in", "film.mkv"))
	mustWrite(t, filepath.Join(root, "out", "film.mkv"))
	dirs := []string{filepath.Join(root, "in")}
	e := coverageEngine(t, root, dirs)
	dirs[0] = filepath.Join(root, "out")
	if got, _ := e.enumerate(); len(got) != 1 || got[0] != filepath.Join(root, "in", "film.mkv") {
		t.Fatalf("enumerate() = %v, want the directory the coverage was set with", got)
	}
}
