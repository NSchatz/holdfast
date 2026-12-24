package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func liveRecord(source, swapped, retained string) Retained {
	return Retained{SourcePath: source, SwappedPath: swapped, RetainedPath: retained, SourceBytes: 9,
		SwappedFingerprint: "4:100", RetainedAt: 100, ExpiresAt: 200}
}

// TestRetain_NeverReplacesALiveRecord is the last line in front of an earlier original, whatever
// the caller did: a live record is the only thing that can restore or release what it names.
func TestRetain_NeverReplacesALiveRecord(t *testing.T) {
	const film = "/lib/film.mkv"
	earlier := liveRecord(film, film, "/lib/.holdfast-undo/first")
	later := liveRecord(film, "/lib/film.mp4", "/lib/.holdfast-undo/second")
	later.SourceBytes, later.SwappedFingerprint, later.RetainedAt, later.ExpiresAt = 7, "3:150", 150, 250
	again := later
	again.RetainedPath = earlier.RetainedPath

	for _, tc := range []struct {
		name    string
		arrange func(ctx context.Context, s *SQLite) error
		write   Retained
		refused bool
	}{
		{"no record", func(context.Context, *SQLite) error { return nil }, later, false},
		{"a live record of another original", func(ctx context.Context, s *SQLite) error { return s.Retain(ctx, earlier) }, later, true},
		{"a live record of the same retained file", func(ctx context.Context, s *SQLite) error { return s.Retain(ctx, earlier) }, again, false},
		{"a restored record", func(ctx context.Context, s *SQLite) error {
			return errors.Join(s.Retain(ctx, earlier), s.MarkRestored(ctx, film, 120))
		}, later, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx := openTest(t), context.Background()
			if err := tc.arrange(ctx, s); err != nil {
				t.Fatal(err)
			}
			err := s.Retain(ctx, tc.write)
			if errors.Is(err, ErrRetentionLive) != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("Retain = %v, want refused = %v", err, tc.refused)
			}
			want := tc.write
			if tc.refused {
				want = earlier
			}
			got, err := s.ListRetained(ctx)
			if err != nil || len(got) != 1 {
				t.Fatalf("ListRetained = %+v, %v; want one live record", got, err)
			}
			want.Stamp = got[0].Stamp
			if got[0] != want {
				t.Errorf("the ledger holds %+v, want %+v", got[0], want)
			}
		})
	}
}

