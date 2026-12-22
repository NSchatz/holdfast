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

// What earlier runs left in the retention area: a link no record names must not become an
// original's only name, and one a record names, or a record itself, must not go with another's.

// leftover makes a source and the link an interrupted run took of it, under this build's name or
// an earlier build's.
func (r *undoRig) leftover(t *testing.T, name func(src, key string) string) (src, link string) {
	t.Helper()
	src = r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	written(t, src, time.Unix(1_700_000_001, 0)) // a file written now holds a release back by itself
	link = name(src, probe.Fingerprint(src))
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(src, link)); err != nil {
		t.Fatal(err)
	}
	return src, link
}

func windowOff(c *config.Config) { c.UndoWindowHours = 0 }

func TestUndoLeftover_IsRemovedBeforeASwapThatRecordsNothing(t *testing.T) {
	for name, path := range map[string]func(src, key string) string{
		"this build's name": retainedPathFor, "an earlier build's": legacyRetainedPathFor,
	} {
		t.Run(name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src, link := r.leftover(t, path)
			foreign := filepath.Join(filepath.Dir(link), "kept.mkv")
			if err := os.WriteFile(foreign, []byte("somebody's"), 0o600); err != nil {
				t.Fatal(err)
			}
			r.restart(t, windowOff)
			r.eng.renameFn = func(from, to string) error {
				if exists(link) {
					t.Error("the link was still there at the swap")
				}
				return os.Rename(from, to)
			}
			r.process(t, src)
			if codecOf(t, r.ffprobe, src) != "hevc" {
				t.Fatal("the file was not swapped")
			}
			if exists(link) || !exists(foreign) {
				t.Errorf("link there = %v, other file there = %v; want the link alone gone", exists(link), exists(foreign))
			}
		})
	}
}

// Swapping past a leftover that stays would strand the original, so the file waits. Nothing was
// found out about it, so nothing is said about it.
func TestUndoLeftover_NothingIsSwappedWhereItCannotBeRemoved(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, link := r.leftover(t, retainedPathFor)
	sum := sha256f(t, src)
	r.restart(t, windowOff)
	r.eng.Store = unlistedStore{r.ts}
	r.process(t, src)
	if sha256f(t, src) != sum || !exists(link) {
		t.Fatal("a file was swapped past a leftover link")
	}
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != store.Pending {
		t.Errorf("row = %s (found %v), want pending", row.Status, ok)
	}
	if got := listDir(t, filepath.Dir(src)); len(got) != 2 {
		t.Errorf("the folder holds %v, want the source and the retention area", got)
	}
	r.eng.Store = r.ts
	r.process(t, src)
	if codecOf(t, r.ffprobe, src) != "hevc" || exists(link) {
		t.Error("the file was held out once the link could be removed")
	}
}

// unlistedStore cannot list the undo records.
type unlistedStore struct{ store.Store }

func (unlistedStore) ListRetained(context.Context) ([]store.Retained, error) {
	return nil, errors.New("disk I/O error")
}

func TestUndoLeftover_ADryRunLeavesIt(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, link := r.leftover(t, retainedPathFor)
	r.restart(t, func(c *config.Config) { windowOff(c); c.DryRun = true })
	r.process(t, src)
	if !exists(link) {
		t.Error("a dry run removed a file")
	}
}

