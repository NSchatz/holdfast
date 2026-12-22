package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	written(t, real, time.Unix(1_700_000_001, 0)) // a file written now holds a release back by itself
	return r, filepath.Join(r.root, "a", "film.mkv"), real
}

// Another job swaps the film under its other name while this one is between its link and its swap,
// and has not recorded the original yet. This one finds another file at its source and gives up. The
// ledger names nothing, so only the file at the source says whose link that is.
func TestUndoTwoNames_AJobThatGivesUpKeepsTheOtherJobsOriginal(t *testing.T) {
	r, linked, real := twoNames(t)
	sum, key := sha256f(t, real), probe.Fingerprint(real)
	r.restart(t, nil)
	other, link := r.eng.undo(), ""
	r.eng.hookAfterRetain = func(string) (err error) {
		link, err = other.retain(context.Background(), linked, key)
		r.replace(t, linked)
		return err
	}
	r.process(t, real)
	if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Status != store.Failed || link == "" {
		t.Fatalf("the fixture's job is %s (found %v), want it given up", row.Status, ok)
	}
	if !exists(link) || sha256f(t, link) != sum {
		t.Fatalf("the original is gone: %s", link)
	}
	if err := other.record(context.Background(), linked, linked, link, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.Restore(context.Background(), linked); err != nil || sha256f(t, real) != sum {
		t.Errorf("the original did not come back: %v", err)
	}
}

// A record can know the folder by a link that was removed since. Nobody can say then that it does
// not name this file's link, so the link stays and the film is not swapped, until the window closes.
func TestUndoTwoNames_ARecordUnderARemovedLinkHoldsUntilItsWindowCloses(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	key := probe.Fingerprint(real)
	recorded, link := retainedPathFor(linked, key), retainedPathFor(real, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(real, link),
		r.eng.undo().record(context.Background(), linked, linked, recorded, probe.FileSize(real)),
		os.Remove(filepath.Dir(linked))); err != nil {
		t.Fatal(err)
	}
	expires := time.Unix(onlyRetained(t, r.ts).ExpiresAt, 0)
	r.restart(t, windowOff)
	r.process(t, real)
	if !exists(link) || sha256f(t, real) != sum || encoded(r.rec, real) {
		t.Fatalf("link there = %v; an original a record may promise was removed or swapped away", exists(link))
	}
	if logs := r.logs.String(); !strings.Contains(logs, linked) || !strings.Contains(logs, "when its undo window closes") {
		t.Errorf("the log names neither the record nor what ends the wait:\n%s", logs)
	}
	r.eng.undoNow = func() time.Time { return expires }
	r.eng.ReleaseExpired(context.Background())
	if n := len(retainedRows(t, r.ts)); n != 0 {
		t.Fatalf("%d record(s) after the window closed", n)
	}
	r.process(t, real)
	if codecOf(t, r.ffprobe, real) != "hevc" {
		t.Error("the film was held after its window closed")
	}
}

// A record whose own folder is there, without a retention area, promises nothing about this link.
func TestUndoTwoNames_ARecordOfAFolderInSightLeavesNoDoubt(t *testing.T) {
	r := newUndoRig(t, windowOff, "tv", "films")
	src, link := r.leftover(t, retainedPathFor)
	other := filepath.Join(r.root, "films", "film.mkv")
	if err := r.eng.undo().record(context.Background(), other, other, retainedPathFor(other, probe.Fingerprint(src)), 1); err != nil {
		t.Fatal(err)
	}
	r.process(t, src)
	if codecOf(t, r.ffprobe, src) != "hevc" || exists(link) {
		t.Error("the record of another folder held the film back")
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

// Storage that ignores case gives one link two names. A hard link beside it stands in for that here:
// one folder, one file, and names that differ only in case.
func TestUndoTwoNames_CaseAloneIsOneLinkOnlyForOneFile(t *testing.T) {
	r, linked, real := twoNames(t)
	upper, other := filepath.Join(filepath.Dir(linked), "FILM.mkv"), filepath.Join(filepath.Dir(real), "Film.mkv")
	if err := errors.Join(os.Link(real, upper), os.WriteFile(other, []byte("another film"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if !sameEntry(real, upper) || sameEntry(real, other) {
		t.Errorf("one file = %v, another file = %v; want only the first to be the same entry in %s",
			sameEntry(real, upper), sameEntry(real, other), r.root)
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
