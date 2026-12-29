package store

import (
	"context"
	"slices"
	"sync"
	"testing"
)

// TestTerminalHolds_KeepsOneStatement: a scan's many calls run one prepared statement, which a
// cancelled first call does not spoil, concurrent first calls agree on, and a replaced
// connection does not end; and a kept statement answers for rows written after it was prepared.
func TestTerminalHolds_KeepsOneStatement(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	current := func(string, *int) (DecisionInputs, bool, bool) { return DecisionInputs{}, true, true }
	holds := func(want ...string) {
		t.Helper()
		if got, err := s.TerminalHolds(ctx, "/lib/a.mkv", current); err != nil || !slices.Equal(got, want) {
			t.Fatalf("TerminalHolds = %q, %v; want %q", got, err, want)
		}
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.TerminalHolds(cancelled, "/lib/a.mkv", current); err == nil {
		t.Fatal("a cancelled call answered")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := s.TerminalHolds(ctx, "/lib/a.mkv", current); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	kept := s.terminalHolds.Load()
	if kept == nil {
		t.Fatal("no statement was kept")
	}

	holds()
	if _, err := s.db.Exec(`INSERT INTO jobs (path, fingerprint, status, reason, updated_at) VALUES ('/lib/a.mkv', '1:1', 'skipped', 'restored-original', 1)`); err != nil {
		t.Fatal(err)
	}
	holds("1:1")
	s.db.SetMaxIdleConns(0) // closes the connection the statement was prepared on
	s.db.SetMaxIdleConns(1)
	holds("1:1")
	if s.terminalHolds.Load() != kept {
		t.Error("the statement was prepared anew")
	}
}
