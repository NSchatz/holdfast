package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/store"
)

// BenchmarkLedgerSurvey is what `serve`'s listener waits for on account of the ledger survey.
//
//   - survey: the whole survey, on the write handle. `run` pays it before its scan, and
//     `serve` paid it before its listener opened.
//   - pin: fixing the view the survey then reads behind the listener. It is all `serve` waits
//     for now.
//
// It is not a gate, for the reason internal/store's BenchmarkSnapshot_AtLedgerScale gives.
func BenchmarkLedgerSurvey(b *testing.B) {
	for _, rows := range []int{10_000, 100_000} {
		cfg := config.Config{LibraryRoots: []string{"/lib/0", "/lib/1", "/lib/2"}, Encoder: "cpu", CRF: 22, Preset: "slow"}
		dbPath := seedSurveyLedger(b, cfg, rows)
		st, err := store.Open(dbPath)
		if err != nil {
			b.Fatalf("store.Open: %v", err)
		}
		b.Cleanup(func() { _ = st.Close() })

		b.Run(fmt.Sprintf("survey/rows=%d", rows), func(b *testing.B) {
			for range b.N {
				got, err := decisionInputsReport(context.Background(), st, &cfg)
				if err != nil || got.Matching != int64(rows) {
					b.Fatalf("surveyed %+v (%v), want %d matching", got, err, rows)
				}
			}
		})
		b.Run(fmt.Sprintf("pin/rows=%d", rows), func(b *testing.B) {
			for range b.N {
				pinned, err := store.PinLedger(dbPath)
				if err != nil {
					b.Fatalf("PinLedger: %v", err)
				}
				b.StopTimer()
				_ = pinned.Close()
				b.StartTimer()
			}
		})
	}
}

// seedSurveyLedger writes n terminal rows straight into the database, each recording what cfg
// resolves for its path and the figures a real terminal row carries beside that.
func seedSurveyLedger(b *testing.B, cfg config.Config, n int) string {
	b.Helper()
	dbPath := filepath.Join(b.TempDir(), "jobs.db")
	st, err := store.Open(dbPath)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	if err := st.Close(); err != nil {
		b.Fatalf("close: %v", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.Begin()
	if err != nil {
		b.Fatalf("begin: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO jobs (path, fingerprint, status, updated_at, reason, library_root,
		decision_inputs, source_codec, source_width, source_height, source_bytes, output_bytes, encode_ms,
		vmaf_mean, vmaf_min, vmaf_model, encoder)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'h264', 1920, 1080, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		b.Fatalf("prepare: %v", err)
	}
	inputs := engine.DecisionInputsPerPath(cfg)
	for i := range n {
		root := fmt.Sprintf("/lib/%d", i%3)
		path := fmt.Sprintf("%s/Series %04d/Season 01/episode %09d.mkv", root, i%1000, i)
		in, _, _ := inputs(path, nil)
		status, reason := store.Done, any(nil)
		out, ms, vmaf, model, enc := any(1_100_000_000+i), any(600_000+i), any(95.5), any("version=vmaf_v0.6.1"), any("cpu")
		if i%4 == 0 {
			status, reason = store.Skipped, engine.SkipLowBitrate
			out, ms, vmaf, model, enc = nil, nil, nil, nil, nil
		}
		if _, err := stmt.Exec(path, fmt.Sprintf("%d:%d", 3_000_000_000+i, 1_700_000_000+i), string(status),
			1_700_000_000+i, reason, root, in.Encode(), 3_000_000_000+i, out, ms, vmaf, vmaf, model, enc); err != nil {
			b.Fatalf("seed row %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit: %v", err)
	}
	return dbPath
}
