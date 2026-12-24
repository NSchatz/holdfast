package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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

// once calls do the first time the undo records are listed.
func once(st store.Store, do func()) store.Store {
	done := false
	return &askedStore{st, func() {
		if !done {
			done = true
			do()
		}
	}}
}

// A whole release can fit between the job's link and its question to the ledger, which then names
// nothing. The link is gone, so it is taken again.
func TestReleaseClaim_AReleaseThatFinishedInBetweenLeavesALink(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, sum, rec := r.expired(t, 30*time.Hour)
	sweep := r.sweeper(t, nil)
	u := r.eng.undo()
	u.Store = once(r.ts, func() {
		if rep := sweep.ReleaseExpired(context.Background()); rep.Released != 1 || exists(rec.RetainedPath) {
			t.Errorf("report %+v, link there %v; the fixture's sweep released nothing", rep, exists(rec.RetainedPath))
		}
	})
	link, err := u.retain(context.Background(), src, probe.Fingerprint(src))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(link) || sha256f(t, link) != sum {
		t.Errorf("a swap would go ahead with nothing at %s", link)
	}
}

// The record can know the folder by its other name. It is settled all the same.
func TestReleaseClaim_ARecordUnderTheOtherNameIsSettledToo(t *testing.T) {
	ctx := context.Background()
	at := time.Now().Add(-30 * time.Hour)
	recorded := func(t *testing.T, r *undoRig, src, link string) store.Retained {
		t.Helper()
		rec := store.Retained{SourcePath: src, SwappedPath: src, RetainedPath: link, SourceBytes: 1,
			SwappedFingerprint: "1:1", RetainedAt: at.Unix(), ExpiresAt: at.Add(time.Hour).Unix()}
		if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), r.ts.Retain(ctx, rec)); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	t.Run("expired", func(t *testing.T) {
		r, linked, real := twoNames(t)
		key, sum := probe.Fingerprint(real), sha256f(t, real)
		recorded(t, r, linked, retainedPathFor(linked, key))
		sweep := r.sweeper(t, nil)
		link, err := r.eng.undo().retain(ctx, real, key)
		if err != nil {
			t.Fatal(err)
		}
		sweep.ReleaseExpired(ctx)
		if !exists(link) || sha256f(t, link) != sum {
			t.Error("the link was deleted between the retention and the swap")
		}
	})
	t.Run("claimed", func(t *testing.T) {
		r, linked, real := twoNames(t)
		key := probe.Fingerprint(real)
		rec := recorded(t, r, linked, retainedPathFor(linked, key))
		if ok, err := r.eng.undo().claimRelease(ctx, &rec); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
		if _, err := r.eng.undo().retain(ctx, real, key); !errors.Is(err, errReleaseUnderWay) {
			t.Errorf("retain = %v, want %v", err, errReleaseUnderWay)
		}
	})
	// A hard-linked copy has a link and a record of its own, which are not this job's.
	t.Run("a copy's", func(t *testing.T) {
		r, _, real := twoNames(t)
		key := probe.Fingerprint(real)
		theirs := filepath.Join(r.root, "seed", "film.mkv")
		rec := recorded(t, r, theirs, retainedPathFor(theirs, key))
		if err := os.Link(real, rec.RetainedPath); err != nil {
			t.Fatal(err)
		}
		if ok, err := r.eng.undo().claimRelease(ctx, &rec); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
		if _, err := r.eng.undo().retain(ctx, real, key); err != nil {
			t.Errorf("retain = %v; a copy's release held this file back", err)
		}
		if got := onlyRetained(t, r.ts); got.ExpiresAt != rec.ExpiresAt {
			t.Errorf("a copy's record was changed to expire at %d, was %d", got.ExpiresAt, rec.ExpiresAt)
		}
	})
	t.Run("out of sight", func(t *testing.T) {
		r, linked, real := twoNames(t)
		key, sum := probe.Fingerprint(real), sha256f(t, real)
		rec := recorded(t, r, linked, retainedPathFor(linked, key))
		if err := os.Remove(filepath.Dir(linked)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.eng.undo().retain(ctx, real, key); err == nil || !strings.Contains(err.Error(), linked) {
			t.Errorf("retain = %v, want a refusal that names the record of %s", err, linked)
		}
		if got := onlyRetained(t, r.ts); got.ExpiresAt != rec.ExpiresAt {
			t.Error("a record nobody could compare was renewed")
		}
		// And it is found before the encode.
		r.restart(t, nil)
		r.process(t, real)
		row, ok := ledgerRowFor(t, r.ts, real)
		if encoded(r.rec, real) || sha256f(t, real) != sum || !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
			t.Errorf("encoded %v, row %s %q; want no encode and %s", encoded(r.rec, real), row.Status, row.Outcome.Reason, SkipUndoRetentionFailed)
		}
	})
}

