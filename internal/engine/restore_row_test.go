package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// A restore puts back bytes whose encode the operator rejected. The one thing between them and
// the same encoder is the row the restore records, so it is there before the file is and it
// replaces every other row for that file. With the undo window since turned off, a scan that got
// past it would destroy the original for good.

// notEncodedAgain asserts passes of another process, with that window, leave the restored
// original alone.
func (r *undoRig) notEncodedAgain(t *testing.T, src, sum string, hours int) {
	t.Helper()
	r.restart(t, func(c *config.Config) { c.UndoWindowHours = hours })
	for range 2 {
		if err := r.eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !exists(src) || sha256f(t, src) != sum {
			t.Fatalf("window %dh: the restored original was encoded again", hours)
		}
	}
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Outcome.Reason != SkipRestoredOriginal {
		t.Errorf("row = %s %q (found %v), want %s", row.Status, row.Outcome.Reason, ok, SkipRestoredOriginal)
	}
}

// A copy of the original at its own path is recorded as held, under the very key the original
// comes back with. The copy is removed, as the restore asks, and the original restored.
func TestRestoreRow_OutlastsTheRowOfAHandCopy(t *testing.T) {
	for _, hours := range []int{24, 0} {
		t.Run(strconv.Itoa(hours)+"h", func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := filepath.Join(r.root, "tv", "film.mp4") // swapped into film.mkv
			h := r.swap(t, src)
			b, err := os.ReadFile(h.record.RetainedPath)
			if err != nil {
				t.Fatal(err)
			}
			was, err := os.Stat(h.record.RetainedPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.WriteFile(src, b, 0o644), os.Chtimes(src, was.ModTime(), was.ModTime())); err != nil {
				t.Fatal(err)
			}
			r.process(t, src)
			r.skippedAsHeld(t, src)
			if err := os.Remove(src); err != nil {
				t.Fatal(err)
			}
			if _, err := r.eng.Restore(context.Background(), src); err != nil {
				t.Fatal(err)
			}
			r.notEncodedAgain(t, src, h.sum, hours)
		})
	}
}

// restoreStore calls at before each ledger write a restore makes.
type restoreStore struct {
	store.Store
	at func(write string) error
}

func (s restoreStore) RecordRestored(ctx context.Context, path, key string) error {
	if err := s.at("RecordRestored"); err != nil {
		return err
	}
	return s.Store.RecordRestored(ctx, path, key)
}

func (s restoreStore) MarkRestored(ctx context.Context, path string, at int64) error {
	return errors.Join(s.at("MarkRestored"), s.Store.MarkRestored(ctx, path, at))
}

func (s restoreStore) Delete(ctx context.Context, path, key string) error {
	return errors.Join(s.at("Delete"), s.Store.Delete(ctx, path, key))
}

// The restore runs in a process of its own beside the daemon, whose scan can land anywhere in it.
// Here one lands at every ledger write the restore makes.
func TestRestoreRow_IsThereBeforeTheFile(t *testing.T) {
	for _, base := range []string{"film.mkv", "film.mp4"} {
		for _, hours := range []int{24, 0} {
			t.Run(base+"/"+strconv.Itoa(hours)+"h", func(t *testing.T) {
				r := newUndoRig(t, nil, "tv")
				src := filepath.Join(r.root, "tv", base)
				h := r.swap(t, src)
				r.restart(t, func(c *config.Config) { c.UndoWindowHours = hours })
				scans := 0
				cli := NewUndoWindow(r.eng.Cfg, restoreStore{r.ts, func(string) error {
					if exists(src) && sha256f(t, src) == h.sum {
						scans++
					}
					if exists(src) {
						r.process(t, src)
					}
					return nil
				}}, discardLogger())
				if _, err := cli.Restore(context.Background(), src); err != nil {
					t.Fatal(err)
				}
				if scans == 0 {
					t.Fatal("the fixture never scanned the restored original during the restore")
				}
				r.notEncodedAgain(t, src, h.sum, hours)
			})
		}
	}
}

// handRecord is a live record of an original swapped into another container, made without an
// encoder: nothing here is about how the swap came to be.
func handRecord(t *testing.T, ts *testStore, dir string) (r store.Retained, key string) {
	t.Helper()
	r = store.Retained{
		SourcePath: filepath.Join(dir, "film.mp4"), SwappedPath: filepath.Join(dir, "film.mkv"),
		RetainedPath: filepath.Join(dir, UndoDirName, "film.mp4"), SourceBytes: 8, RetainedAt: 1, ExpiresAt: 2,
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(r.RetainedPath), 0o755),
		os.WriteFile(r.RetainedPath, []byte("original"), 0o644), os.WriteFile(r.SwappedPath, []byte("encode"), 0o644)); err != nil {
		t.Fatal(err)
	}
	r.SwappedFingerprint = probe.Fingerprint(r.SwappedPath)
	if err := ts.Retain(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return r, probe.Fingerprint(r.RetainedPath)
}

