// Package enginetest is internal/metrics's tests that need the real engine. It holds tests
// only. They live apart from internal/metrics so that package's own tests do not import the
// engine, and a change to the engine does not run all of them.
package enginetest

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/metrics"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// Retention seen through the metrics that already exist (LEDGER-5), over a real scan. The
// criteria are stated in internal/metrics/growth_test.go.

func openStore(t *testing.T) *store.SQLite {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("/metrics status %d", rec.Code)
	}
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

var metricNameRe = regexp.MustCompile(`(?m)^# TYPE (holdfast_[a-z_0-9]+) `)

func publishedMetricNames(t *testing.T, m *metrics.Metrics) []string {
	t.Helper()
	var names []string
	for _, hit := range metricNameRe.FindAllStringSubmatch(scrape(t, m), -1) {
		names = append(names, hit[1])
	}
	sort.Strings(names)
	return names
}

// queueDepth reads holdfast_queue_depth{state="..."} out of a scrape. It parses the
// exposition text rather than reaching into the collector, because the criterion is about
// what a SCRAPE reports - which is the only thing an operator's Prometheus ever sees.
func queueDepth(t *testing.T, body, state string) int {
	t.Helper()
	want := `holdfast_queue_depth{state="` + state + `"} `
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, want) {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, want)), 64)
			if err != nil {
				t.Fatalf("holdfast_queue_depth{state=%q} is not a number: %q", state, line)
			}
			return int(v)
		}
	}
	return 0 // absent means no row in that state, which the gauge reports by omission
}

// seedSkipped writes terminal rows for files UNDER root that are not there. root is the
// library the scan below lists, so these are the rows a churning library leaves behind -
// history for files it has finished with, and the rows a retention exists to bound.
func seedSkipped(t *testing.T, st *store.SQLite, root string, from, to int) {
	t.Helper()
	ctx := context.Background()
	for i := from; i < to; i++ {
		p := filepath.Join(root, "history"+strconv.Itoa(i)+".mkv")
		ok, err := st.Claim(ctx, p, "fp", "w0", 3, store.DecisionInputs{})
		if err != nil || !ok {
			t.Fatalf("seed claim %s: ok=%v err=%v", p, ok, err)
		}
		if err := st.Finish(ctx, p, "fp", store.Skipped, &store.Outcome{Reason: engine.SkipLowBitrate}, 3); err != nil {
			t.Fatalf("seed finish %s: %v", p, err)
		}
	}
}

// scanWithRetention runs one real engine scan over root with the given retention. root is
// EMPTY because the criterion is about the LEDGER, not about encoding: the scan is here
// only because it is what triggers the retention pass. It is the SAME directory the rows
// were seeded under, which is what makes them prunable - the pass lists it and the files
// are not there.
func scanWithRetention(t *testing.T, st store.Store, root string, rows int) {
	t.Helper()
	cfg := config.Config{
		LibraryRoots:         []string{root},
		VideoExts:            []string{"mkv"},
		Encoder:              "cpu",
		MaxFailures:          3,
		HistoryRetentionRows: rows,
	}
	eng := engine.New(cfg, probe.New("ffmpeg", "ffprobe"), nil, st,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
}

// --- criterion 4 ------------------------------------------------------------------------

func TestGrowth_WithRetentionDisabledEveryRowIsKeptAndTheGaugeShowsTheTableGrowing(t *testing.T) {
	st := openStore(t)
	m := metrics.New(st, nil)
	root := t.TempDir()

	// The shipped default: history_retention_rows unset, which resolves to 0.
	var cfg config.Config
	if cfg.RetentionEnabled() {
		t.Fatal("the zero-value configuration enables retention; the shipped default must be disabled")
	}

	seedSkipped(t, st, root, 0, 40)
	scanWithRetention(t, st, root, cfg.HistoryRetentionRows)
	if got := queueDepth(t, scrape(t, m), "skipped"); got != 40 {
		t.Fatalf("holdfast_queue_depth{state=\"skipped\"} reads %d after 40 rows and a scan with retention disabled", got)
	}

	// The table GROWS, and the gauge grows with it. No new metric, no new wiring: the
	// figure is read from the store on every scrape.
	seedSkipped(t, st, root, 40, 140)
	scanWithRetention(t, st, root, cfg.HistoryRetentionRows)
	body := scrape(t, m)
	if got := queueDepth(t, body, "skipped"); got != 140 {
		t.Fatalf("holdfast_queue_depth{state=\"skipped\"} reads %d after the table grew to 140", got)
	}

	seedSkipped(t, st, root, 140, 400)
	scanWithRetention(t, st, root, cfg.HistoryRetentionRows)
	if got := queueDepth(t, scrape(t, m), "skipped"); got != 400 {
		t.Fatalf("holdfast_queue_depth{state=\"skipped\"} reads %d after the table grew to 400", got)
	}
}

// The anti-vacuity half: the gauge is not simply counting up regardless. Enable retention
// on the identical fixture and the same scrape reports the bounded table - which is what
// makes the reading above a measurement of the ledger rather than of the seeding loop.
func TestGrowth_TheGaugeFollowsTheTableDownWhenRetentionIsEnabled(t *testing.T) {
	st := openStore(t)
	m := metrics.New(st, nil)
	root := t.TempDir()

	seedSkipped(t, st, root, 0, 400)
	if got := queueDepth(t, scrape(t, m), "skipped"); got != 400 {
		t.Fatalf("holdfast_queue_depth{state=\"skipped\"} reads %d before the prune, want 400", got)
	}
	// An empty folder would prove nothing about the files missing from it.
	if err := os.WriteFile(filepath.Join(root, "kept.nfo"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	scanWithRetention(t, st, root, 25)
	if got := queueDepth(t, scrape(t, m), "skipped"); got != 25 {
		t.Fatalf("holdfast_queue_depth{state=\"skipped\"} reads %d after a scan with history_retention_rows: 25; "+
			"if this is still 400 the reading above cannot fail and proves nothing", got)
	}
}

func TestGrowth_ARetentionPassPublishesNoNewMetricOfItsOwn(t *testing.T) {
	// Criterion 4 is met THROUGH the metrics that exist. A prune that added its own
	// counter would be a new name to freeze at the first tag for no gain, and the spec
	// puts adding one out of scope.
	st := openStore(t)
	m := metrics.New(st, nil)
	root := t.TempDir()
	seedSkipped(t, st, root, 0, 50)
	before := publishedMetricNames(t, m)

	scanWithRetention(t, st, root, 5)
	after := publishedMetricNames(t, m)
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Errorf("a retention pass changed the published metric set from\n  %v\nto\n  %v", before, after)
	}
}
