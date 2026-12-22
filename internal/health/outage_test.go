package health

import (
	"bytes"
	"context"
	"log/slog"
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
