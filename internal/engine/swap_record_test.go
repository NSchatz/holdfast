package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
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

// Into another container the original is still at its own path when its record is written. Where
// that fails the original stays there: removed, it would be left with a name nobody knows.
func TestSwapRecord_NothingIsRemovedForARecordThatWasNotWritten(t *testing.T) {
	for name, refusal := range map[string]error{
		"it cannot be written": errors.New("database or disk is full"),
		"it is refused":        store.ErrRetentionLive,
	} {
		t.Run(name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mp4"))
			final := filepath.Join(r.root, "tv", "film.mkv")
			key, sum := probe.Fingerprint(src), sha256f(t, src)
			r.eng.Store = &gatedStore{Store: r.ts, retain: func(store.Retained) error { return refusal }}
			if err := r.eng.ProcessFile(context.Background(), "w0", src); !errors.Is(err, refusal) {
				t.Errorf("err = %v, want it to say why", err)
			}
			if !exists(src) || sha256f(t, src) != sum || !exists(final) {
				t.Fatalf("the folder holds %v, want the original and its replacement", listDir(t, filepath.Dir(src)))
			}
			if link, ok := RetainedLink(src, key); ok {
				t.Errorf("a link no record names was left at %s", link)
			}
			row, ok := ledgerRowFor(t, r.ts, src)
			if !ok || row.Status != store.Failed || !strings.Contains(row.Outcome.Reason, final) {
				t.Errorf("row = %s %q (found %v), want a failure that names both files", row.Status, row.Outcome.Reason, ok)
			}

			// The next run leaves both files alone and says why.
			r.restart(t, nil)
			if err := r.eng.RunOneshot(context.Background()); err != nil {
				t.Fatal(err)
			}
			row, _ = ledgerRowFor(t, r.ts, src)
			if encoded(r.rec, src) || !exists(src) || !exists(final) || row.Outcome.Reason != SkipTargetExists {
				t.Errorf("the next run: encoded %v, row %s %q, folder %v", encoded(r.rec, src), row.Status, row.Outcome.Reason,
					listDir(t, filepath.Dir(src)))
			}
		})
	}
}

// Between the last look at the source and its removal the directory is flushed and the ledger
// written. A file that comes to the path in that time was never encoded, and nothing retained it.
func TestSwapRecord_OnlyTheOriginalIsRemoved(t *testing.T) {
	type change func(t *testing.T, r *undoRig, src string)
	replaced := func(t *testing.T, r *undoRig, src string) { r.replace(t, src) }
	for _, tc := range []struct {
		name   string
		window int
		change change
	}{
		{"replaced", 24, replaced},
		{"replaced, nothing retained", 0, replaced},
		{"replaced by a file of the same size and time", 24, func(t *testing.T, _ *undoRig, src string) {
			fi, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.Remove(src), os.WriteFile(src, make([]byte, fi.Size()), 0o600),
				os.Chtimes(src, fi.ModTime(), fi.ModTime())); err != nil {
				t.Fatal(err)
			}
		}},
		{"written to", 24, func(t *testing.T, _ *undoRig, src string) {
			f, err := os.OpenFile(src, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, werr := f.WriteString("more")
			if err := errors.Join(werr, f.Close()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, func(c *config.Config) { c.UndoWindowHours = tc.window }, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mp4"))
			final, newer := filepath.Join(r.root, "tv", "film.mkv"), ""
			r.eng.fsyncPath = func(path string) error { // the flush of the folder after the rename
				if path == filepath.Dir(src) && newer == "" {
					tc.change(t, r, src)
					newer = sha256f(t, src)
				}
				return nil
			}
			r.process(t, src)
			if newer == "" {
				t.Fatal("the fixture's folder was never flushed")
			}
			if !exists(src) || sha256f(t, src) != newer {
				t.Error("a file that was not encoded was removed")
			}
			if row, ok := ledgerRowFor(t, r.ts, final); !ok || row.Status != store.Done {
				t.Errorf("the swap's own row is %s (found %v), want done", row.Status, ok)
			}
		})
	}
}

// A restore can take the replacement back before the job that made it writes its done row.
func TestSwapRecord_AnUndoneSwapWinsNoSpace(t *testing.T) {
	for _, base := range []string{"film.mp4", "film.mkv"} {
		t.Run(base, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", base))
			sum, restored := sha256f(t, src), false
			r.eng.fsyncPath = func(path string) error {
				// In place the first flush after the record; otherwise the one after the removal.
				if path != filepath.Dir(src) || restored || (exists(src) && sha256f(t, src) == sum) {
					return nil
				}
				restored = true
				_, err := NewUndoWindow(r.eng.Cfg, r.ts, discardLogger()).Restore(context.Background(), src)
				return err
			}
			var events []Event
			r.eng.Observer = func(ev Event) { events = append(events, ev) }
			r.process(t, src)
			if !restored || sha256f(t, src) != sum {
				t.Fatal("the fixture's restore did not land beside the job")
			}
			rows, err := r.ts.List(context.Background(), nil, 0)
			if err != nil || len(rows) != 1 || rows[0].Outcome.Reason != SkipRestoredOriginal {
				t.Errorf("rows = %+v, %v; want the restore's alone", rows, err)
			}
			for _, ev := range events {
				if ev.Status == store.Done {
					t.Errorf("a swap that was undone was announced: %+v", ev)
				}
			}
		})
	}
}