// A record that outlasts the swap keeps its expiry, however often a job takes its link.
func TestReleaseClaim_AWindowIsRenewedOnlyOnceItCloses(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, _, _ := r.expired(t, 30*time.Hour)
	key, now := probe.Fingerprint(src), time.Now()
	r.eng.undoNow = func() time.Time { return now }
	retain := func() int64 {
		t.Helper()
		if _, err := r.eng.undo().retain(context.Background(), src, key); err != nil {
			t.Fatal(err)
		}
		return onlyRetained(t, r.ts).ExpiresAt
	}
	window := int64(r.eng.Cfg.UndoWindow().Seconds())
	first := retain()
	if first != now.Unix()+window {
		t.Fatalf("an expired record was renewed to %d, want %d", first, now.Unix()+window)
	}
	now = now.Add(r.eng.Cfg.UndoWindow() - releaseClaimFor - time.Minute)
	if got := retain(); got != first {
		t.Errorf("a window with more than %v left was moved from %d to %d", releaseClaimFor, first, got)
	}
	now = now.Add(2 * time.Minute)
	if got := retain(); got != now.Unix()+window {
		t.Errorf("a window about to close expires at %d, want %d", got, now.Unix()+window)
	}
}

// An operator who restores at the last moment gets the original, whichever of the two is first in
// the ledger, and the sweep reports no failure.
func TestReleaseClaim_ARestoreWinsOverAnExpiry(t *testing.T) {
	ctx := context.Background()
	for _, first := range []string{"the restore", "the claim"} {
		t.Run(first, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := filepath.Join(r.root, "tv", "film.mkv")
			h := r.swap(t, src)
			closed := func() time.Time { return time.Unix(h.record.ExpiresAt, 0) }
			var logs lockedBuffer
			sweep := r.sweeper(t, nil)
			sweep.now, sweep.Log = closed, slog.New(slog.NewJSONHandler(&logs, nil))
			restorer := r.eng.undo()
			restorer.now = closed
			var rep ReleaseReport
			var err error
			if first == "the restore" {
				restorer.renameFn = func(from, to string) error {
					rep = sweep.ReleaseExpired(ctx)
					return os.Rename(from, to)
				}
				_, err = restorer.Restore(ctx, src)
			} else {
				err = errors.New("the sweep claimed nothing")
				sweep.Store = claiming{sweep.Store, func() { _, err = restorer.Restore(ctx, src) }}
				rep = sweep.ReleaseExpired(ctx)
			}
			if err != nil || sha256f(t, src) != h.sum {
				t.Fatalf("the original did not come back: %v", err)
			}
			if rep.Released != 0 || rep.Unrestorable != 0 || strings.Contains(logs.String(), `"level":"WARN"`) {
				t.Errorf("report %+v, want nothing released and no warning:\n%s", rep, &logs)
			}
			if rows := retainedRows(t, r.ts); len(rows) != 0 {
				t.Errorf("live records = %+v, want the one restored", rows)
			}
		})
	}
	// With no answer from the ledger, nobody knows who has the file.
	t.Run("no ledger", func(t *testing.T) {
		r := newUndoRig(t, nil, "tv")
		src := filepath.Join(r.root, "tv", "film.mkv")
		h := r.swap(t, src)
		u := r.eng.undo()
		u.now = func() time.Time { return time.Unix(h.record.ExpiresAt, 0) }
		u.Store = unclaimable{r.ts}
		if _, err := u.Restore(ctx, src); err == nil || !exists(h.record.RetainedPath) || sha256f(t, src) == h.sum {
			t.Errorf("restore = %v, want it refused with nothing moved", err)
		}
	})
}

// The time of a claim is no date for anybody to read.
func TestReleaseClaim_IsShownAsBeingReleased(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	rec := store.Retained{SourcePath: "/gone/film.mkv", RetainedPath: "/gone/.holdfast-undo/x", RetainedAt: 1, ExpiresAt: -1_800_000_000}
	for name, said := range map[string]string{
		"a file that waits":     fmt.Sprint(r.eng.heldArgs("/f", &rec)...),
		"a folder out of sight": folderOutOfSight(rec).Error(),
	} {
		if !strings.Contains(said, "being released") || strings.Contains(said, "19") {
			t.Errorf("%s: %s", name, said)
		}
	}
}

