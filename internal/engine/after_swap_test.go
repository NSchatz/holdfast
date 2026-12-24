package engine

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		records      int
	}{
		{"the source is untouched", "ext4", failingRename(errSwap), store.Failed, 0},
		{"applied despite the error", "ext4", applyingRename(errSwap), store.AppliedDespiteError, 1},
		{"nobody can say", "nfs", failingRename(errSwap), store.Indeterminate, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, src, _ := cancelledSwap(t, "movie.mkv", tc.rename, tc.fsType)
			if row, ok := ledgerRowFor(t, ts, src); !ok || row.Status != tc.want {
				t.Errorf("the ledger says %q (found %v), want %q", row.Status, ok, tc.want)
			}
			if got := retainedRows(t, ts); len(got) != tc.records {
				t.Errorf("the ledger holds %d undo record(s), want %d: %+v", len(got), tc.records, got)
			}
		})
	}
}

// deadlineStore notes how long each ledger write that follows the rename is given, and then takes
// its time over it.
type deadlineStore struct {
	store.Store
	renamed atomic.Bool
	mu      sync.Mutex
	left    map[string]time.Duration
}

const slowly = 600 * time.Millisecond

func (s *deadlineStore) note(ctx context.Context, write string) {
	if !s.renamed.Load() {
		return
	}
	var left time.Duration // none: the write has no bound
	if at, ok := ctx.Deadline(); ok {
		left = time.Until(at)
	}
	s.mu.Lock()
	s.left[write] = left
	s.mu.Unlock()
	time.Sleep(slowly)
}

func (s *deadlineStore) Retain(ctx context.Context, r store.Retained) error {
	s.note(ctx, "Retain")
	return s.Store.Retain(ctx, r)
}

func (s *deadlineStore) Claim(ctx context.Context, path, key, worker string, max int, in store.DecisionInputs, supersede ...string) (bool, error) {
	s.note(ctx, "Claim")
	return s.Store.Claim(ctx, path, key, worker, max, in, supersede...)
}

func (s *deadlineStore) Finish(ctx context.Context, path, key string, st store.Status, o *store.Outcome, max int) error {
	s.note(ctx, "Finish")
	return s.Store.Finish(ctx, path, key, st, o, max)
}

func (s *deadlineStore) Delete(ctx context.Context, path, key string) error {
	s.note(ctx, "Delete")
	return s.Store.Delete(ctx, path, key)
}

func (s *deadlineStore) RecordSwapIncident(ctx context.Context, in store.SwapIncident) error {
	s.note(ctx, "RecordSwapIncident")
	return s.Store.RecordSwapIncident(ctx, in)
}

// slowLog stalls on each line about a failed swap, which is said after the library was looked at
// and before the ledger is written: the place where stalled storage would hold the job.
type slowLog struct{ slog.Handler }

func (h slowLog) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "swap failed") {
		time.Sleep(slowly)
	}
	return h.Handler.Handle(ctx, r)
}

// Every ledger write after a rename is given the whole bound: neither storage that stalls before
// it nor the slow write in front of it takes any of that away. And the bound is ten seconds, short
// enough that a ledger that has stopped answering does not hold a shutdown open.
func TestAfterSwap_EachWriteHasTheWholeBound(t *testing.T) {
	const bound = 10 * time.Second
	for _, tc := range []struct {
		name, fsType string
		rename       func(string, string) error
		want         []string
	}{
		{"swapped", "ext4", os.Rename, []string{"Retain", "Claim", "Finish", "Delete"}},
		{"failed", "ext4", failingRename(errSwap), []string{"Finish"}},
		{"applied despite the error", "ext4", applyingRename(errSwap), []string{"Retain", "RecordSwapIncident"}},
		{"nobody can say", "nfs", failingRename(errSwap), []string{"RecordSwapIncident"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ffmpeg, ffprobe := tools(t)
			d := t.TempDir()
			src := filepath.Join(d, "movie.mkv")
			mkH264(t, ffmpeg, src, "8M")
			eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.UndoWindowHours = 24 })
			eng.fsLookup = lookups(tc.fsType)
			eng.Log = slog.New(slowLog{eng.Log.Handler()})
			s := &deadlineStore{Store: ts, left: map[string]time.Duration{}}
			eng.Store = s
			eng.renameFn = func(oldpath, newpath string) error {
				s.renamed.Store(true)
				return tc.rename(oldpath, newpath)
			}
			// The clock is read among the looks at the library that precede the undo record.
			eng.undoNow = func() time.Time {
				if s.renamed.Load() {
					time.Sleep(slowly)
				}
				return time.Now()
			}
			if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
				t.Fatal(err)
			}
			for _, write := range tc.want {
				left, ok := s.left[write]
				if !ok || left > bound || left < bound-slowly/2 {
					t.Errorf("%s was given %v (made: %v), want all of %v", write, left, ok, bound)
				}
			}
			if len(s.left) != len(tc.want) {
				t.Errorf("writes after the rename = %v, want %v", s.left, tc.want)
			}
		})
	}
}