// TestLiveRetentionsAt_NamesEveryLiveRecordOfAPath covers what GetRetained cannot answer: a
// restored record at the path itself does not hide a live one that swapped a file to it.
func TestLiveRetentionsAt_NamesEveryLiveRecordOfAPath(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	for _, r := range []Retained{
		liveRecord("/lib/a.mkv", "/lib/a.mkv", "/r/1"),
		liveRecord("/lib/a.mp4", "/lib/a.mkv", "/r/2"),
		liveRecord("/lib/b.mkv", "/lib/b.mkv", "/r/3"),
	} {
		if err := s.Retain(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	at := func(path string) string {
		t.Helper()
		rows, err := s.LiveRetentionsAt(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.RetainedPath)
		}
		return strings.Join(out, " ")
	}
	for path, want := range map[string]string{"/lib/a.mkv": "/r/1 /r/2", "/lib/a.mp4": "/r/2", "/lib/c.mkv": ""} {
		if got := at(path); got != want {
			t.Errorf("LiveRetentionsAt(%s) = %q, want %q", path, got, want)
		}
	}
	if err := s.MarkRestored(ctx, "/lib/a.mkv", 150); err != nil {
		t.Fatal(err)
	}
	if got := at("/lib/a.mkv"); got != "/r/2" {
		t.Errorf("with the record at the path itself restored: %q, want the live /r/2", got)
	}
	_ = s.Close()
	if rows, err := s.LiveRetentionsAt(ctx, "/lib/a.mkv"); err == nil {
		t.Errorf("a ledger that could not be read answered %+v and no error", rows)
	}
}

// A restore's row takes the place of a done row too, whose savings stay in the lifetime total.
func TestRecordRestored_KeepsTheReclaimedTotal(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if ok, err := s.Claim(ctx, "/m/a.mkv", "9:1", "w0", 3, DecisionInputs{}); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	was, is := int64(100), int64(30)
	if err := s.Finish(ctx, "/m/a.mkv", "9:1", Done, &Outcome{SourceBytes: &was, OutputBytes: &is}, 3); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRestored(ctx, "/m/a.mkv", "9:1"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ReclaimedTotal(ctx); err != nil || got != was-is {
		t.Errorf("reclaimed = %d, %v, want %d", got, err, was-is)
	}
}

// The caller names the record it read. Whatever stands at that source path by now is another's.
func TestDropRetained_DropsOnlyTheLiveRecordItNames(t *testing.T) {
	const film = "/lib/film.mkv"
	ctx := context.Background()
	s := openTest(t)
	r := liveRecord(film, film, "/lib/.holdfast-undo/second")
	if err := s.Retain(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.DropRetained(ctx, film, "/lib/.holdfast-undo/first"); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.ListRetained(ctx); err != nil || len(rows) != 1 {
		t.Fatalf("records = %+v, %v: a sweep dropped the record of another original", rows, err)
	}
	// A restore is kept as history, and is no sweep's to drop.
	if err := errors.Join(s.MarkRestored(ctx, film, 150), s.DropRetained(ctx, film, r.RetainedPath)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.GetRetained(ctx, film); err != nil || !ok {
		t.Errorf("the restored record is gone (%v)", err)
	}
	if err := errors.Join(s.Retain(ctx, r), s.DropRetained(ctx, film, r.RetainedPath)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.GetRetained(ctx, film); err != nil || ok {
		t.Errorf("the record it names is still there (%v)", err)
	}
}

// The job that swapped a file writes its rows by path and fingerprint, and a restore can have put
// its own row there meanwhile. The statement itself leaves that one alone.
func TestARestoresRowIsNoJobsToWrite(t *testing.T) {
	ctx := context.Background()
	for name, write := range map[string]func(s *SQLite) error{
		"Delete": func(s *SQLite) error { return s.Delete(ctx, "/m/a.mkv", "9:1") },
		"Finish": func(s *SQLite) error { return s.Finish(ctx, "/m/a.mkv", "9:1", Done, nil, 3) },
		"RecordSwapIncident": func(s *SQLite) error {
			return s.RecordSwapIncident(ctx, SwapIncident{SourcePath: "/m/a.mkv", SourceFingerprint: "9:1", Outcome: AppliedDespiteError})
		},
		"Claim": func(s *SQLite) error {
			_, err := s.Claim(ctx, "/m/a.mkv", "9:1", "w0", 3, DecisionInputs{}, GuardRestoredOriginal)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTest(t)
			if err := errors.Join(s.RecordRestored(ctx, "/m/a.mkv", "9:1"), write(s)); err != nil {
				t.Fatal(err)
			}
			rows, err := s.List(ctx, nil, 0)
			if err != nil || len(rows) != 1 || rows[0].Status != Skipped || rows[0].Outcome.Reason != GuardRestoredOriginal {
				t.Errorf("rows = %+v, %v; want the restore's own", rows, err)
			}
		})
	}
	// A skipped row with no reason is any other row.
	s := openTest(t)
	if ok, err := s.Claim(ctx, "/m/a.mkv", "9:1", "w0", 3, DecisionInputs{}); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := errors.Join(s.Finish(ctx, "/m/a.mkv", "9:1", Skipped, nil, 3), s.Delete(ctx, "/m/a.mkv", "9:1")); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.List(ctx, nil, 0); err != nil || len(rows) != 0 {
		t.Errorf("rows = %+v, %v; want none", rows, err)
	}
}

// Both writes act on the record as the caller read it, or not at all.
func TestARetentionIsChangedOnlyAsItWasRead(t *testing.T) {
	ctx := context.Background()
	was := liveRecord("/lib/film.mkv", "/lib/film.mkv", "/lib/.holdfast-undo/one")
	for name, change := range map[string]func(r *Retained){
		"source": func(r *Retained) { r.SourcePath += "x" }, "swapped": func(r *Retained) { r.SwappedPath += "x" },
		"retained": func(r *Retained) { r.RetainedPath += "x" }, "fingerprint": func(r *Retained) { r.SwappedFingerprint += "1" },
		"retained at": func(r *Retained) { r.RetainedAt++ }, "expiry": func(r *Retained) { r.ExpiresAt++ },
	} {
		s := openTest(t)
		stale := was
		change(&stale)
		set, err1 := func() (bool, error) {
			if err := s.Retain(ctx, was); err != nil {
				return false, err
			}
			return s.SetRetentionExpiry(ctx, stale, 7)
		}()
		dropped, err2 := s.DropRetentionAsRead(ctx, stale)
		got, ok, err3 := s.GetRetained(ctx, was.SourcePath)
		if err := errors.Join(err1, err2, err3); err != nil || set || dropped || !ok || got.ExpiresAt != was.ExpiresAt {
			t.Errorf("another %s: set %v, dropped %v, record %+v (found %v), %v", name, set, dropped, got, ok, err)
		}
	}
	s := openTest(t)
	if err := errors.Join(s.Retain(ctx, was), s.MarkRestored(ctx, was.SourcePath, 9)); err != nil {
		t.Fatal(err)
	}
	set, err1 := s.SetRetentionExpiry(ctx, was, 7)
	dropped, err2 := s.DropRetentionAsRead(ctx, was)
	if err := errors.Join(err1, err2); err != nil || set || dropped {
		t.Errorf("a restored record: set %v, dropped %v, %v", set, dropped, err)
	}
	if err := s.Retain(ctx, was); err != nil {
		t.Fatal(err)
	}
	if set, err := s.SetRetentionExpiry(ctx, was, 7); err != nil || !set {
		t.Fatalf("set = %v, %v", set, err)
	}
	was.ExpiresAt = 7
	if dropped, err := s.DropRetentionAsRead(ctx, was); err != nil || !dropped {
		t.Fatalf("dropped = %v, %v", dropped, err)
	}
	if rows, err := s.ListRetained(ctx); err != nil || len(rows) != 0 {
		t.Errorf("records = %+v, %v; want none", rows, err)
	}
}

// Each reason has an expiry of its own, which no window reaches and which names no other record.
func TestKeptRetentionsAreCountedByReason(t *testing.T) {
	at := int64(9)
	rows := []Retained{
		{SourceBytes: 1, ExpiresAt: KeptCopyMissing.Expiry()}, {SourceBytes: 2, ExpiresAt: KeptCopyMissing.Expiry()},
		{SourceBytes: 4, ExpiresAt: KeptCopyDamaged.Expiry()}, {SourceBytes: 8, ExpiresAt: 100}, {SourceBytes: 16, ExpiresAt: -100},
		{SourceBytes: 32, ExpiresAt: KeptCopyMissing.Expiry(), RestoredAt: &at}, {SourceBytes: 64},
	}
	n, b := KeptWithoutCopy(rows, KeptCopyMissing)
	n2, b2 := KeptWithoutCopy(rows, KeptCopyDamaged)
	if n != 2 || b != 3 || n2 != 1 || b2 != 4 {
		t.Errorf("missing %d (%d bytes), damaged %d (%d bytes); want 2 (3) and 1 (4)", n, b, n2, b2)
	}
	if past, _ := HeldPastWindow(rows, 1_900_000_000); past != 3 {
		t.Errorf("%d held past the window, want the 3 whose window closed and none of the kept", past)
	}
}

// The two expiries are in ledgers already written, so they are a format: another number would turn
// a kept original into one whose window closes in the far future, with no reason to show.
func TestKeptReasonsAreTheNumbersInTheLedger(t *testing.T) {
	for at, reason := range map[int64]KeptReason{2_199_023_255_552: KeptCopyMissing, 2_199_023_255_553: KeptCopyDamaged} {
		if got := (Retained{ExpiresAt: at}).Kept(); got != reason || reason.Expiry() != at {
			t.Errorf("%d is read as %q and %q is written as %d; want one to stand for the other", at, got, reason, reason.Expiry())
		}
	}
}
