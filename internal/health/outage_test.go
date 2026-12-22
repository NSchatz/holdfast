package health

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// Library storage that is away during a sweep (docs/design/health-sweep.md#storage-away). Where
// it is away is the engine's to say (engine.StorageAway); here it is a switch.

// outage is a library of three files whose storage a case takes away.
type outage struct {
	*Sweeper
	st     *store.SQLite
	dir    string
	paths  []string
	dec    *decodes
	rep    *reporter
	away   bool
	walks  int
	waits  []Live
	onWait func()
}

func newOutage(t *testing.T) *outage {
	t.Helper()
	dir, paths := library(t, 3)
	st := openLedger(t, filepath.Join(t.TempDir(), "jobs.db"))
	t.Cleanup(func() { _ = st.Close() })
	clk := &clock{t: time.Date(2026, 10, 1, 2, 0, 0, 0, time.Local)}
	o := &outage{st: st, dir: dir, paths: paths, dec: &decodes{corrupt: map[string]string{}}, rep: &reporter{}}
	o.Sweeper = sweeper(st, dir, o.dec, clk)
	o.Reporters = []Reporter{o.rep}
	read := o.Sources
	o.Sources = func(stop func() bool, offer func(string) bool) Missed {
		o.walks++
		return read(stop, offer)
	}
	o.Away = func(d string) (string, string) {
		if o.away && d == dir {
			return dir, "it is empty and was not before"
		}
		return "", ""
	}
	o.Wait = func(ctx context.Context, d time.Duration) bool {
		o.waits = append(o.waits, o.Live())
		if len(o.waits) > 10 {
			t.Error("the sweep is still waiting after 10 polls")
			return false
		}
		o.onWait()
		return clk.Wait(ctx, d)
	}
	return o
}

// finishesWithEveryFileOK runs the sweep, which waits once for its storage, and checks that it
// finished once with a clean result for every file and reported no damaged one.
func (o *outage) finishesWithEveryFileOK(t *testing.T) {
	t.Helper()
	if _, err := o.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	last, ok, err := o.st.LastFinishedHealthSweep(context.Background())
	if err != nil || !ok || last.Counts != (store.HealthCounts{OK: 3}) {
		t.Errorf("the finished sweep is %+v (there is one: %v, err=%v), want 3 ok", last, ok, err)
	}
	if len(o.rep.finished) != 1 || o.rep.checked[store.HealthOK] != 3 || len(o.rep.checked) != 1 {
		t.Errorf("reported %d finished sweeps and the results %v, want 1 and 3 ok", len(o.rep.finished), o.rep.checked)
	}
	if len(o.waits) == 0 || o.waits[0].State != StateWaiting {
		t.Errorf("the sweep did not wait for its storage: %+v", o.waits)
	}
}

// Each way a file on storage that is away shows itself: it is not recorded, the sweep waits,
// and the same sweep checks it when the storage is back.
func TestHealthSweep_AFileWhoseStorageIsAwayIsCheckedWhenItIsBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goes  int  // the storage goes away during the decode of this file
		fails bool // and the second file is still there and does not decode; otherwise it is gone
	}{
		{"gone before its check", 0, false},
		{"gone during its decode", 1, false},
		{"its decode fails", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOutage(t)
			second, aside := o.paths[1], filepath.Join(t.TempDir(), "aside")
			if tc.fails {
				o.dec.corrupt[second] = "Input/output error"
			}
			move := func(from, to string) {
				if tc.fails {
					return
				}
				if err := os.Rename(from, to); err != nil {
					t.Error(err)
				}
			}
			o.dec.each = func(p string) {
				if p == o.paths[tc.goes] && len(o.waits) == 0 {
					o.away = true
					move(second, aside)
				}
			}
			o.onWait = func() {
				if o.away {
					o.away = false
					move(aside, second)
					delete(o.dec.corrupt, second)
				}
			}
			var logs bytes.Buffer
			o.Log = slog.New(slog.NewTextHandler(&logs, nil))
			o.finishesWithEveryFileOK(t)
			if said := strings.Contains(logs.String(), "Input/output error") && strings.Contains(logs.String(), second); said != tc.fails {
				t.Errorf("a decode that failed on missing storage: %v; the log names it and the reason: %v\n%s", tc.fails, said, &logs)
			}
			decoded := map[string]int{}
			for _, p := range o.dec.got() {
				decoded[p]++
			}
			if decoded[o.paths[0]] != 1 || decoded[o.paths[2]] != 1 {
				t.Errorf("decodes %v: a file whose result was recorded was decoded again", decoded)
			}
		})
	}
}

