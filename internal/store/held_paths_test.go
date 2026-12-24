package store

import (
	"context"
	"slices"
	"testing"
)

func TestHeldPaths_AreThoseSomebodyHasToRelease(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	in := lowBitrateAt("2500")
	for path, row := range map[string]struct {
		st     Status
		reason string
	}{
		"/lib/done.mkv":          {Done, ""},
		"/lib/skipped.mkv":       {Skipped, "low-bitrate"},
		"/lib/restored.mkv":      {Skipped, GuardRestoredOriginal},
		"/lib/failed.mkv":        {Failed, ""},
		"/lib/indeterminate.mkv": {Indeterminate, ""},
		"/lib/applied.mkv":       {AppliedDespiteError, ""},
		"/lib/dry.mkv":           {WouldTranscode, ""},
	} {
		terminalRow(t, s, path, "10:100", row.st, row.reason, in)
	}
	for _, p := range []string{"/lib/withheld.mkv", "/lib/done.mkv"} {
		if _, err := s.ExcludePath(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	held := []string{"/lib/applied.mkv", "/lib/done.mkv", "/lib/indeterminate.mkv", "/lib/restored.mkv", "/lib/withheld.mkv"}
	if got, err := s.HeldPaths(ctx, 2); err != nil || !slices.Equal(got, held) {
		t.Errorf("held %v, %v, want %v", got, err, held)
	}
	parked := slices.Insert(slices.Clone(held), 2, "/lib/failed.mkv")
	if got, err := s.HeldPaths(ctx, 1); err != nil || !slices.Equal(got, parked) {
		t.Errorf("held %v, %v, want %v with the failure that has no attempt left", got, err, parked)
	}
}