// A job that gives up its swap drops the link it took, while its source is still that very file.
// Where the source was replaced the link may be the last copy, and the log then names it, unless a
// live record already does.
func TestUndoLeftover_AnAbandonedSwapKeepsWhatMayBeTheLastCopy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(r *undoRig, t *testing.T, src string)
		recorded bool
		unlisted bool
		kept     bool
		said     string
	}{
		{"source in place", nil, false, false, false, ""},
		{"source in place, recorded", nil, true, false, true, ""},
		{"source replaced", another, false, false, true, "the link to that original is kept"},
		{"source replaced by one of its size and time", (*undoRig).twin, false, false, true, "the link to that original is kept"},
		{"source gone", gone, false, false, true, "the link to that original is kept"},
		{"source replaced, recorded", another, true, false, true, ""},
		{"nobody can say", another, true, true, true, "could not establish whether an undo record names this link"},
		{"the link cannot be looked at", closedArea, false, false, true, "cannot be looked at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src, link := r.leftover(t, retainedPathFor)
			sum, key := sha256f(t, src), probe.Fingerprint(src)
			if tc.recorded {
				if err := r.eng.undo().record(context.Background(), src, src, link, probe.FileSize(src)); err != nil {
					t.Fatal(err)
				}
			}
			r.eng.hookAfterRetain = func(string) error {
				if tc.unlisted {
					r.eng.Store = unlistedStore{r.ts}
				}
				if tc.change != nil {
					tc.change(r, t, src)
				}
				if probe.Fingerprint(src) != key {
					return nil // the look at the source before the swap ends the job
				}
				return errors.New("given up")
			}
			r.process(t, src)
			_ = os.Chmod(filepath.Dir(link), 0o755)
			if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != store.Failed {
				t.Fatalf("the fixture's job is %s (found %v), want it given up", row.Status, ok)
			}
			if exists(link) != tc.kept || (tc.kept && sha256f(t, link) != sum) {
				t.Errorf("link there = %v, want %v with the original's bytes", exists(link), tc.kept)
			}
			named := false
			for _, l := range strings.Split(r.logs.String(), "\n") {
				if strings.Contains(l, `"level":"WARN"`) && strings.Contains(l, link) {
					named = true
					if tc.said == "" || !strings.Contains(l, tc.said) {
						t.Errorf("logged %s, want %q", l, tc.said)
					}
				}
			}
			if named != (tc.said != "") {
				t.Errorf("a warning named the link = %v, want %v:\n%s", named, tc.said != "", r.logs)
			}
		})
	}
}

func another(r *undoRig, t *testing.T, src string) { r.replace(t, src) }

func gone(_ *undoRig, t *testing.T, src string) {
	if err := os.Remove(src); err != nil {
		t.Error(err)
	}
}

// twin replaces src by other bytes that its fingerprint cannot tell from the first.
func (r *undoRig) twin(t *testing.T, src string) {
	fi, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	key := probe.Fingerprint(src)
	data[len(data)-1] ^= 0xff
	if err := errors.Join(os.Remove(src), os.WriteFile(src, data, 0o600), os.Chtimes(src, fi.ModTime(), fi.ModTime())); err != nil {
		t.Fatal(err)
	}
	if probe.Fingerprint(src) != key {
		t.Fatal("the fixture's second file has a fingerprint of its own")
	}
}

func closedArea(_ *undoRig, t *testing.T, src string) {
	if os.Geteuid() == 0 {
		t.Skip("root may look into any directory")
	}
	if err := os.Chmod(filepath.Join(filepath.Dir(src), UndoDirName), 0); err != nil {
		t.Fatal(err)
	}
}

// Two jobs can want the same leftover gone. The one that comes second has nothing to say about it.
func TestUndoLeftover_OneAnotherJobRemovedIsNoObstacle(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, link := r.leftover(t, retainedPathFor)
	r.restart(t, windowOff)
	key := probe.Fingerprint(src)
	r.eng.Store = &askedStore{r.ts, func() { _ = os.Remove(link) }}
	if err := r.eng.undo().removeLeftover(context.Background(), src, key); err != nil {
		t.Errorf("removeLeftover = %v, want nothing in the way", err)
	}
}

