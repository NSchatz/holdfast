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
		replaced bool
		recorded bool
		unlisted bool
		kept     bool
		said     string
	}{
		{"source in place", false, false, false, false, ""},
		{"source in place, recorded", false, true, false, true, ""},
		{"source replaced", true, false, false, true, "the link to that original is kept"},
		{"source replaced, recorded", true, true, false, true, ""},
		{"nobody can say", true, true, true, true, "could not establish whether an undo record names this link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src, link := r.leftover(t, retainedPathFor)
			sum := sha256f(t, src)
			if tc.recorded {
				if err := r.eng.undo().record(context.Background(), src, src, link, probe.FileSize(src)); err != nil {
					t.Fatal(err)
				}
			}
			r.eng.hookAfterRetain = func(string) error {
				if tc.unlisted {
					r.eng.Store = unlistedStore{r.ts}
				}
				if tc.replaced {
					r.replace(t, src)
					return nil
				}
				return errors.New("given up")
			}
			r.process(t, src)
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

// The question to the ledger takes time, and the source can be replaced meanwhile. So the source is
// looked at after it, right before the link would go.
func TestUndoLeftover_ASourceReplacedWhileTheLedgerIsAskedKeepsTheLink(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Config)
	}{{"an abandoned swap", nil}, {"a leftover, with the window off", windowOff}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src, link := r.leftover(t, retainedPathFor)
			sum := sha256f(t, src)
			r.restart(t, tc.change)
			r.eng.hookAfterRetain = func(string) error { return errors.New("given up") }
			next := ""
			r.eng.Store = &askedStore{r.ts, func() {
				if next == "" && encoded(r.rec, src) {
					next = r.replace(t, src)
				}
			}}
			r.process(t, src)
			if next == "" {
				t.Fatal("the ledger was not asked after the encode")
			}
			if !exists(link) || sha256f(t, link) != sum {
				t.Errorf("link there = %v; the last copy of the original is gone", exists(link))
			}
			if sha256f(t, src) != next {
				t.Error("the new file was overwritten")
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
