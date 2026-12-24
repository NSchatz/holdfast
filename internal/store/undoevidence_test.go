package store

import (
	"context"
	"path/filepath"
	"testing"
)

// The read-only handle answers beside an open writer, with what the writer wrote last, and only
// for the stems asked about.
func TestUndoEvidence_ReadsBesideAWriterAndOnlyTheStemsAskedAbout(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "jobs.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	for _, p := range []string{"/l/film.mkv", "/l/film.avi", "/l/film", "/l/film2.mkv", "/l/film/x.mkv", "/l/Film.mkv", "/l/fil%.mkv"} {
		if ok, err := w.Claim(ctx, p, "10:20", "w", 3, DecisionInputs{}); err != nil || !ok {
			t.Fatalf("claim %s: %v, %v", p, ok, err)
		}
	}
	size := int64(10)
	if err := w.Finish(ctx, "/l/film.mkv", "10:20", Done, &Outcome{SourceBytes: &size, Reason: "why"}, 3); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"/l/a.mkv", "/l/b.mkv"} {
		if err := w.Retain(ctx, Retained{SourcePath: src, SwappedPath: src, RetainedPath: src + ".kept", RetainedAt: 1, ExpiresAt: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.MarkRestored(ctx, "/l/b.mkv", 3); err != nil {
		t.Fatal(err)
	}

	if err := w.RecordSwapIncident(ctx, SwapIncident{SourcePath: "/l/film.avi", SourceFingerprint: "10:20",
		ReplacementPath: "/l/r", SourceAttrs: "10:20", ReplacementAttrs: "1:1", Outcome: Indeterminate}); err != nil {
		t.Fatal(err)
	}

	ev, err := ro.UndoEvidence(ctx, []string{"/l/film"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Retained) != 2 || ev.Retained[0].RestoredAt != nil || ev.Retained[1].RestoredAt == nil {
		t.Errorf("Retained = %+v, want the live record and the restored one", ev.Retained)
	}
	got := map[string]Status{}
	for _, j := range ev.Jobs {
		got[j.Path] = j.Status
		if j.Path == "/l/film.mkv" && (j.SourceBytes == nil || *j.SourceBytes != size || j.Fingerprint != "10:20" || j.Reason != "why") {
			t.Errorf("got %+v, want its size, fingerprint and reason", j)
		}
	}
	if len(got) != 2 || got["/l/film.mkv"] != Done || got["/l/film.avi"] != Indeterminate {
		t.Errorf("Jobs = %+v, want the two files with that stem", ev.Jobs)
	}
	if want := (UnclearSwap{SourcePath: "/l/film.avi", SourceFingerprint: "10:20"}); len(ev.Unclear) != 1 || ev.Unclear[0] != want {
		t.Errorf("Unclear = %+v, want %+v", ev.Unclear, want)
	}
}