// The record of an interrupted run can know the film by another name, and stays beside this swap's
// own. With time left on it, it must still not take the link they share out of the new window.
func TestReleaseClaim_ARecordUnderTheOtherNameOutlastsTheSwap(t *testing.T) {
	ctx := context.Background()
	r, linked, real := twoNames(t)
	r.restart(t, nil)
	key, sum, now := probe.Fingerprint(real), sha256f(t, real), time.Now()
	link := retainedPathFor(real, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(real, link), r.ts.Retain(ctx, store.Retained{
		SourcePath: linked, SwappedPath: linked, RetainedPath: retainedPathFor(linked, key), SourceBytes: 1,
		SwappedFingerprint: "1:1", RetainedAt: now.Add(-23 * time.Hour).Unix(), ExpiresAt: now.Add(time.Hour).Unix()})); err != nil {
		t.Fatal(err)
	}
	r.process(t, real)
	r.eng.undoNow = func() time.Time { return now.Add(2 * time.Hour) }
	r.eng.ReleaseExpired(ctx)
	if sha256f(t, real) != sum && (!exists(link) || sha256f(t, link) != sum) {
		t.Fatal("the original was deleted two hours into its window")
	}

	// The same at the retention alone, whatever else may hold such a job back.
	r, linked, real = twoNames(t)
	key = probe.Fingerprint(real)
	left := time.Now().Add(r.eng.Cfg.UndoWindow() - time.Minute)
	if err := r.ts.Retain(ctx, store.Retained{SourcePath: linked, SwappedPath: linked, RetainedPath: retainedPathFor(linked, key),
		SourceBytes: 1, SwappedFingerprint: "1:1", RetainedAt: 1, ExpiresAt: left.Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.undo().retain(ctx, real, key); err != nil {
		t.Fatal(err)
	}
	if got := onlyRetained(t, r.ts).ExpiresAt; got <= left.Unix() {
		t.Errorf("the other record expires at %d, a minute before this swap's window does", got)
	}
}

// A link or a source that cannot be read is no finding that the source changed.
func TestReleaseClaim_AnUnreadableLinkIsNotAReplacedSource(t *testing.T) {
	for name, change := range map[string]func(*undoRig, *testing.T, string){
		"the link": closedArea,
		"the source": func(_ *undoRig, t *testing.T, src string) {
			if err := errors.Join(os.Remove(src), os.Symlink(src, src)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			sum, link := sha256f(t, src), retainedPathFor(src, probe.Fingerprint(src))
			changed := false
			r.eng.Store = &askedStore{r.ts, func() {
				if !changed && exists(link) {
					changed = true
					change(r, t, src)
				}
			}}
			r.process(t, src)
			_ = os.Chmod(filepath.Dir(link), 0o755)
			if !changed || !exists(link) || sha256f(t, link) != sum {
				t.Fatalf("changed %v, link there %v; want the original kept", changed, exists(link))
			}
			if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Outcome.Reason != SkipUndoRetentionFailed || row.FailCount != 0 {
				t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipUndoRetentionFailed)
			}
			r.warnedOf(t, link, "could not be read")
			if strings.Contains(r.logs.String(), "source changed") || strings.Contains(r.logs.String(), "no longer the file") {
				t.Errorf("the log says the source was replaced:\n%s", r.logs)
			}
		})
	}
}

// Another file of the same size and time finds its retained name taken by the earlier original. It
// waits until somebody moves that one, so the log has to say where it is.
func TestReleaseClaim_AnEarlierOriginalAtTheNameIsSaid(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("found after the encode=%v", late), func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			sum, link := sha256f(t, src), retainedPathFor(src, probe.Fingerprint(src))
			strand := func() error {
				if exists(link) {
					return nil
				}
				err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(src, link))
				r.twin(t, src)
				return err
			}
			if late {
				r.eng.fsyncPath = func(string) error { return strand() } // the encode is there, and the swap is next
			} else if err := strand(); err != nil {
				t.Fatal(err)
			}
			r.process(t, src)
			if sha256f(t, link) != sum || codecOf(t, r.ffprobe, src) == "hevc" || encoded(r.rec, src) != late {
				t.Fatalf("encoded = %v; want both files as they were", encoded(r.rec, src))
			}
			r.warnedOf(t, link, "earlier original")
		})
	}
}

// Any other file at the name is not taken for one.
func TestReleaseClaim_AnotherFileAtTheNameIsNoOriginal(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, link := r.leftover(t, retainedPathFor)
	key := probe.Fingerprint(src)
	if _, ok := earlierOriginalAt(src, key); ok {
		t.Error("the file's own link was taken for an earlier original")
	}
	if err := errors.Join(os.Remove(link), os.WriteFile(link, []byte("another file"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if _, ok := earlierOriginalAt(src, key); ok {
		t.Error("a file of another size and time was taken for an earlier original")
	}
}

// warnedOf asserts that one warning names path and says what.
func (r *undoRig) warnedOf(t *testing.T, path, what string) {
	t.Helper()
	for _, l := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(l, `"level":"WARN"`) && strings.Contains(l, path) && strings.Contains(l, what) {
			return
		}
	}
	t.Errorf("no warning names %s and says %q:\n%s", path, what, r.logs)
}
