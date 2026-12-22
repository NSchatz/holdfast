package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PinnedLedger is a read-only view of the ledger as it stood when PinLedger returned. Every
// later write, by this process or another, is invisible to it, and it holds none of them up.
type PinnedLedger struct {
	db *sql.DB
	tx *sql.Tx
}

// PinLedger opens a read-only handle of its own on the ledger at path and starts one read
// transaction on it. Close it when the reading is done.
//
// The view is fixed HERE and not at the caller's first query, and that takes a read: a
// transaction SQLite begins with a plain BEGIN takes its snapshot at its first read.
//
// It refuses a ledger that is not in WAL mode. Only there does a reader not block a writer:
// under a rollback journal this transaction would hold the engine's writes out of the file
// for as long as it was open.
func PinLedger(path string) (*PinnedLedger, error) {
	ro, err := OpenReadOnly(path)
	if err != nil {
		return nil, err
	}
	p := &PinnedLedger{db: ro.db}
	if err := p.pin(); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("store: pin %q: %w", path, err)
	}
	return p, nil
}

func (p *PinnedLedger) pin() error {
	var mode string
	if err := p.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("the journal mode is %q, and only under wal does a reader not block a writer", mode)
	}
	tx, err := p.db.Begin()
	if err != nil {
		return err
	}
	p.tx = tx
	var one int
	if err := tx.QueryRow(`SELECT 1 FROM jobs LIMIT 1`).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// SurveyDecisionInputs is Store.SurveyDecisionInputs over the pinned view.
func (p *PinnedLedger) SurveyDecisionInputs(ctx context.Context, current InputsForPath) (DecisionInputsSurvey, error) {
	return surveyDecisionInputs(ctx, p.tx, current)
}

// Close ends the view and closes its handle.
func (p *PinnedLedger) Close() error {
	if p.tx != nil {
		_ = p.tx.Rollback()
	}
	return p.db.Close()
}
