package store

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// The paged read's query was rewritten so its cost follows the page. These hold the rewrite
// to the query it replaced, kept below word for word, and hold SQLite to the plan that makes
// the rewrite worth having.

// queryBeforeV27 is the SELECT List and ListPage issued before idx_jobs_page existed. order
// is the caller's, because the two did not share one: List's stopped at the path.
func queryBeforeV27(statuses []Status, after *PagePosition, limit int, order string) (string, []any) {
	var where []string
	var args []any
	if len(statuses) > 0 {
		ph := make([]string, len(statuses))
		for i, st := range statuses {
			ph[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "status IN ("+strings.Join(ph, ", ")+")")
	}
	if after != nil {
		where = append(where, `(updated_at < ? OR (updated_at = ? AND (path > ? OR (path = ? AND fingerprint > ?))))`)
		args = append(args, after.UpdatedAt, after.UpdatedAt, after.Path, after.Path, after.Fingerprint)
	}
	q := `SELECT ` + jobColumns + ` FROM jobs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += order
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return q, args
}

const (
	pageOrderBeforeV27 = ` ORDER BY updated_at DESC, path ASC, fingerprint ASC`
	listOrderBeforeV27 = ` ORDER BY updated_at DESC, path ASC`
)

// readJobs runs a job query as it is and returns every row of it.
func readJobs(tb testing.TB, s *SQLite, q string, args []any) []Job {
	tb.Helper()
	rows, err := s.db.Query(q, args...)
	if err != nil {
		tb.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			tb.Fatalf("scan: %v", err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		tb.Fatalf("rows: %v", err)
	}
	return out
}

// seedRandomLedger writes n rows over few seconds, so most rows tie with others. sharedPaths
// also makes rows of one second share a path, which leaves only the fingerprint between them.
// One row in twelve has a status no filter names.
func seedRandomLedger(t *testing.T, s *SQLite, rng *rand.Rand, n int, sharedPaths bool) {
	t.Helper()
	statuses := append(append([]Status{}, benchQueueStatuses...), benchHistoryStatuses...)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range rng.Perm(n) {
		path := fmt.Sprintf("/lib/%03d.mkv", i)
		if sharedPaths {
			path = fmt.Sprintf("/lib/%d.mkv", rng.Intn(4))
		}
		status := "from-elsewhere"
		if i%12 != 0 {
			status = string(statuses[i%len(statuses)])
		}
		if _, err := tx.Exec(`INSERT INTO jobs (path, fingerprint, status, fail_count, updated_at, reason) VALUES (?, ?, ?, ?, ?, ?)`,
			path, fmt.Sprintf("%03d:1", i), status, i%3, 100+rng.Intn(6), fmt.Sprintf("row %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// statusFilters is every filter the reads can be given over the terminal statuses, the
// queue's own set, everything, and a filter naming a status twice.
func statusFilters() [][]Status {
	out := [][]Status{nil, benchQueueStatuses, {Done, Failed, Done}}
	for mask := 1; mask < 1<<len(benchHistoryStatuses); mask++ {
		var set []Status
		for i, st := range benchHistoryStatuses {
			if mask&(1<<i) != 0 {
				set = append(set, st)
			}
		}
		out = append(out, set)
	}
	return out
}

func TestListPage_ReturnsWhatTheQueryItReplacedReturned(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(27))
	s := openTest(t)
	seedRandomLedger(t, s, rng, 40, true)

	for _, filter := range statusFilters() {
		q, args := queryBeforeV27(filter, nil, 0, pageOrderBeforeV27)
		all := readJobs(t, s, q, args)
		if len(all) == 0 {
			t.Fatalf("%v matches no fixture row, so it compares nothing", filter)
		}

		// Every row is a boundary, and so is the start and a few places where no row stands.
		starts := []*PagePosition{nil, {UpdatedAt: 99}, {UpdatedAt: 1000}}
		for range 3 {
			starts = append(starts, &PagePosition{
				UpdatedAt: 100 + int64(rng.Intn(6)), Path: fmt.Sprintf("/lib/%d.mkv", rng.Intn(4)), Fingerprint: "020:0",
			})
		}
		for _, j := range all {
			pos := PositionOf(j)
			starts = append(starts, &pos)
		}
		for _, after := range starts {
			limit := 1 + rng.Intn(9)
			q, args := queryBeforeV27(filter, after, limit+1, pageOrderBeforeV27)
			want := readJobs(t, s, q, args)
			wantMore := len(want) > limit
			if wantMore {
				want = want[:limit]
			}
			got, more, err := s.ListPage(ctx, filter, after, limit)
			if err != nil {
				t.Fatalf("%v after %v: %v", filter, after, err)
			}
			if more != wantMore || len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
				t.Fatalf("%v after %v limit %d: more=%v\n%s\nwant more=%v\n%s",
					filter, after, limit, more, rowKeys(got), wantMore, rowKeys(want))
			}
		}
	}
}

func TestList_ReturnsWhatTheQueryItReplacedReturned(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	// One row per path: List's old order said nothing about two rows of one path in one second.
	seedRandomLedger(t, s, rand.New(rand.NewSource(28)), 40, false)

	for _, filter := range statusFilters() {
		for _, limit := range []int{-1, 0, 1, 7, 40} {
			q, args := queryBeforeV27(filter, nil, limit, listOrderBeforeV27)
			want := readJobs(t, s, q, args)
			got, err := s.List(ctx, filter, limit)
			if err != nil {
				t.Fatalf("%v limit %d: %v", filter, limit, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%v limit %d:\n%s\nwant:\n%s", filter, limit, rowKeys(got), rowKeys(want))
			}
		}
	}
}

// List's order is total, so rows of one path in one second come in the order ListPage gives.
func TestList_AgreesWithListPageOnRowsSharingAPathAndASecond(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	seedRandomLedger(t, s, rand.New(rand.NewSource(29)), 40, true)
	for _, filter := range statusFilters() {
		want, _, err := s.ListPage(ctx, filter, nil, 40)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.List(ctx, filter, 40)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: List\n%s\nListPage\n%s", filter, rowKeys(got), rowKeys(want))
		}
	}
}

// queryPlan is SQLite's own account of how it would run q, one step per line.
func queryPlan(t *testing.T, s *SQLite, q string, args []any) []string {
	t.Helper()
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return out
}

// The plan is what makes a page's cost follow the page: each status is read from the index in
// the page order, starting at the cursor, and nothing is sorted. Asked of the SQLite this
// binary ships, because the plan is its planner's choice.
func TestPageQuery_SeeksPerStatusAndSortsNothing(t *testing.T) {
	s := openTest(t)
	seedRandomLedger(t, s, rand.New(rand.NewSource(30)), 40, true)
	after := &PagePosition{UpdatedAt: 103, Path: "/lib/2.mkv", Fingerprint: "020:1"}

	for _, tc := range []struct {
		name     string
		statuses []Status
	}{
		{"history", benchHistoryStatuses},
		{"queue", benchQueueStatuses},
		{"two statuses", []Status{Skipped, Done}},
		{"one status", []Status{Done}},
	} {
		for _, pos := range []*PagePosition{nil, after} {
			t.Run(fmt.Sprintf("%s/cursor=%v", tc.name, pos != nil), func(t *testing.T) {
				q, args := pageQuery(tc.statuses, pos, 201)
				plan := queryPlan(t, s, q, args)
				seek := "SEARCH jobs USING INDEX idx_jobs_page (status=?)"
				if pos != nil {
					seek = "SEARCH jobs USING INDEX idx_jobs_page (status=? AND updated_at<?)"
				}
				seeks := 0
				for _, step := range plan {
					if strings.Contains(step, "TEMP B-TREE") {
						t.Errorf("the read sorts: %s", step)
					}
					if strings.HasPrefix(step, "SCAN") {
						t.Errorf("the read scans: %s", step)
					}
					if step == seek {
						seeks++
					}
				}
				if seeks != len(tc.statuses) {
					t.Errorf("%d of %d statuses are read by %q", seeks, len(tc.statuses), seek)
				}
				if t.Failed() {
					t.Logf("plan:\n%s", strings.Join(plan, "\n"))
				}
			})
		}
	}

	// The words looked for above are the ones this SQLite uses: the replaced query says them.
	q, args := queryBeforeV27(benchHistoryStatuses, nil, 201, pageOrderBeforeV27)
	if plan := strings.Join(queryPlan(t, s, q, args), "\n"); !strings.Contains(plan, "TEMP B-TREE") {
		t.Errorf("the replaced query is not reported as sorting, so the check above proves nothing:\n%s", plan)
	}
}

// BenchmarkListPage_AtLedgerScale is what one queue read, one history page and one page from
// the middle of the ledger cost, beside what each cost before idx_jobs_page. "before" is the
// replaced query on the same ledger without that index. Like BenchmarkSnapshot_AtLedgerScale
// it is a measurement and never a gate.
func BenchmarkListPage_AtLedgerScale(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		st := seedLedger(b, n)
		middle := &PagePosition{UpdatedAt: int64(1_700_000_000 + n/2)}
		reads := []struct {
			name     string
			statuses []Status
			after    *PagePosition
			limit    int
		}{
			{"queue", benchQueueStatuses, nil, benchQueueLimit},
			{"history", benchHistoryStatuses, nil, benchHistoryLimit},
			{"history-middle", benchHistoryStatuses, middle, benchHistoryLimit},
		}
		for _, r := range reads {
			b.Run(fmt.Sprintf("rows=%d/%s/after", n, r.name), func(b *testing.B) {
				for range b.N {
					q, args := pageQuery(r.statuses, r.after, r.limit)
					if got := readJobs(b, st, q, args); len(got) != r.limit {
						b.Fatalf("read %d rows, want %d", len(got), r.limit)
					}
				}
			})
		}
		if _, err := st.db.Exec(`DROP INDEX idx_jobs_page`); err != nil {
			b.Fatal(err)
		}
		for _, r := range reads {
			b.Run(fmt.Sprintf("rows=%d/%s/before", n, r.name), func(b *testing.B) {
				for range b.N {
					q, args := queryBeforeV27(r.statuses, r.after, r.limit, pageOrderBeforeV27)
					if got := readJobs(b, st, q, args); len(got) != r.limit {
						b.Fatalf("read %d rows, want %d", len(got), r.limit)
					}
				}
			})
		}
	}
}
