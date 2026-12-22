package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// The file on disk changes at the rename, and the ledger is written after it. A shutdown that
// lands in between must not drop those writes: the retained original would be one nothing can
// restore or release. The pass is what a daemon joins before it closes the ledger, so each case
// reads the ledger the moment a cancelled pass returns.

// cancelledSwap runs one pass over base with the undo window open, cancelling it inside the swap.
func cancelledSwap(t *testing.T, base string, rename func(oldpath, newpath string) error, fsType string) (*testStore, string, string) {
	t.Helper()
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, base)
	mkH264(t, ffmpeg, src, "8M")
	sum := sha256f(t, src)
	eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.UndoWindowHours = 24 })
	eng.fsLookup = lookups(fsType)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	renamed := false
	eng.renameFn = func(oldpath, newpath string) error {
		renamed = true
		cancel()
		return rename(oldpath, newpath)
	}
	if err := eng.RunOneshot(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOneshot: %v", err)
	}
	if !renamed {
		t.Fatal("the fixture never reached the swap")
	}
	return ts, src, sum
}

func TestAfterSwap_ACancelledJobStillRecordsItsSwap(t *testing.T) {
	for name, base := range map[string]string{"in place": "movie.mkv", "into another container": "movie.mp4"} {
		t.Run(name, func(t *testing.T) {
			ts, src, sum := cancelledSwap(t, base, os.Rename, "ext4")
			final := filepath.Join(filepath.Dir(src), "movie.mkv")

			r := onlyRetained(t, ts)
			if r.SourcePath != src || r.SwappedPath != final || r.SwappedFingerprint != probe.Fingerprint(final) ||
				sha256f(t, r.RetainedPath) != sum {
				t.Errorf("the undo record does not describe the swap: %+v", r)
			}
			if !ledgerHas(t, ts, store.Done, "movie.mkv") {
				t.Error("the swap has no done row")
			}
			rows, err := ts.List(context.Background(), nil, 0)
			if err != nil || len(rows) != 1 {
				t.Errorf("the ledger holds %d row(s) (%v), want the done row alone: %+v", len(rows), err, rows)
			}
		})
	}
}

func TestAfterSwap_ACancelledJobStillRecordsAFailedSwap(t *testing.T) {
	for _, tc := range []struct {
		name, fsType string
		rename       func(string, string) error
		want         store.Status
	}{
		{"the source is untouched", "ext4", failingRename(errSwap), store.Failed},
		{"applied despite the error", "ext4", applyingRename(errSwap), store.AppliedDespiteError},
		{"nobody can say", "nfs", failingRename(errSwap), store.Indeterminate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, src, _ := cancelledSwap(t, "movie.mkv", tc.rename, tc.fsType)
			if row, ok := ledgerRowFor(t, ts, src); !ok || row.Status != tc.want {
				t.Errorf("the ledger says %q (found %v), want %q", row.Status, ok, tc.want)
			}
		})
	}
}

// A ledger that has stopped answering may not hold a shutdown open.
func TestAfterSwap_IsBounded(t *testing.T) {
	type key struct{}
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "kept"))
	cancel()
	ctx, done := afterSwap(parent)
	if ctx.Err() != nil || ctx.Value(key{}) != "kept" {
		t.Errorf("err = %v, value = %v; want a live context carrying the job's values", ctx.Err(), ctx.Value(key{}))
	}
	if _, ok := ctx.Deadline(); !ok {
		t.Error("the writes after a swap have no bound")
	}
	done()
	if ctx.Err() == nil {
		t.Error("the context outlives its release")
	}
}
