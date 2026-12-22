package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestPinLedger_ReadsTheLedgerAsItStoodAndHoldsNoWriterUp: a row re-opened between the pin and
// the pinned view's first query is counted as it was, and the write that re-opened it went
// through while the view was held.
func TestPinLedger_ReadsTheLedgerAsItStoodAndHoldsNoWriterUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	bulkTerminalRows(t, s, 3, sameConfig)

	pinned, err := PinLedger(path)
	if err != nil {
		t.Fatalf("PinLedger: %v", err)
	}
	defer func() { _ = pinned.Close() }()
	if _, err := s.db.Exec(`UPDATE jobs SET status = ?`, string(Probing)); err != nil {
		t.Fatalf("a write while the view is held: %v", err)
	}

	if got, err := s.SurveyDecisionInputs(ctx, everyPath(sameConfig)); err != nil || got != (DecisionInputsSurvey{}) {
		t.Fatalf("the live ledger surveys as %+v (%v), want no terminal row", got, err)
	}
	got, err := pinned.SurveyDecisionInputs(ctx, everyPath(sameConfig))
	if want := (DecisionInputsSurvey{Matching: 3}); err != nil || got != want {
		t.Errorf("the pinned view surveys as %+v (%v), want %+v: it moved with the ledger", got, err, want)
	}
}

// TestPinLedger_RefusesALedgerWhereAReaderBlocksAWriter: outside WAL mode a held read
// transaction keeps every commit out of the file, so there is no view to be had.
func TestPinLedger_RefusesALedgerWhereAReaderBlocksAWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`PRAGMA journal_mode = DELETE`); err != nil {
		t.Fatal(err)
	}

	pinned, err := PinLedger(path)
	if err == nil {
		_ = pinned.Close()
		t.Fatal("a ledger under a rollback journal was pinned")
	}
	if !strings.Contains(err.Error(), "delete") {
		t.Errorf("the refusal does not name the journal mode: %v", err)
	}
}