// The question to the ledger takes time, and the source can be replaced meanwhile. So the source is
// looked at after it, right before the link would go, and the log says that the link stayed.
func TestUndoLeftover_ASourceReplacedWhileTheLedgerIsAskedKeepsTheLink(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Config)
		status store.Status
	}{{"an abandoned swap", nil, store.Failed}, {"a leftover, with the window off", windowOff, store.Pending}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, tc.change, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			sum, link := sha256f(t, src), retainedPathFor(src, probe.Fingerprint(src))
			r.eng.hookAfterRetain = func(string) error { return errors.New("given up") }
			if tc.change != nil {
				r.eng.fsyncPath = func(string) error { // the encode is there, and the swap is next
					if exists(link) {
						return nil
					}
					return errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(src, link))
				}
			}
			next, early := "", tc.change != nil // the records are listed once more before that removal
			r.eng.Store = &askedStore{r.ts, func() {
				if next != "" || !exists(link) {
					return
				}
				if early {
					early = false
					return
				}
				next = r.replace(t, src)
			}}
			r.process(t, src)
			if next == "" {
				t.Fatal("the ledger was not asked while the link was there")
			}
			if !exists(link) || sha256f(t, link) != sum {
				t.Errorf("link there = %v; the last copy of the original is gone", exists(link))
			}
			if sha256f(t, src) != next {
				t.Error("the new file was overwritten")
			}
			if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != tc.status {
				t.Errorf("row = %s (found %v), want %s", row.Status, ok, tc.status)
			}
			if !strings.Contains(r.logs.String(), "the link to that original is kept") || !strings.Contains(r.logs.String(), link) {
				t.Errorf("the log does not name the kept link:\n%s", r.logs)
			}
		})
	}
}

// askedStore calls asked each time the undo records are listed.
type askedStore struct {
	store.Store
	asked func()
}

func (s *askedStore) ListRetained(ctx context.Context) ([]store.Retained, error) {
	s.asked()
	return s.Store.ListRetained(ctx)
}

// Two processes sweep the same ledger. The slow one has listed the expired records when the other
// releases that original and swaps the next file at the same path. The record it then drops must
// be the one it listed, not the one that took its place.
func TestUndoLeftover_ASlowSweepDropsNoNewerRecord(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := filepath.Join(r.root, "tv", "film.mkv")
	h := r.swap(t, src)
	next := r.replace(t, src)
	expired := func() time.Time { return time.Unix(h.record.ExpiresAt, 0) }
	r.restart(t, nil)
	r.eng.undoNow = expired

	slow := NewUndoWindow(r.eng.Cfg, r.ts, discardLogger())
	var second store.Retained
	slow.now = func() time.Time { // read right after the records were listed
		if second.RetainedPath == "" {
			if err := r.eng.RunOneshot(context.Background()); err != nil {
				t.Error(err)
			}
			second = onlyRetained(t, r.ts)
		}
		return expired()
	}
	slow.ReleaseExpired(context.Background())

	if second.RetainedPath == h.record.RetainedPath || sha256f(t, second.RetainedPath) != next {
		t.Fatalf("the fixture's second swap did not retain the second file: %+v", second)
	}
	if got := retainedRows(t, r.ts); len(got) != 1 || got[0] != second {
		t.Errorf("the ledger holds %+v, want the second original's record", got)
	}
}

