package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// An original leaves its own path at the swap, and from then on its undo record is what restores
// or releases it. So every swap that is known to have happened gets one, as early as it can, and
// one nobody can vouch for keeps its original instead.

// A rename can report an error and still have taken effect. That is a swap like any other.
func TestSwapRecord_ASwapThatReportedAnErrorCanBeUndone(t *testing.T) {
	swapped := func(t *testing.T) (*undoRig, string, string, store.Retained) {
		r := newUndoRig(t, nil, "tv")
		src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
		sum := sha256f(t, src)
		r.eng.renameFn = applyingRename(errSwap)
		r.process(t, src)
		if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != store.AppliedDespiteError {
			t.Fatalf("the fixture's swap is %s (found %v), want %s", row.Status, ok, store.AppliedDespiteError)
		}
		rec := onlyRetained(t, r.ts)
		if rec.SourcePath != src || rec.SwappedPath != src || rec.SwappedFingerprint != probe.Fingerprint(src) ||
			sha256f(t, rec.RetainedPath) != sum || rec.SourceBytes != probe.FileSize(rec.RetainedPath) {
			t.Fatalf("the undo record does not describe the swap: %+v", rec)
		}
		return r, src, sum, rec
	}
	t.Run("restored", func(t *testing.T) {
		r, src, sum, _ := swapped(t)
		if _, err := r.eng.Restore(context.Background(), src); err != nil {
			t.Fatal(err)
		}
		r.notEncodedAgain(t, src, sum, 24)
	})
	t.Run("released", func(t *testing.T) {
		r, _, _, rec := swapped(t)
		r.eng.undoNow = func() time.Time { return time.Unix(rec.ExpiresAt, 0) }
		r.eng.ReleaseExpired(context.Background())
		if exists(rec.RetainedPath) || len(retainedRows(t, r.ts)) != 0 {
			t.Error("the original outlived its window")
		}
	})
}

// Whether that swap happened is not known, so neither is whether the link is the last copy of the
// original. A record would delete it when the window closes. It stays, and the log says where.
func TestSwapRecord_ASwapNobodyCanVouchForKeepsItsOriginal(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	key, sum := probe.Fingerprint(src), sha256f(t, src)
	r.eng.renameFn = failingRename(errSwap)
	r.eng.fsLookup = lookups("nfs")
	r.process(t, src)
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != store.Indeterminate {
		t.Fatalf("the fixture's swap is %s (found %v), want %s", row.Status, ok, store.Indeterminate)
	}

	r.eng.undoNow = func() time.Time { return time.Now().Add(9999 * time.Hour) }
	r.eng.ReleaseExpired(context.Background())
	link, ok := RetainedLink(src, key)
	if !ok || sha256f(t, link) != sum || len(retainedRows(t, r.ts)) != 0 {
		t.Fatalf("link %s (found %v), records %+v: want the original kept with no record", link, ok, retainedRows(t, r.ts))
	}
	for _, line := range jsonRecords(t, r.logs.String()) {
		if line["file"] == src && line["original_also_at"] == link {
			return
		}
	}
	t.Errorf("no log line names %s:\n%s", link, r.logs.String())
}

// The rename took the original's own name, so nothing comes between it and the record: not even
// the flush of the directory, which slow storage can hold for as long as it likes.
func TestSwapRecord_InPlaceItIsTheNextThingAfterTheRename(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	sum := sha256f(t, src)
	flushed := false
	r.eng.fsyncPath = func(path string) error {
		if path == filepath.Dir(src) && sha256f(t, src) != sum {
			flushed = true
			if got := retainedRows(t, r.ts); len(got) != 1 {
				t.Errorf("the original lost its name and the ledger holds %d record(s)", len(got))
			}
		}
		return nil
	}
	r.process(t, src)
	if !flushed {
		t.Fatal("the fixture never saw the directory flushed after the rename")
	}
}

// Into another container the original keeps its name until holdfast removes it, so its record is
// there before that. A run killed at that point has both files, and loses neither.
func TestSwapRecord_IntoAnotherContainerItPrecedesTheRemoval(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mp4"))
	final := filepath.Join(r.root, "tv", "film.mkv")
	sum := sha256f(t, src)
	killed := errors.New("killed")
	r.eng.hookAfterRename = func() error {
		if !exists(src) {
			t.Error("the original was removed before the hook")
		}
		return killed
	}
	if err := r.eng.ProcessFile(context.Background(), "w0", src); !errors.Is(err, killed) {
		t.Fatalf("err = %v", err)
	}
	rec := onlyRetained(t, r.ts)
	if rec.SourcePath != src || rec.SwappedPath != final || rec.SwappedFingerprint != probe.Fingerprint(final) {
		t.Fatalf("the undo record does not describe the swap: %+v", rec)
	}
	encode := sha256f(t, final)

	r.restart(t, nil)
	for _, at := range []int64{rec.RetainedAt, rec.ExpiresAt} {
		r.eng.undoNow = func() time.Time { return time.Unix(at, 0) }
		if err := r.eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !exists(src) || sha256f(t, src) != sum || !exists(final) || sha256f(t, final) != encode {
			t.Fatalf("a later run changed what the killed one left: %v", listDir(t, filepath.Dir(src)))
		}
	}
	if exists(rec.RetainedPath) || len(retainedRows(t, r.ts)) != 0 {
		t.Error("the link outlived its window")
	}

	// Where the rename is not known to be durable the original stays, and nothing is recorded.
	other := newUndoRig(t, nil, "tv")
	src = other.rec.source(t, filepath.Join(other.root, "tv", "film.mp4"))
	other.eng.fsyncPath = func(path string) error {
		if path == filepath.Dir(src) {
			return errors.New("I/O error")
		}
		return nil
	}
	_ = other.eng.ProcessFile(context.Background(), "w0", src)
	if !exists(src) || len(retainedRows(t, other.ts)) != 0 {
		t.Errorf("original there = %v, records = %+v: want it kept and none", exists(src), retainedRows(t, other.ts))
	}
}
