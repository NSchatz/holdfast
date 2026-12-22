package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/health"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/schedule"
	"github.com/NSchatz/holdfast/internal/startup"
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

// A folder nobody can list any more, on storage that is there: the sweeps go on, and the last
// results for what is in it stay in each of them, under the folder's own entry, until a sweep
// reads it again.
func TestServeHealthSweep_AFolderThatCannotBeListedKeepsItsLastResults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a mode-000 directory still opens")
	}
	lib := t.TempDir()
	locked := filepath.Join(lib, "locked")
	inside := []string{filepath.Join(locked, "a.mkv"), filepath.Join(locked, "sub", "b.mkv")}
	beside := []string{filepath.Join(lib, "c.mkv"), filepath.Join(lib, "d.mkv")}
	for _, p := range append(append([]string{}, inside...), beside...) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("synthetic"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cfg := &config.Config{LibraryRoots: []string{lib}, VideoExts: []string{"mkv"}, HealthSweepIntervalHours: 24}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(*cfg, probe.New("no-ffmpeg-is-run", "no-ffprobe-is-run"), nil, st, discardLog())
	eng.SetCoverage([]string{lib, locked, filepath.Join(locked, "sub")}, nil)
	sw := newHealthSweep(cfg, eng, st, func() bool { return false },
		schedule.New(schedule.Window{}, 0, nil, discardLog()), nil, discardLog())
	sw.Decoder = soundFiles{}
	now := time.Unix(1_790_000_000, 0)
	sw.Now = func() time.Time { return now }
	sw.Wait = func(context.Context, time.Duration) bool {
		t.Errorf("the sweep waits: %+v", sw.Live())
		return false
	}
	sweep := func() store.HealthSweep {
		t.Helper()
		now = now.Add(25 * time.Hour)
		if _, err := sw.RunDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		last, _, err := st.LastFinishedHealthSweep(context.Background())
		if err != nil || !last.FinishedAt.Equal(now) {
			t.Fatalf("the last finished sweep is %+v, err=%v; want one that finished at %s", last, err, now)
		}
		return last
	}
	if first := sweep(); first.Counts != (store.HealthCounts{OK: 4}) {
		t.Fatalf("the first sweep counted %+v, want 4 ok", first.Counts)
	}
	checked := now

	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(beside[1]); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		last := sweep()
		if last.Counts != (store.HealthCounts{OK: 3, Unreadable: 1}) {
			t.Errorf("sweep %d counted %+v, want the 2 kept results, the 1 file still beside them and the folder", i, last.Counts)
		}
		for _, p := range inside {
			if c, ok, _ := st.HealthCheckOf(context.Background(), last.ID, p); !ok || !c.CheckedAt.Equal(checked) {
				t.Errorf("sweep %d has %+v (%v) for %s, want the result of %s", i, c, ok, p, checked)
			}
		}
		problems, err := st.HealthProblems(context.Background(), last.ID, 0)
		if err != nil || len(problems) != 1 || problems[0].Path != locked || !strings.Contains(problems[0].Reason, "permission denied") {
			t.Errorf("sweep %d reports %+v, err=%v; want one problem, the folder and why", i, problems, err)
		}
		if _, ok, _ := st.HealthCheckOf(context.Background(), last.ID, beside[1]); ok {
			t.Errorf("sweep %d still has a result for a file deleted from a folder it read", i)
		}
	}

	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	last := sweep()
	if c, _, _ := st.HealthCheckOf(context.Background(), last.ID, inside[0]); last.Counts != (store.HealthCounts{OK: 3}) || !c.CheckedAt.Equal(now) {
		t.Errorf("after the folder can be read again: %+v and %+v, want 3 ok checked now", last.Counts, c)
	}
}

// The same across restarts, where the startup walk itself cannot read the folder: it is one
// entry however many folders are in it and however many sweeps go by, and its results stay
// also once it is repaired, until a start that reads it.
func TestServeHealthSweep_AFolderUnreadableAtTheStartKeepsItsLastResults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a mode-000 directory still opens")
	}
	const films = 20
	lib := t.TempDir()
	movies := filepath.Join(lib, "Movies")
	paths := []string{filepath.Join(lib, "beside.mkv")}
	for i := range films {
		paths = append(paths, filepath.Join(movies, "film"+strconv.Itoa(i), "a.mkv"))
	}
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("synthetic"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mode := func(dir string, m os.FileMode) {
		t.Helper()
		if err := os.Chmod(dir, m); err != nil {
			t.Fatal(err)
		}
	}
	first := filepath.Join(movies, "film0")
	t.Cleanup(func() { _ = os.Chmod(movies, 0o755); _ = os.Chmod(first, 0o755) })
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cfg := &config.Config{LibraryRoots: []string{lib}, VideoExts: []string{"mkv"}, HealthSweepIntervalHours: 24}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_790_000_000, 0)
	start := func() *health.Sweeper {
		t.Helper()
		eng := engine.New(*cfg, probe.New("no-ffmpeg-is-run", "no-ffprobe-is-run"), nil, st, discardLog())
		walk := startup.Run(startup.Check{Roots: cfg.LibraryRoots, StateDir: t.TempDir(),
			IsMediaFile: func(string) bool { return true }, Excluded: cfg.DirectoryExcluded(),
			Platform: startup.System(func(string) (string, error) { return "ext4", nil }, nil)})
		if !walk.Start {
			t.Fatalf("the start was refused: %+v", walk.Causes)
		}
		eng.SetWalk(walk)
		sw := newHealthSweep(cfg, eng, st, func() bool { return false },
			schedule.New(schedule.Window{}, 0, nil, discardLog()), nil, discardLog())
		sw.Decoder = soundFiles{}
		sw.Now = func() time.Time { return now }
		sw.Wait = func(context.Context, time.Duration) bool {
			t.Errorf("the sweep waits: %+v", sw.Live())
			return false
		}
		return sw
	}
	expect := func(sw *health.Sweeper, when, folder, reason string) {
		t.Helper()
		now = now.Add(25 * time.Hour)
		if _, err := sw.RunDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		last, _, _ := st.LastFinishedHealthSweep(context.Background())
		problems, err := st.HealthProblems(context.Background(), last.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		want := store.HealthCounts{OK: films + 1}
		if folder != "" {
			want.Unreadable = 1
		}
		if last.Counts != want || !last.FinishedAt.Equal(now) || int64(len(problems)) != want.Unreadable {
			t.Errorf("%s: %+v with the problems %+v, want %+v", when, last, problems, want)
		}
		if folder != "" && (len(problems) == 0 || problems[0].Path != folder || !strings.Contains(problems[0].Reason, reason)) {
			t.Errorf("%s: the problems are %+v, want %s: %s", when, problems, folder, reason)
		}
	}
	sw := start()
	expect(sw, "at first", "", "")
	mode(first, 0)
	expect(sw, "one folder locked", first, "permission denied")
	mode(first, 0o755)
	mode(movies, 0)
	expect(sw, "then the folder above it", movies, "permission denied")
	sw = start()
	expect(sw, "after a restart", movies, "permission denied")
	expect(sw, "one sweep later", movies, "permission denied")
	mode(movies, 0o755)
	expect(sw, "repaired", movies, "restart holdfast")
	expect(sw, "still repaired", movies, "restart holdfast")
	expect(start(), "after another restart", "", "")
}