// A ledger that fails at the one question before the swap fails for the next file too. A run asked
// for one file must not encode the whole library to find that out.
func TestUndoLeftover_AJobSentBackSpendsTheBound(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	var films []string
	for _, name := range []string{"a.mkv", "b.mkv", "c.mkv"} {
		films = append(films, r.rec.source(t, filepath.Join(r.root, "tv", name)))
	}
	r.restart(t, nil)
	count := func() (n int) {
		for _, f := range films {
			if encoded(r.rec, f) {
				n++
			}
		}
		return n
	}
	r.eng.Store = &gatedStore{Store: r.ts, live: func(path string) error {
		if encoded(r.rec, path) { // only ever at the check before the swap
			return errors.New("disk I/O error")
		}
		return nil
	}}
	if err := r.eng.RunBounded(context.Background(), Bound{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 1 {
		t.Errorf("a run bounded to one file encoded %d", got)
	}
	for _, f := range films {
		if codecOf(t, r.ffprobe, f) != "h264" {
			t.Errorf("%s was swapped", f)
		}
	}
}

// locked makes a directory nobody but root can add or remove names in, until the test ends.
func locked(t *testing.T, dir string) (unlock func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root may write to any directory")
	}
	set := func(mode os.FileMode) {
		if err := os.Chmod(dir, mode); err != nil {
			t.Error(err)
		}
	}
	set(0o555)
	t.Cleanup(func() {
		if exists(dir) {
			set(0o755)
		}
	})
	return func() { set(0o755) }
}

// skippedAsStuck asserts path has the skip an operator can act on, with no failure counted.
func (r *undoRig) skippedAsStuck(t *testing.T, path string) {
	t.Helper()
	row, ok := ledgerRowFor(t, r.ts, path)
	if !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipUndoLeftoverNotRemoved || row.FailCount != 0 {
		t.Errorf("row = %s %q, %d failure(s) (found %v), want skipped %s with none",
			row.Status, row.Outcome.Reason, row.FailCount, ok, SkipUndoLeftoverNotRemoved)
	}
}

// A link holdfast may not remove is found out before the encode, said on the file's row, and does
// not keep a bounded run from the files behind it.
func TestUndoLeftover_OneThatCannotBeRemovedCostsNoEncode(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, link := r.leftover(t, retainedPathFor)
	behind := r.rec.source(t, filepath.Join(r.root, "tv", "later.mkv"))
	unlock := locked(t, filepath.Dir(link))
	run := func() {
		t.Helper()
		r.restart(t, windowOff)
		if err := r.eng.RunBounded(context.Background(), Bound{Limit: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		run()
		if encoded(r.rec, src) {
			t.Error("the file was encoded for a swap that could not happen")
		}
		r.skippedAsStuck(t, src)
	}
	if codecOf(t, r.ffprobe, behind) != "hevc" {
		t.Error("a second run with --limit 1 did not get past the file")
	}
	unlock()
	run()
	if codecOf(t, r.ffprobe, src) != "hevc" || exists(link) {
		t.Error("the file was held out once the link could be removed")
	}
}

// The same found out only right before the swap: nothing is swapped, and the encode does not stay.
func TestUndoLeftover_OneThatAppearsDuringTheEncodeStopsTheSwap(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	sum, link := sha256f(t, src), retainedPathFor(src, probe.Fingerprint(src))
	r.restart(t, windowOff)
	r.eng.fsyncPath = func(path string) error {
		if path == filepath.Dir(src) || exists(link) {
			return nil
		}
		err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(src, link))
		locked(t, filepath.Dir(link))
		return err
	}
	r.process(t, src)
	if !encoded(r.rec, src) || !exists(link) {
		t.Fatal("the fixture's link did not appear during the encode")
	}
	if sha256f(t, src) != sum {
		t.Error("a file was swapped past a leftover link")
	}
	r.skippedAsStuck(t, src)
	if got := listDir(t, filepath.Dir(src)); len(got) != 2 {
		t.Errorf("the folder holds %v, want the source and the retention area", got)
	}
}

// What licenses removing a link: it is this very file's, no live record names it, and the caller
// is told where it stayed.
func TestUndoLeftover_OnlyThisFilesUnrecordedLinkIsRemoved(t *testing.T) {
	setup := func(t *testing.T) (r *undoRig, src, link string, remove func() error) {
		r = newUndoRig(t, windowOff, "tv")
		src, link = r.leftover(t, retainedPathFor)
		key := probe.Fingerprint(src)
		return r, src, link, func() error { return r.eng.undo().removeLeftover(context.Background(), src, key) }
	}
	t.Run("another file", func(t *testing.T) {
		_, _, link, remove := setup(t)
		if err := errors.Join(os.Remove(link), os.WriteFile(link, []byte("another film"), 0o600)); err != nil {
			t.Fatal(err)
		}
		if err := remove(); err != nil || !exists(link) {
			t.Errorf("err = %v, file there = %v; want it left alone and in nobody's way", err, exists(link))
		}
	})
	t.Run("recorded", func(t *testing.T) {
		r, src, link, remove := setup(t)
		other := filepath.Join(filepath.Dir(src), "other.mkv")
		if err := r.eng.undo().record(context.Background(), other, other, link, 1); err != nil {
			t.Fatal(err)
		}
		if err := remove(); !errors.Is(err, errEarlierRetentionRecorded) || !exists(link) {
			t.Errorf("err = %v, link there = %v; want it refused and kept", err, exists(link))
		}
		r.process(t, src)
		if encoded(r.rec, src) || !exists(link) {
			t.Error("a file whose link a live record names was encoded, or lost the link")
		}
		r.skippedAsHeld(t, src)
	})
	t.Run("not removable", func(t *testing.T) {
		_, _, link, remove := setup(t)
		locked(t, filepath.Dir(link))
		if err := remove(); !errors.Is(err, os.ErrPermission) || !exists(link) {
			t.Errorf("err = %v, link there = %v; want the refusal passed on", err, exists(link))
		}
	})
}

// With the window on, a retention that is bound to fail costs no encode either.
func TestUndoLeftover_ARetentionBoundToFailCostsNoEncode(t *testing.T) {
	for name, block := range map[string]func(t *testing.T, src, link string) error{
		"the area is a file": func(_ *testing.T, _, link string) error {
			return os.WriteFile(filepath.Dir(link), nil, 0o600)
		},
		"the name is taken": func(_ *testing.T, _, link string) error {
			return errors.Join(os.Mkdir(filepath.Dir(link), 0o755), os.WriteFile(link, []byte("another film"), 0o600))
		},
		"the area cannot be written": func(t *testing.T, _, link string) error {
			err := os.Mkdir(filepath.Dir(link), 0o755)
			locked(t, filepath.Dir(link))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			if err := block(t, src, retainedPathFor(src, probe.Fingerprint(src))); err != nil {
				t.Fatal(err)
			}
			r.process(t, src)
			if encoded(r.rec, src) {
				t.Error("the file was encoded for a swap that could not happen")
			}
			if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
				t.Errorf("row = %s %q (found %v), want %s", row.Status, row.Outcome.Reason, ok, SkipUndoRetentionFailed)
			}
		})
	}
	// An interrupted run's own link is there to be used again, wherever it lies.
	t.Run("the link is already there", func(t *testing.T) {
		r := newUndoRig(t, nil, "tv")
		src, link := r.leftover(t, retainedPathFor)
		locked(t, filepath.Dir(link))
		r.process(t, src)
		if codecOf(t, r.ffprobe, src) != "hevc" || onlyRetained(t, r.ts).RetainedPath != link {
			t.Error("a link that could be used again held the file out")
		}
	})
}

