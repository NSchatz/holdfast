package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

// BenchmarkFiguresAtExpiry is what the request that finds the whole-ledger figures expired
// pays, over a 100k-row ledger read through the read-only door `serve` uses.
//
//   - waited: the figures are at their maximum age, so the request reads them itself. This
//     is also what EVERY expiry cost before the refresh moved behind the request.
//   - served: the figures are one interval old. next-ms/op is a /api/queue sent straight
//     after it, which shares the one reporting connection with the refresh then running.
//   - cached: the figures are current. The floor the other two are read against.
//
// It is not a gate, for the reason internal/store's BenchmarkSnapshot_AtLedgerScale gives.
func BenchmarkFiguresAtExpiry(b *testing.B) {
	path := seedFigureLedger(b, 100_000)
	reads, err := store.OpenReadOnly(path)
	if err != nil {
		b.Fatalf("OpenReadOnly: %v", err)
	}
	b.Cleanup(func() { _ = reads.Close() })
	ctrl := NewController(context.Background(), nil, discard())
	hub := NewHub(reads, ctrl, discard())
	clock := &testClock{at: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	hub.now = clock.now
	srv := New(context.Background(), config.Config{LibraryRoots: []string{b.TempDir()}}, secret.Value{}, secret.Value{},
		reads, ctrl, hub, nil, discard())
	b.Cleanup(srv.Wait)

	get := func(path string) time.Duration {
		rec := httptest.NewRecorder()
		start := time.Now()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		took := time.Since(start)
		if rec.Code != http.StatusOK {
			b.Fatalf("GET %s = %d", path, rec.Code)
		}
		return took
	}
	idle := func() {
		for _, s := range []*figureSchedule{&hub.figures.schedule, &hub.rootFigures.schedule} {
			hub.refresher.mu.Lock()
			running := s.inflight
			hub.refresher.mu.Unlock()
			if running != nil {
				<-running
			}
		}
	}
	get("/api/summary")

	for _, c := range []struct {
		name string
		age  time.Duration
	}{
		{"waited", ledgerFigureMaxAge},
		{"served", ledgerFigureInterval},
		{"cached", 0},
	} {
		b.Run(c.name, func(b *testing.B) {
			var next, worst time.Duration
			for range b.N {
				b.StopTimer()
				idle()
				clock.advance(c.age)
				b.StartTimer()
				worst = max(worst, get("/api/summary"))
				b.StopTimer()
				next += get("/api/queue")
				b.StartTimer()
			}
			b.StopTimer()
			idle()
			b.ReportMetric(float64(worst.Microseconds())/1000, "worst-ms")
			b.ReportMetric(float64(next.Microseconds())/1000/float64(b.N), "next-ms/op")
		})
	}
}

// seedFigureLedger writes a ledger of n rows straight into the database, for the reason
// internal/store's seedLedger gives: only what the reads find is being measured.
func seedFigureLedger(b *testing.B, n int) string {
	b.Helper()
	path := filepath.Join(b.TempDir(), "jobs.db")
	st, err := store.Open(path)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	if err := st.Close(); err != nil {
		b.Fatalf("close: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.Begin()
	if err != nil {
		b.Fatalf("begin: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO jobs (path, fingerprint, status, updated_at, reason, library_root,
		source_bytes, output_bytes, encode_ms, vmaf_mean, vmaf_min) VALUES (?, 'size:mtime', ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		b.Fatalf("prepare: %v", err)
	}
	for i := range n {
		status, reason, out, ms, vmaf := store.Done, any(nil), any(1_100_000_000+i), any(600_000+i), any(95.5)
		switch {
		case i%20 == 0:
			status = store.Pending
		case i%20 < 5:
			status, reason = store.Skipped, "low-bitrate"
		case i%20 < 9:
			status = store.WouldTranscode
		}
		if status != store.Done {
			out, ms, vmaf = nil, nil, nil
		}
		if _, err := stmt.Exec(fmt.Sprintf("/lib/%d/%06d/file%09d.mkv", i%3, i%1000, i), string(status), 1_700_000_000+i,
			reason, fmt.Sprintf("/lib/%d", i%3), 3_000_000_000+i, out, ms, vmaf, vmaf); err != nil {
			b.Fatalf("seed row %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit: %v", err)
	}
	return path
}
