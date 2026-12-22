package store

import (
	"context"
	"database/sql"
	"fmt"
)

// SurveyLedgerDecisionInputs answers "what was this ledger decided under" for a ledger ON
// DISK, without opening it the daemon's way and without needing it to share this build's
// schema. It is what `validate` reads through.
//
// Two properties have to hold at once, and neither may be traded for the other.
//
// It must NOT MIGRATE. A validate that upgraded an operator's store as a side effect of
// describing it would stamp a version the holdfast still running against that file then
// refuses to open (see OpenReadOnly). So the handle is mode=ro: SQLite itself refuses
// every write, and nothing is created where there is nothing to read.
//
// And it must ANSWER for the one ledger the question matters most about: the one the
// PREVIOUS build wrote. Every terminal row in such a file records no decision inputs, so
// the first scan after the upgrade re-opens the whole terminal set - which is precisely
// the population an operator running `validate` on upgrade day needs the figures for. A
// read that refused it would report nothing exactly where the report is load-bearing.
//
// Those reconcile because the counts do not need the column. A jobs table WITHOUT
// decision_inputs is by construction a ledger in which no row records any, so "0 moved, N
// recording none" is a statement the rows alone support; only the unrooted annotation beside
// them needs a path, and the jobs table always has one. The read therefore turns on
// the COLUMNS IT NEEDS rather than on the version stamp, which also means a later schema
// that keeps the column keeps working here.
//
// current resolves the configuration in force for ONE ROW'S OWN PATH, and this read takes
// the same one the daemon's survey does. `validate` and a run answering the same question
// differently is the surface half of the defect the per-path rule exists to close, one
// layer up: the scan would re-open a file the operator had just been told was still
// matching.
//
// A ledger from the FUTURE is still a refusal, the same one both doors give: a shape this
// build cannot see all of is one whose rows it must not describe.
func SurveyLedgerDecisionInputs(ctx context.Context, path string, current InputsForPath) (DecisionInputsSurvey, error) {
	var out DecisionInputsSurvey
	db, err := openReadOnlyDB(path)
	if err != nil {
		return out, err
	}
	defer func() { _ = db.Close() }()

	have, err := readSchemaVersion(ctx, db)
	if err != nil {
		return out, err
	}
	if want := schemaVersion(); have > want {
		return out, errSchemaFromTheFuture(have, want)
	}

	cols, err := jobsColumns(ctx, db)
	if err != nil {
		return out, err
	}
	if !cols["status"] || !cols["path"] {
		return out, fmt.Errorf("store: survey %q: it holds no jobs table to read", path)
	}
	where, args := surveyedRows(cols["reason"])

	// The column selected: the real one where the schema has it, a literal NULL where it
	// does not. That absence is the answer rather than an obstacle to it - every terminal
	// row in such a file was written by a build that recorded nothing, which is exactly what
	// a NULL decodes to - and routing both shapes through one classifier is what stops the
	// older ledger being described by a rule the newer one is not. It is also why the unrooted
	// annotation reaches the rows that need it most: they are all in this file.
	column := "decision_inputs"
	if !cols[column] {
		column = "NULL"
	}
	// The source height on the same terms: a ledger older than the column stored no height
	// for any row, which is exactly what a NULL decodes to, so its rows on a root that bands
	// its files are counted as the upper bound they are rather than refused.
	height := "source_height"
	if !cols[height] {
		height = "NULL"
	}

	rows, err := db.QueryContext(ctx,
		`SELECT path, `+column+`, `+height+` FROM jobs WHERE `+where, args...)
	if err != nil {
		return out, fmt.Errorf("store: survey %q: %w", path, err)
	}
	defer func() { _ = rows.Close() }()
	return classifyRecordedInputs(ctx, rows, current)
}

// jobsColumns is the set of columns the jobs table actually has, which is what a read of a
// ledger this build may not share a schema with has to ask before it names one. It reads
// the shape rather than trusting the version stamp: the stamp says which migrations ran,
// and what a query needs is a column.
//
// An absent table yields an empty set rather than an error - PRAGMA table_info on a name
// that does not exist returns no rows - so the caller decides what that means.
func jobsColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('jobs')`)
	if err != nil {
		return nil, fmt.Errorf("store: read the jobs table's columns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("store: read the jobs table's columns: %w", err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the jobs table's columns: %w", err)
	}
	return cols, nil
}
