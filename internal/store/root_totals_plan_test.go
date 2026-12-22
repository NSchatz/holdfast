package store

import (
	"math/rand"
	"strings"
	"testing"
)

// The per-root read is answered from its own index and never fetches a row of the table.
// Asked of the SQLite this binary ships, because the plan is its planner's choice; and asked
// again without the index, so the check cannot pass on changed wording.
func TestRootTotals_IsAnsweredFromItsCoveringIndex(t *testing.T) {
	s := openTest(t)
	seedRandomLedger(t, s, rand.New(rand.NewSource(28)), 40, true)
	const covering = "SEARCH jobs USING COVERING INDEX idx_jobs_root_totals (status=?)"
	plan := func() string {
		return strings.Join(queryPlan(t, s, rootTotalsQuery, []any{string(WouldTranscode), string(Done)}), "\n")
	}
	if got := plan(); !strings.Contains(got, covering) {
		t.Errorf("the per-root read is planned as\n%s\nwant %q", got, covering)
	}
	if _, err := s.db.Exec(`DROP INDEX idx_jobs_root_totals`); err != nil {
		t.Fatalf("drop the index: %v", err)
	}
	if got := plan(); strings.Contains(got, "COVERING") {
		t.Errorf("without its index the per-root read is still planned as covered:\n%s", got)
	}
}
