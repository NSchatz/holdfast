package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// The paged ledger read (S0170).
//
// List answers "the newest N rows" and nothing after them, so a ledger longer than one
// response could only be read whole by copying the database out. ListPage reads it one
// bounded page at a time, and what makes that honest is the ORDER: a page boundary falls
// between two rows, so the order has to say, for every pair of rows, which comes first.
//
// `updated_at DESC, path ASC` does not. updated_at is unix SECONDS, so rows sharing a second
// are the common case, and the primary key is (path, fingerprint), so two rows can share a
// path as well. The fingerprint is therefore the final tie-break: (updated_at, path,
// fingerprint) is unique per row, the order over it is total, and "strictly after this
// position" then names an exact set of rows - none of them on both sides of a boundary, and
// none on neither.
//
// The position is a VALUE, not a row. A page continues from the place a row stood, whether
// or not that row is still there, so a row deleted between two reads costs the traversal
// nothing but that row.

// PagePosition is one row's place in the paged order: the three columns the order is over.
type PagePosition struct {
	UpdatedAt   int64
	Path        string
	Fingerprint string
}

// PositionOf is the place j stands in the paged order.
func PositionOf(j Job) PagePosition {
	return PagePosition{UpdatedAt: j.UpdatedAt, Path: j.Path, Fingerprint: j.Fingerprint}
}

// pageOrder is the total order, and pageAfter the rows strictly after one position in it.
// They are written side by side because each is the other's meaning: a comparison that
// disagreed with the ORDER BY would drop or repeat rows at exactly the boundaries the
// order exists to decide.
const (
	pageOrder = ` ORDER BY updated_at DESC, path ASC, fingerprint ASC`
	pageAfter = `(updated_at < ? OR (updated_at = ? AND (path > ? OR (path = ? AND fingerprint > ?))))`
)

// pageQuery is the SELECT behind List and ListPage: the rows in a status set, in pageOrder,
// strictly after a position when one is given, and at most limit of them when limit > 0.
//
// It is one arm PER STATUS under a single ORDER BY, not one `status IN (...)`. idx_jobs_page
// holds each status's rows in the page order, so every arm is read in order and SQLite merges
// them, stopping at the limit: the cost follows the page and not the ledger. Over an IN list
// no index has that order, and the whole matching set is read and sorted for every page.
//
// A status named twice gets one arm, because IN matched its rows once and UNION ALL would
// return them twice. No statuses means EVERY row, whatever its status column holds, so that
// read cannot be spelled as arms over the known statuses and is still a sort.
//
// Statuses are bound, never interpolated into the SQL text.
func pageQuery(statuses []Status, after *PagePosition, limit int) (string, []any) {
	var args []any
	arm := func(where ...string) string {
		if after != nil {
			// The first term is implied by the second. It is there because an index can seek
			// on it and cannot seek on an OR, so a deep page starts where it begins.
			where = append(where, `updated_at <= ?`, pageAfter)
			args = append(args, after.UpdatedAt,
				after.UpdatedAt, after.UpdatedAt, after.Path, after.Path, after.Fingerprint)
		}
		q := `SELECT ` + jobColumns + ` FROM jobs`
		if len(where) > 0 {
			q += ` WHERE ` + strings.Join(where, ` AND `)
		}
		return q
	}

	var arms []string
	for i, st := range statuses {
		if slices.Contains(statuses[:i], st) {
			continue
		}
		args = append(args, string(st))
		arms = append(arms, arm(`status = ?`))
	}
	if len(arms) == 0 {
		arms = append(arms, arm())
	}
	q := strings.Join(arms, ` UNION ALL `) + pageOrder
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return q, args
}

// ListPage is documented on the Store interface.
//
// It reads one row MORE than it returns: that row is the answer to "does anything follow",
// taken in the same statement as the page, so the last full page of a set is never followed
// by a promise of a page that turns out empty.
func (s *SQLite) ListPage(ctx context.Context, statuses []Status, after *PagePosition, limit int) ([]Job, bool, error) {
	if limit < 1 {
		return nil, false, fmt.Errorf("store: list page: a page of %d rows is not a page", limit)
	}
	q, args := pageQuery(statuses, after, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, fmt.Errorf("store: list page: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Job, 0, limit)
	more := false
	for rows.Next() {
		if len(out) == limit {
			more = true
			break
		}
		j, err := scanJob(rows)
		if err != nil {
			return nil, false, fmt.Errorf("store: list page scan: %w", err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("store: list page rows: %w", err)
	}
	return out, more, nil
}
