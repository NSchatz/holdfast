package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/schedule"
	"github.com/NSchatz/holdfast/internal/store"
)

type soundFiles struct{}

func (soundFiles) Decode(context.Context, string) (bool, string, error) { return true, "", nil }

// A sweep that falls due while a library root is away, wired as the daemon wires it. The
// outage is the one a test can make without mounting: the root lists nothing and did before.
// The last full results stay, in the report and in the ledger, until a sweep that saw the
// storage takes their place.
func TestServeHealthSweep_AnOutageDoesNotReplaceTheLastFullResults(t *testing.T) {
	there, away := t.TempDir(), t.TempDir()
	onBoth := []string{filepath.Join(there, "a.mkv"), filepath.Join(away, "b.mkv")}
	for _, p := range onBoth {
		if err := os.WriteFile(p, []byte("synthetic"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cfg := &config.Config{LibraryRoots: []string{there, away}, VideoExts: []string{"mkv"}, HealthSweepIntervalHours: 24}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(*cfg, probe.New("no-ffmpeg-is-run", "no-ffprobe-is-run"), nil, st, discardLog())
	sw := newHealthSweep(cfg, eng, st, func() bool { return false },
		schedule.New(schedule.Window{}, 0, nil, discardLog()), nil, discardLog())
	sw.Decoder = soundFiles{}
	now := time.Now()
	sw.Now = func() time.Time { return now }

	if _, err := sw.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	full, _, err := st.LastFinishedHealthSweep(context.Background())
	if err != nil || full.Counts.OK != 2 {
		t.Fatalf("the sweep before the outage counted %+v, err=%v; want 2 ok", full.Counts, err)
	}

	aside := filepath.Join(t.TempDir(), "b.mkv")
	if err := os.Rename(onBoth[1], aside); err != nil {
		t.Fatal(err)
	}
	// Two intervals pass: the second sweep is the one that used to drop the full results.
	for range 2 {
		now = now.Add(25 * time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		sw.Wait = func(context.Context, time.Duration) bool {
			if live := sw.Live(); live.State != "waiting" || !strings.Contains(live.Why, away) {
				t.Errorf("while %s is away the sweep says %+v", away, live)
			}
			cancel()
			return false
		}
		if _, err := sw.RunDue(ctx); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		cancel()
	}
	if last, _, _ := st.LastFinishedHealthSweep(context.Background()); last.ID != full.ID {
		t.Errorf("sweep %d, taken during the outage, replaced the full one with %+v", last.ID, last.Counts)
	}
	for _, p := range onBoth {
		if _, ok, _ := st.HealthCheckOf(context.Background(), full.ID, p); !ok {
			t.Errorf("the last full result for %s was deleted", p)
		}
	}
	if part, _, _ := st.LatestHealthSweep(context.Background()); part.ID != full.ID {
		if _, ok, _ := st.HealthCheckOf(context.Background(), part.ID, onBoth[0]); !ok {
			t.Error("the sweep under way has no result for the root that is there")
		}
	}

	// The storage returns while the sweep waits: that same sweep finishes, over everything.
	sw.Wait = func(context.Context, time.Duration) bool {
		if err := os.Rename(aside, onBoth[1]); err != nil {
			t.Error(err)
			return false
		}
		return true
	}
	if _, err := sw.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	last, _, err := st.LastFinishedHealthSweep(context.Background())
	if err != nil || last.ID == full.ID || last.Counts.OK != 2 {
		t.Errorf("after the outage the last sweep is %d with %+v, err=%v; want a new one with 2 ok", last.ID, last.Counts, err)
	}
}
