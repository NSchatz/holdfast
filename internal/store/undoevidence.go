package store

import (
	"context"
	"database/sql"
	"fmt"
)

// UndoEvidence is what the ledger says about the originals in the retention areas, all of it as
// of ONE moment. That is the point of it: an engine claims a file's row before it links the
// original and finishes the row only after it has recorded the retention, so in one snapshot an
// original with neither a record nor a row at work is not one a job of this ledger is between
// its swap and its record with. Two separate reads could fall either side of that record.
type UndoEvidence struct {
	// Retained is every retention record, the restored ones included (RestoredAt).
	Retained []Retained
	// Jobs is every job row at a path that is one of the stems asked about plus an extension.
	Jobs []UndoJob
	// Unclear is every swap whose outcome could not be established, the ones an operator has
	// settled since included. Settling one deletes its job row, so nothing in Jobs tells of it.
	Unclear []UnclearSwap
}

// UnclearSwap is the part of a swap incident that says which source it was about, and what an
// operator decided: "" while it is still parked.
type UnclearSwap struct {
	SourcePath        string
	SourceFingerprint string
	Resolution        Determination
}

// UndoJob is the part of a job row that says whether it is about a given original.
type UndoJob struct {
	Path        string
	Fingerprint string
	Status      Status
	Reason      string // "" for a row that has none
	SourceBytes *int64
}

// UndoEvidence reads the retention records, the unclear swaps, and the job rows at each stem: a
// path without its extension. It reads in one transaction and writes nothing.
func (s *SQLite) UndoEvidence(ctx context.Context, stems []string) (UndoEvidence, error) {
	var ev UndoEvidence
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ev, fmt.Errorf("store: undo evidence begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // it only read

	rows, err := tx.QueryContext(ctx, `SELECT `+retainedColumns+` FROM retained_originals ORDER BY source_path ASC`)
	if err != nil {
		return ev, fmt.Errorf("store: undo evidence: %w", err)
	}
	if err := eachRow(rows, func() error {
		r, err := scanRetained(rows)
		ev.Retained = append(ev.Retained, r)
		return err
	}); err != nil {
		return UndoEvidence{}, fmt.Errorf("store: undo evidence retentions: %w", err)
	}

	for _, stem := range stems {
		// Every path that begins with "<stem>.": '/' is the byte after '.', so the range is
		// exact, and it is a lookup on the primary key where a LIKE would read the whole table.
		rows, err := tx.QueryContext(ctx,
			`SELECT path, fingerprint, status, COALESCE(reason, ''), source_bytes FROM jobs WHERE path >= ? AND path < ?`,
			stem+".", stem+"/")
		if err != nil {
			return UndoEvidence{}, fmt.Errorf("store: undo evidence: %w", err)
		}
		if err := eachRow(rows, func() error {
			var j UndoJob
			err := rows.Scan(&j.Path, &j.Fingerprint, &j.Status, &j.Reason, &j.SourceBytes)
			ev.Jobs = append(ev.Jobs, j)
			return err
		}); err != nil {
			return UndoEvidence{}, fmt.Errorf("store: undo evidence jobs: %w", err)
		}
	}

	rows, err = tx.QueryContext(ctx,
		`SELECT source_path, source_fingerprint, COALESCE(resolution, '') FROM swap_incidents WHERE outcome = ? ORDER BY id ASC`,
		string(Indeterminate))
	if err != nil {
		return UndoEvidence{}, fmt.Errorf("store: undo evidence: %w", err)
	}
	if err := eachRow(rows, func() error {
		var u UnclearSwap
		err := rows.Scan(&u.SourcePath, &u.SourceFingerprint, &u.Resolution)
		ev.Unclear = append(ev.Unclear, u)
		return err
	}); err != nil {
		return UndoEvidence{}, fmt.Errorf("store: undo evidence swaps: %w", err)
	}
	return ev, nil
}

// eachRow calls scan for every row and closes rows. An iteration that ended early is an error.
func eachRow(rows *sql.Rows, scan func() error) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(); err != nil {
			return err
		}
	}
	return rows.Err()
}