// Every mutable guard's row is cleared by the next claim, and so is a failure with attempts left,
// a dry run's row, one a killed run left active, and any decision whose settings have moved.
func TestRestoreRow_ReplacesEveryRowAScanWouldTakeBack(t *testing.T) {
	type row struct {
		st     store.Status
		reason string
	}
	rows := []row{{store.Failed, "x"}, {store.WouldTranscode, ""}, {store.Probing, ""}, {store.Pending, ""},
		{store.Done, ""}, {store.Skipped, SkipLowBitrate}}
	for _, reason := range mutableGuardSkips {
		rows = append(rows, row{store.Skipped, reason})
	}
	ctx := context.Background()
	for _, was := range rows {
		t.Run(string(was.st)+" "+was.reason, func(t *testing.T) {
			dir := t.TempDir()
			ts := newTestStore(t, t.TempDir())
			r, key := handRecord(t, ts, dir)
			if ok, err := ts.Claim(ctx, r.SourcePath, key, "w0", 3, store.DecisionInputs{}); err != nil || !ok {
				t.Fatalf("claim = %v, %v", ok, err)
			}
			if err := ts.Finish(ctx, r.SourcePath, key, was.st, &store.Outcome{Reason: was.reason}, 3); err != nil {
				t.Fatal(err)
			}

			cfg := baseCfg(dir)
			if _, err := NewUndoWindow(cfg, ts, discardLogger()).Restore(ctx, r.SourcePath); err != nil {
				t.Fatal(err)
			}
			if _, err := ts.RecoverStale(ctx); err != nil {
				t.Fatal(err)
			}
			if ok, err := ts.Claim(ctx, r.SourcePath, key, "w0", 3, store.DecisionInputs{}, mutableGuardSkips...); err != nil || ok {
				t.Errorf("claim = %v, %v: the next scan takes the restored original", ok, err)
			}
			if got, ok := ledgerRowFor(t, ts, r.SourcePath); !ok || got.Status != store.Skipped || got.Outcome.Reason != SkipRestoredOriginal {
				t.Errorf("row = %s %q (found %v), want %s", got.Status, got.Outcome.Reason, ok, SkipRestoredOriginal)
			}
		})
	}
}

// A restore that could not be recorded would be undone by the next scan, so it does not happen.
func TestRestoreRow_NothingMovesWhereItCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	ts := newTestStore(t, t.TempDir())
	r, _ := handRecord(t, ts, dir)
	full := errors.New("database or disk is full")
	u := NewUndoWindow(baseCfg(dir), restoreStore{ts, func(string) error { return full }}, discardLogger())
	if _, err := u.Restore(context.Background(), r.SourcePath); !errors.Is(err, full) {
		t.Fatalf("err = %v, want the ledger's own", err)
	}
	if exists(r.SourcePath) || !exists(r.RetainedPath) || !exists(r.SwappedPath) {
		t.Error("a refused restore moved a file")
	}
	if got := onlyRetained(t, ts); got.RetainedPath != r.RetainedPath || got.RestoredAt != nil {
		t.Errorf("the record is no longer live: %+v", got)
	}
}

func TestRestoreRow_IsTakenBackWhereTheRestoreFails(t *testing.T) {
	dir := t.TempDir()
	ts := newTestStore(t, t.TempDir())
	r, _ := handRecord(t, ts, dir)
	if err := ts.DropRetained(context.Background(), r.SourcePath, r.RetainedPath); err != nil {
		t.Fatal(err)
	}
	r.SourcePath = filepath.Join(dir, "gone", "film.mp4") // no such folder, so the rename fails
	if err := ts.Retain(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, err := NewUndoWindow(baseCfg(dir), ts, discardLogger()).Restore(context.Background(), r.SourcePath); err == nil {
		t.Fatal("the fixture's restore did not fail")
	}
	if row, ok := ledgerRowFor(t, ts, r.SourcePath); ok {
		t.Errorf("the ledger says %s %q of a file that was never restored", row.Status, row.Outcome.Reason)
	}
	if !exists(r.RetainedPath) || !exists(r.SwappedPath) {
		t.Error("a failed restore changed what is on disk")
	}
}