// A job may reuse a link an earlier run recorded. Once nobody can say whether its swap happened,
// that record must not delete what may be the last copy.
func TestUndoLeftover_ASwapNobodyCanVouchForOutlivesAnEarlierRecord(t *testing.T) {
	r, linked, src := twoNames(t)
	r.restart(t, nil)
	key, sum := probe.Fingerprint(src), sha256f(t, src)
	link := retainedPathFor(src, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(src, link),
		r.eng.undo().record(context.Background(), src, src, link, probe.FileSize(src))); err != nil {
		t.Fatal(err)
	}
	// And another process can record it under the film's other name in the meantime.
	r.eng.renameFn = func(from, to string) error {
		return errors.Join(errSwap, r.eng.undo().record(context.Background(), linked, linked, retainedPathFor(linked, key), 1))
	}
	r.eng.fsLookup = lookups("nfs")
	r.process(t, src)
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != store.Indeterminate {
		t.Fatalf("the fixture's swap is %s (found %v), want %s", row.Status, ok, store.Indeterminate)
	}
	r.eng.undoNow = func() time.Time { return time.Now().Add(9999 * time.Hour) }
	r.eng.ReleaseExpired(context.Background())
	if !exists(link) || sha256f(t, link) != sum {
		t.Error("the link was deleted when an earlier record's window closed")
	}
	if n := len(retainedRows(t, r.ts)); n != 0 {
		t.Errorf("%d live record(s) of a link nobody can vouch for", n)
	}
}
