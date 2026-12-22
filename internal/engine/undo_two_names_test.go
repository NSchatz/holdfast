package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// One film under two names: a folder and a link to it, both inside the library. Two jobs on it
// hold one link to its original between them, and its record knows it by one of the names.

// twoNames is a library whose folder tv is also reachable as a, holding one film.
func twoNames(t *testing.T) (r *undoRig, linked, real string) {
	t.Helper()
	r = newUndoRig(t, nil, "tv")
	if err := os.Symlink(filepath.Join(r.root, "tv"), filepath.Join(r.root, "a")); err != nil {
		t.Fatal(err)
	}
	real = r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	return r, filepath.Join(r.root, "a", "film.mkv"), real
}

// The second job swaps while the first is between its link and its swap. The first then finds
// another file at its source and gives up, and must not take the second's original with it.
func TestUndoTwoNames_AJobThatGivesUpKeepsTheOtherJobsOriginal(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	r.restart(t, nil)
	first := true
	r.eng.hookAfterRetain = func(string) error {
		if first {
			first = false
			r.process(t, linked)
		}
		return nil
	}
	r.process(t, real)

	if row, ok := ledgerRowFor(t, r.ts, linked); !ok || row.Status != store.Done {
		t.Fatalf("the fixture's second job is %s (found %v), want its swap done", row.Status, ok)
	}
	if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Status != store.Failed {
		t.Fatalf("the fixture's first job is %s (found %v), want it given up", row.Status, ok)
	}
	if rec := onlyRetained(t, r.ts); !exists(rec.RetainedPath) || sha256f(t, rec.RetainedPath) != sum {
		t.Fatalf("the original is gone: %s", rec.RetainedPath)
	}
	if _, err := r.eng.Restore(context.Background(), linked); err != nil || sha256f(t, real) != sum {
		t.Errorf("the original did not come back: %v", err)
	}
}

// With the window off a leftover link is removed before the swap. One a live record names under
// the folder's other name is no leftover.
func TestUndoTwoNames_ALinkRecordedUnderTheOtherNameIsNoLeftover(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	key := probe.Fingerprint(real)
	recorded := retainedPathFor(linked, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(recorded), 0o755), os.Link(real, recorded),
		r.eng.undo().record(context.Background(), linked, linked, recorded, probe.FileSize(real))); err != nil {
		t.Fatal(err)
	}
	r.restart(t, windowOff)
	r.process(t, real)
	if !exists(recorded) || sha256f(t, recorded) != sum || sha256f(t, real) != sum {
		t.Errorf("link there = %v; a promised original was removed or swapped away", exists(recorded))
	}
}

// Every hard link to a film is one inode, and each has a retained link of its own. A record of one
// says nothing about the other's, in another folder or beside it.
func TestUndoTwoNames_ACopysRecordIsNotThisLinks(t *testing.T) {
	r, _, real := twoNames(t)
	key := probe.Fingerprint(real)
	mine := retainedPathFor(real, key)
	for name, other := range map[string]string{
		"another folder": retainedPathFor(filepath.Join(r.root, "seed", "film.mkv"), key),
		"another name":   retainedPathFor(filepath.Join(r.root, "tv", "film copy.mkv"), key),
	} {
		t.Run(name, func(t *testing.T) {
			for _, p := range []string{mine, other} {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(real, p); err != nil && !errors.Is(err, os.ErrExist) {
					t.Fatal(err)
				}
			}
			if sameEntry(mine, other) || !sameEntry(mine, retainedPathFor(filepath.Join(r.root, "a", "film.mkv"), key)) {
				t.Error("want one name in one folder to match under both its paths, and nothing else")
			}
		})
	}
}
