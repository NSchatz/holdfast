package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// A release sweep works through a list it read at its start, and a job can take one of those
// originals again meanwhile. The two settle it in the ledger, whichever process each is in: a
// sweep removes only what it has claimed, and a swap counts only on a link no sweep can claim.

// expired leaves what an interrupted run does: a source whose undo link is there and recorded,
// with a window that closed. The swap it was for did not last, so the link is still the source.
func (r *undoRig) expired(t *testing.T, ago time.Duration) (src, sum string, rec store.Retained) {
	t.Helper()
	src, link := r.leftover(t, retainedPathFor)
	at := time.Now().Add(-ago)
	rec = store.Retained{SourcePath: src, SwappedPath: src, RetainedPath: link, SourceBytes: probe.FileSize(src),
		SwappedFingerprint: "1:1", RetainedAt: at.Unix(), ExpiresAt: at.Add(time.Hour).Unix()}
	if err := r.ts.Retain(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return src, sha256f(t, src), rec
}

// staleList is a ledger whose list of records was read a while ago, over a handle of its own.
type staleList struct {
	store.Store
	rows []store.Retained
}

func (l staleList) ListRetained(context.Context) ([]store.Retained, error) { return l.rows, nil }

// sweeper is another process's sweep that has just read its list.
func (r *undoRig) sweeper(t *testing.T, change func(*config.Config)) *UndoWindow {
	t.Helper()
	st, err := store.Open(r.ts.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rows, err := st.ListRetained(context.Background())
	if err != nil || len(rows) == 0 {
		t.Fatalf("the fixture's sweep has nothing to release: %v, %v", rows, err)
	}
	cfg := r.eng.Cfg
	if change != nil {
		change(&cfg)
	}
	return NewUndoWindow(cfg, staleList{st, rows}, discardLogger())
}

func TestReleaseClaim_ASweepLeavesAnOriginalAJobTookAgain(t *testing.T) {
	past := func(c *config.Config) {
		c.UndoRetainUntilPlayed, c.UndoRetainCeilingHours = retainFraction, retainCeiling
		c.PlaybackSource = config.PlaybackSourceTautulli
	}
	for _, by := range []struct {
		name   string
		ago    time.Duration
		change func(*config.Config)
	}{
		{"window", 30 * time.Hour, nil},
		{"ceiling", (retainCeiling + 1) * time.Hour, past},
		{"floor", 30 * time.Hour, func(c *config.Config) { past(c); c.UndoRetainMinFreeGB = 1 }},
	} {
		for _, at := range []string{"before the rename", "after the swap"} {
			t.Run(by.name+", "+at, func(t *testing.T) {
				r := newUndoRig(t, nil, "tv")
				src, sum, _ := r.expired(t, by.ago)
				sweep := r.sweeper(t, by.change)
				sweep.fsID = func(string) (string, error) { return "one", nil }
				sweep.freeBytes = func(string) (uint64, error) { return 0, nil }
				var rep ReleaseReport
				if at == "before the rename" {
					r.eng.hookAfterRetain = func(string) error { rep = sweep.ReleaseExpired(context.Background()); return nil }
				}
				r.process(t, src)
				if at == "after the swap" {
					rep = sweep.ReleaseExpired(context.Background())
				}
				if codecOf(t, r.ffprobe, src) != "hevc" {
					t.Fatal("the fixture's job did not swap")
				}
				got := onlyRetained(t, r.ts)
				if !exists(got.RetainedPath) || sha256f(t, got.RetainedPath) != sum {
					t.Fatal("the original was deleted inside its new window")
				}
				if got.ExpiresAt <= time.Now().Unix() || rep.Released != 0 || rep.BytesReturned != 0 {
					t.Errorf("record %+v, report %+v; want a new window and nothing released", got, rep)
				}
				if _, err := r.eng.Restore(context.Background(), src); err != nil || sha256f(t, src) != sum {
					t.Errorf("restore: %v", err)
				}
			})
		}
	}
	// The control: the same sweep with no job in between.
	t.Run("nobody took it", func(t *testing.T) {
		r := newUndoRig(t, nil, "tv")
		src, sum, rec := r.expired(t, 30*time.Hour)
		if rep := r.sweeper(t, nil).ReleaseExpired(context.Background()); rep.Released != 1 {
			t.Errorf("report = %+v, want one released", rep)
		}
		if exists(rec.RetainedPath) || len(retainedRows(t, r.ts)) != 0 || sha256f(t, src) != sum {
			t.Error("an expired original was not released, or the source changed")
		}
	})
}

// claiming tells a test when a sweep has claimed a record and not yet removed its file.
type claiming struct {
	store.Store
	claimed func()
}

func (c claiming) SetRetentionExpiry(ctx context.Context, r store.Retained, at int64) (bool, error) {
	ok, err := c.Store.SetRetentionExpiry(ctx, r, at)
	if ok && at < 0 {
		c.claimed()
	}
	return ok, err
}

// The claim comes first: the job must not count on a link that is about to go.
func TestReleaseClaim_AJobLeavesAnOriginalASweepHasClaimed(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, sum, rec := r.expired(t, 30*time.Hour)
	sweep := r.sweeper(t, nil)
	seen := false
	sweep.Store = claiming{sweep.Store, func() {
		seen = true
		if !exists(rec.RetainedPath) {
			t.Error("the file went before the claim")
		}
		r.process(t, src)
		if sha256f(t, src) != sum {
			t.Error("a job swapped on a link a sweep was about to delete")
		}
		if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Outcome.Reason != SkipUndoRetentionFailed || row.FailCount != 0 {
			t.Errorf("row = %s %q (found %v), want %s", row.Status, row.Outcome.Reason, ok, SkipUndoRetentionFailed)
		}
	}}
	sweep.ReleaseExpired(context.Background())
	if !seen || exists(rec.RetainedPath) || len(retainedRows(t, r.ts)) != 0 {
		t.Fatalf("claimed %v, link there %v, records %+v; want it released", seen, exists(rec.RetainedPath), retainedRows(t, r.ts))
	}
	r.process(t, src)
	if got := onlyRetained(t, r.ts); codecOf(t, r.ffprobe, src) != "hevc" || sha256f(t, got.RetainedPath) != sum {
		t.Error("the next pass did not take the file")
	}
}

// A sweep that dies between its claim and the end of the release leaves a record that still leads
// to the file, and a later sweep finishes it. While it may be alive, nobody else touches it.
func TestReleaseClaim_ADeadSweepsClaimIsFinished(t *testing.T) {
	for name, removed := range map[string]bool{"before the removal": false, "after it": true} {
		t.Run(name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			_, _, rec := r.expired(t, 30*time.Hour)
			now := time.Now()
			if ok, err := r.eng.undo().claimRelease(context.Background(), &rec); err != nil || !ok {
				t.Fatalf("claim = %v, %v", ok, err)
			}
			if removed {
				if err := os.Remove(rec.RetainedPath); err != nil {
					t.Fatal(err)
				}
			}
			r.eng.undoNow = func() time.Time { return now.Add(releaseClaimFor / 2) }
			r.eng.ReleaseExpired(context.Background())
			if len(retainedRows(t, r.ts)) != 1 || exists(rec.RetainedPath) == removed {
				t.Fatal("a claim that may be a live sweep's was taken over")
			}
			r.eng.undoNow = func() time.Time { return now.Add(releaseClaimFor + time.Minute) }
			r.eng.ReleaseExpired(context.Background())
			if len(retainedRows(t, r.ts)) != 0 || exists(rec.RetainedPath) {
				t.Error("a dead sweep's release was never finished")
			}
		})
	}
}

// A file that cannot be removed is still promised, so the record is as it was before the claim.
func TestReleaseClaim_IsGivenBackWhereTheFileStays(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, _, rec := r.expired(t, 30*time.Hour)
	unlock := locked(t, filepath.Dir(rec.RetainedPath))
	if rep := r.eng.ReleaseExpired(context.Background()); rep.Released != 0 || !exists(rec.RetainedPath) {
		t.Fatalf("report = %+v; the fixture's file was removed", rep)
	}
	if got := onlyRetained(t, r.ts); got.ExpiresAt != rec.ExpiresAt {
		t.Errorf("expiry = %d, want the %d it had", got.ExpiresAt, rec.ExpiresAt)
	}
	unlock()
	r.process(t, src)
	if codecOf(t, r.ffprobe, src) != "hevc" {
		t.Error("the file was held out by a release that did not happen")
	}
}

// A ledger that cannot answer settles nothing, so nothing is removed and nothing is swapped.
func TestReleaseClaim_NothingHappensWithoutTheLedger(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, sum, rec := r.expired(t, 30*time.Hour)
	r.eng.Store = unclaimable{r.ts}
	r.eng.ReleaseExpired(context.Background())
	r.process(t, src)
	if !exists(rec.RetainedPath) || sha256f(t, src) != sum || len(retainedRows(t, r.ts)) != 1 {
		t.Error("an original was removed or swapped out with no answer from the ledger")
	}
}

type unclaimable struct{ store.Store }

func (unclaimable) SetRetentionExpiry(context.Context, store.Retained, int64) (bool, error) {
	return false, errors.New("disk I/O error")
}