// A long outage: the library is not walked again until the storage is back, and the live state
// says what is waited for.
func TestHealthSweep_WaitsForStorageWithoutWalkingTheLibrary(t *testing.T) {
	o := newOutage(t)
	read := o.Sources
	o.Sources = func(stop func() bool, offer func(string) bool) Missed {
		if o.away {
			o.walks++
			return Missed{Away: []string{o.dir}}
		}
		return read(stop, offer)
	}
	o.away = true
	o.onWait = func() { o.away = len(o.waits) < 5 }
	o.finishesWithEveryFileOK(t)
	if o.walks != 2 {
		t.Errorf("the library was walked %d times over one outage, want once during it and once after", o.walks)
	}
	for _, live := range o.waits {
		if !strings.Contains(live.Why, o.dir) || !strings.Contains(live.Why, "it is empty and was not before") ||
			!strings.Contains(live.Why, "restart holdfast") {
			t.Errorf("a waiting sweep says %+v, want where the storage is away and why", live)
		}
	}
}

// Storage that was away for part of the walk and is back by its end: what the walk missed is
// not known, so the library is read again before the sweep finishes, after one wait.
func TestHealthSweep_StorageBackBeforeTheEndIsReadAgain(t *testing.T) {
	o := newOutage(t)
	read := o.Sources
	o.Sources = func(stop func() bool, offer func(string) bool) Missed {
		if o.walks == 0 {
			o.walks++
			return Missed{Away: []string{o.dir}}
		}
		return read(stop, offer)
	}
	o.onWait = func() {}
	o.finishesWithEveryFileOK(t)
	if o.walks != 2 || len(o.waits) != 1 || o.waits[0].Why == "" {
		t.Errorf("%d walks and the waits %+v, want 2 and one that says why", o.walks, o.waits)
	}
}

