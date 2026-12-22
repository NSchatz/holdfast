package store

import (
	"context"
	"testing"
)

// RefusesClaim answers for a row under one name what Claim decides under another, so for every row
// the two must say the same.
func TestRefusesClaim_AgreesWithClaim(t *testing.T) {
	const path, fp = "/lib/film.mkv", "10:100"
	ctx := context.Background()
	moved := InputsRead(map[string]string{"min_bitrate_kbps": "1200"})
	finish := func(st Status, reason string) func(*testing.T, *SQLite) {
		return func(t *testing.T, s *SQLite) { terminalRow(t, s, path, fp, st, reason, lowBitrateAt("2500")) }
	}
	to := func(st Status) func(*testing.T, *SQLite) {
		return func(t *testing.T, s *SQLite) {
			if ok, err := s.Claim(ctx, path, fp, "seed", 3, sameConfig); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if err := s.Advance(ctx, path, fp, st); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		seed    func(*testing.T, *SQLite)
		max     int
		in      DecisionInputs
		refuses bool
	}{
		"no row":                       {func(*testing.T, *SQLite) {}, 3, moved, false},
		"done, same settings":          {finish(Done, ""), 3, lowBitrateAt("2500"), true},
		"skipped, same settings":       {finish(Skipped, "low-bitrate"), 3, lowBitrateAt("2500"), true},
		"skipped, other settings":      {finish(Skipped, "low-bitrate"), 3, moved, false},
		"skipped by a mutable guard":   {finish(Skipped, "hardlinked"), 3, lowBitrateAt("2500"), false},
		"restored, other settings":     {finish(Skipped, GuardRestoredOriginal), 3, moved, true},
		"failed, attempts left":        {finish(Failed, ""), 2, moved, false},
		"failed, none left":            {finish(Failed, ""), 1, moved, true},
		"nobody knows if it happened":  {finish(Indeterminate, ""), 3, moved, true},
		"applied despite an error":     {finish(AppliedDespiteError, ""), 3, moved, true},
		"a dry run would have done it": {finish(WouldTranscode, ""), 3, moved, false},
		"waiting":                      {to(Pending), 3, moved, false},
		"in a worker's hands":          {to(Encoding), 3, moved, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTest(t)
			tc.seed(t, s)
			refuses, err := s.RefusesClaim(ctx, path, fp, tc.max, tc.in, "hardlinked")
			if err != nil || refuses != tc.refuses {
				t.Errorf("RefusesClaim = %v, %v, want %v", refuses, err, tc.refuses)
			}
			claimed, err := s.Claim(ctx, path, fp, "w0", tc.max, tc.in, "hardlinked")
			if err != nil || claimed == refuses {
				t.Errorf("Claim = %v, %v, but RefusesClaim said %v", claimed, err, refuses)
			}
		})
	}
}