// A finish that was interrupted while it copied the last results of an unread folder: what it
// copied is not a check of this sweep. A file that can be read again is decoded, and a result
// for a file nobody has any more goes.
func TestHealthSweep_AnInterruptedCopyIsNotACheck(t *testing.T) {
	ctx := context.Background()
	o := newOutage(t)
	o.onWait = func() {}
	if _, err := o.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	last, _, err := o.st.LastFinishedHealthSweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	later := o.Now().Add(48 * time.Hour)
	o.Now = func() time.Time { return later }
	half, err := o.st.StartHealthSweep(ctx, later)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append([]string{"/lib/deleted-since.mkv"}, o.paths...) {
		c, _, err := o.st.HealthCheckOf(ctx, last.ID, p)
		if err != nil {
			t.Fatal(err)
		}
		c.SweepID, c.Path, c.Result, c.CheckedAt = half.ID, p, store.HealthOK, last.StartedAt
		if err := o.st.RecordHealthCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	before := len(o.dec.got())
	sources := o.Sources
	o.Sources = func(stop func() bool, offer func(string) bool) Missed {
		if c, err := o.st.HealthCountsOf(ctx, half.ID); err != nil || c != (store.HealthCounts{}) {
			t.Errorf("the resumed sweep counts %+v before it has checked anything (%v)", c, err)
		}
		return sources(stop, offer)
	}
	if _, err := o.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(o.dec.got()) - before; n != 3 {
		t.Errorf("%d files decoded on resuming, want all 3", n)
	}
	if done, _, _ := o.st.LastFinishedHealthSweep(ctx); done.ID != half.ID || done.Counts != (store.HealthCounts{OK: 3}) {
		t.Errorf("the finished sweep is %+v, want sweep %d with 3 ok", done, half.ID)
	}
}

// A clock set back during a sweep does not make its checks look like results from before it.
func TestHealthSweep_AClockSetBackKeepsTheChecks(t *testing.T) {
	o := newOutage(t)
	o.onWait = func() {}
	start, asked := o.Now(), 0
	o.Now = func() time.Time {
		if asked++; asked > 2 { // whether one is due, and when it started
			return start.Add(-time.Hour)
		}
		return start
	}
	if _, err := o.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if last, _, _ := o.st.LastFinishedHealthSweep(context.Background()); last.Counts != (store.HealthCounts{OK: 3}) {
		t.Errorf("the sweep counted %+v, want 3 ok", last.Counts)
	}
}

// More results than one transaction copies are all kept, and only those of the unread folder.
func TestLedger_KeepsTheResultsOfAnUnreadFolderInBatches(t *testing.T) {
	ctx := context.Background()
	st := openLedger(t, filepath.Join(t.TempDir(), "jobs.db"))
	defer func() { _ = st.Close() }()
	t0 := time.Unix(1_790_000_000, 0)
	first, err := st.StartHealthSweep(ctx, t0)
	if err != nil {
		t.Fatal(err)
	}
	const n = 2001
	for i := range n {
		record(t, st, first.ID, fmt.Sprintf("/lib/unread/%d/a.mkv", i), store.HealthOK, "", t0)
	}
	record(t, st, first.ID, "/lib/read/a.mkv", store.HealthOK, "", t0)
	if err := st.FinishHealthSweep(ctx, first.ID, t0, store.HealthUnread{}); err != nil {
		t.Fatal(err)
	}
	second, err := st.StartHealthSweep(ctx, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	unread := store.HealthUnread{Why: func(dir string) (string, string) {
		if strings.HasPrefix(dir, "/lib/unread") {
			return "/lib/unread", "why"
		}
		return "", ""
	}}
	if err := st.FinishHealthSweep(ctx, second.ID, t0.Add(time.Hour), unread); err != nil {
		t.Fatal(err)
	}
	if last, _, _ := st.LastFinishedHealthSweep(ctx); last.Counts != (store.HealthCounts{OK: n, Unreadable: 1}) {
		t.Errorf("the sweep counts %+v, want %d kept and the folder", last.Counts, n)
	}
}

// A finish drops what an earlier one had copied by itself too, whoever calls it.
func TestLedger_AFinishDropsAnInterruptedCopy(t *testing.T) {
	ctx := context.Background()
	st := openLedger(t, filepath.Join(t.TempDir(), "jobs.db"))
	defer func() { _ = st.Close() }()
	t0 := time.Unix(1_790_000_000, 0)
	sw, err := st.StartHealthSweep(ctx, t0)
	if err != nil {
		t.Fatal(err)
	}
	record(t, st, sw.ID, "/lib/copied.mkv", store.HealthCorrupt, "old", t0.Add(-time.Hour))
	record(t, st, sw.ID, "/lib/checked.mkv", store.HealthOK, "", t0)
	if err := st.FinishHealthSweep(ctx, sw.ID, t0, store.HealthUnread{}); err != nil {
		t.Fatal(err)
	}
	if last, _, _ := st.LastFinishedHealthSweep(ctx); last.Counts != (store.HealthCounts{OK: 1}) {
		t.Errorf("the sweep counts %+v, want the one file it checked", last.Counts)
	}
}

// A folder's entry says that results in it were kept only where some were.
func TestLedger_AFolderSaysItsResultsAreKeptOnlyWhereSomeWere(t *testing.T) {
	ctx := context.Background()
	st := openLedger(t, filepath.Join(t.TempDir(), "jobs.db"))
	defer func() { _ = st.Close() }()
	t0 := time.Unix(1_790_000_000, 0)
	unread := store.HealthUnread{
		Dirs: map[string]string{"/lib/a": "x", "/lib/b": "y"},
		Why:  func(string) (string, string) { return "/lib/a", "x" },
	}
	for i, want := range []map[string]string{
		{"/lib/a": "this folder could not be read: x", "/lib/b": "this folder could not be read: y"},
		{"/lib/a": "this folder could not be read, so the last results in it are kept: x", "/lib/b": "this folder could not be read: y"},
		{"/lib/a": "this folder could not be read, so the last results in it are kept: x", "/lib/b": "this folder could not be read: y"},
	} {
		at := t0.Add(time.Duration(i) * time.Hour)
		sw, err := st.StartHealthSweep(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			record(t, st, sw.ID, "/lib/a/sub/a.mkv", store.HealthOK, "", at)
		}
		if err := st.FinishHealthSweep(ctx, sw.ID, at, unread); err != nil {
			t.Fatal(err)
		}
		problems, err := st.HealthProblems(ctx, sw.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, p := range problems {
			got[p.Path] = p.Reason
		}
		if !maps.Equal(got, want) {
			t.Errorf("sweep %d reports %v, want %v", i+1, got, want)
		}
	}
}
