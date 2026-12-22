package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// Retention past the undo window (docs/undo.md#retain-until-played, issue #200 proposal E).
//
// No encode is needed to ask this: the retention records, the recorded swaps and the recorded
// playback sessions are written straight into a real ledger, and the retained originals are plain
// files - which is all the release reads. Every original here is past its one-hour window unless
// a case says otherwise.

const (
	retainFraction = 0.9
	retainCeiling  = 72 // hours
	filmMS         = int64(8_700_000)
)

type retainFixture struct {
	u    *UndoWindow
	st   store.Store
	sql  *store.SQLite
	logs *bytes.Buffer
	root string
	now  time.Time
	n    int
}

// retainCfg is a configuration with a one-hour window and the retention on: fraction 0.9, a
// 72-hour ceiling, Tautulli as the evidence source.
func retainCfg(root string) config.Config {
	c := undoCfg(root, 1)
	c.UndoRetainUntilPlayed = retainFraction
	c.UndoRetainCeilingHours = retainCeiling
	c.PlaybackSource = config.PlaybackSourceTautulli
	return c
}

func newRetainFixture(t *testing.T, cfg func(root string) config.Config) *retainFixture {
	t.Helper()
	d := t.TempDir()
	f := &retainFixture{root: filepath.Join(d, "media"), logs: &bytes.Buffer{}, now: time.Unix(1_800_000_000, 0)}
	if err := os.MkdirAll(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(d, "state", "jobs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f.sql, f.st = st, st
	f.u = NewUndoWindow(cfg(f.root), st, slog.New(slog.NewJSONHandler(f.logs, nil)))
	f.u.now = func() time.Time { return f.now }
	// Evidence that is current unless a case says otherwise.
	f.poll(t, f.now.Unix()-600, "")
	return f
}

// retain records a retention of a new file taken `ago` before now, whose window closed one hour
// after it was taken, with the swapped file and the retained original on disk, and records the
// swap as the poll would.
func (f *retainFixture) retain(t *testing.T, name string, ago time.Duration) store.Retained {
	t.Helper()
	at := f.now.Add(-ago)
	return f.retainWindow(t, name, at, at.Add(time.Hour))
}

// retainWindow is retain with the retention time and the window's expiry given.
func (f *retainFixture) retainWindow(t *testing.T, name string, at, expires time.Time) store.Retained {
	t.Helper()
	f.n++
	src := filepath.Join(f.root, name)
	r := store.Retained{
		SourcePath:         src,
		SwappedPath:        src,
		RetainedPath:       retainedPathFor(src, "10-1700000000"),
		SourceBytes:        10,
		SwappedFingerprint: "4:" + name,
		RetainedAt:         at.Unix(),
		ExpiresAt:          expires.Unix(),
	}
	if err := os.MkdirAll(filepath.Dir(r.RetainedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.RetainedPath, []byte("original!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("swap"), 0o644); err != nil {
		t.Fatal(err)
	}
	written(t, src, time.Unix(1_700_000_001, 0))
	ctx := context.Background()
	if err := f.sql.Retain(ctx, r); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	if _, _, err := f.sql.RecordSwaps(ctx, f.now.Unix()); err != nil {
		t.Fatalf("RecordSwaps: %v", err)
	}
	return r
}

// play records one session on r's swapped file that ended at frac of it, on client.
func (f *retainFixture) play(t *testing.T, r store.Retained, frac float64, client string) {
	t.Helper()
	f.n++
	off, dur := int64(frac*float64(filmMS)), filmMS
	if _, err := f.sql.RecordPlaybackSessions(context.Background(), []store.PlaybackSession{{
		Source: config.PlaybackSourceTautulli, SessionID: "s" + string(rune('a'+f.n)), Path: r.SwappedPath,
		Fingerprint: r.SwappedFingerprint, StartedAt: f.now.Unix() - 3600, OffsetMS: &off, DurationMS: &dur,
		Client: client, RecordedAt: f.now.Unix(),
	}}); err != nil {
		t.Fatalf("RecordPlaybackSessions: %v", err)
	}
}

// poll records the evidence source's poll state.
func (f *retainFixture) poll(t *testing.T, covered int64, failure string) {
	t.Helper()
	if err := f.sql.SetPlaybackPoll(context.Background(), store.PlaybackPoll{Source: config.PlaybackSourceTautulli,
		Cursor: covered, CoveredThrough: covered, LastAttemptAt: f.now.Unix(), LastFailure: failure}); err != nil {
		t.Fatalf("SetPlaybackPoll: %v", err)
	}
}

func (f *retainFixture) kept(t *testing.T, r store.Retained) bool {
	t.Helper()
	_, ok, err := f.sql.GetRetained(context.Background(), r.SourcePath)
	if err != nil {
		t.Fatalf("GetRetained: %v", err)
	}
	_, statErr := os.Stat(r.RetainedPath)
	if ok != (statErr == nil) {
		t.Fatalf("%s: record kept = %v but the retained original on disk = %v", r.SourcePath, ok, statErr == nil)
	}
	return ok
}

func (f *retainFixture) warned(substr string) bool {
	for _, line := range strings.Split(f.logs.String(), "\n") {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// The window closed, nobody has played the file, the ceiling is days away: the original stays.
func TestUndoRetain_WindowClosedNoPlaybackBeforeCeilingIsKept(t *testing.T) {
	f := newRetainFixture(t, retainCfg)
	r := f.retain(t, "film.mkv", 30*time.Hour)

	rep := f.u.ReleaseExpired(context.Background())

	if !f.kept(t, r) {
		t.Fatal("an original past its undo window that nobody has played was RELEASED before the ceiling; " +
			"a stall found on the first playback could no longer be restored")
	}
	if rep.Released != 0 || rep.HeldPastWindow != 1 || rep.HeldPastWindowBytes != r.SourceBytes {
		t.Errorf("report = %+v, want nothing released and 1 original (%d bytes) held past the window", rep, r.SourceBytes)
	}
	// And again on the next pass: a hold is not a one-pass reprieve.
	f.now = f.now.Add(24 * time.Hour)
	f.u.ReleaseExpired(context.Background())
	if !f.kept(t, r) {
		t.Error("the original was released on a later pass with no playback and the ceiling not passed")
	}
}

// A recorded session past the fraction releases the original at the next pass; one below it does
// not; and an original still inside its window is not released early by any playback.
func TestUndoRetain_PlaybackPastTheFractionReleasesAndBelowDoesNot(t *testing.T) {
	f := newRetainFixture(t, retainCfg)
	played := f.retain(t, "played.mkv", 30*time.Hour)
	partway := f.retain(t, "partway.mkv", 30*time.Hour)
	inWindow := f.retainWindow(t, "in-window.mkv", f.now.Add(-30*time.Minute), f.now.Add(30*time.Minute))
	f.play(t, played, 0.95, "a")
	f.play(t, partway, 0.5, "a")
	f.play(t, partway, 0.89, "b")
	f.play(t, inWindow, 1, "a")

	rep := f.u.ReleaseExpired(context.Background())

	if f.kept(t, played) {
		t.Error("a file played past undo_retain_until_played still holds its original after a release pass")
	}
	if !f.kept(t, partway) {
		t.Error("sessions that stopped below undo_retain_until_played released the original")
	}
	if !f.kept(t, inWindow) {
		t.Error("an original still inside its undo window was released on the strength of a playback: " +
			"the retention may only ever delay a release, never bring one forward")
	}
	if rep.Released != 1 || rep.ReleasedPlayed != 1 || rep.ReleasedCeiling != 0 || rep.HeldPastWindow != 1 {
		t.Errorf("report = %+v, want 1 released on a playback and 1 held past the window", rep)
	}
}

// A file the evidence calls a suspected stall keeps its original even though one client played it
// through: issue #200's film played to the end on an Apple TV and stalled on three other clients.
func TestUndoRetain_ASuspectedStallHoldsTheOriginalDespiteAPlayThrough(t *testing.T) {
	f := newRetainFixture(t, retainCfg)
	r := f.retain(t, "stalls.mkv", 30*time.Hour)
	f.play(t, r, 1, "apple-tv")
	f.play(t, r, 0.23, "chrome")
	f.play(t, r, 0.235, "desktop")

	rep := f.u.ReleaseExpired(context.Background())

	if !f.kept(t, r) {
		t.Fatal("the original of a suspected stall was released because one client played the file through")
	}
	if rep.ReleasedPlayed != 0 {
		t.Errorf("report = %+v, want nothing released on a playback", rep)
	}
}

// Past the ceiling the original goes whatever the evidence says, and with none at all.
func TestUndoRetain_TheCeilingReleasesRegardlessOfPlayback(t *testing.T) {
	f := newRetainFixture(t, retainCfg)
	unplayed := f.retain(t, "unplayed.mkv", (retainCeiling+1)*time.Hour)
	stalled := f.retain(t, "stalled.mkv", (retainCeiling+1)*time.Hour)
	f.play(t, stalled, 0.23, "chrome")
	f.play(t, stalled, 0.235, "desktop")
	before := f.retain(t, "before.mkv", (retainCeiling-1)*time.Hour)

	rep := f.u.ReleaseExpired(context.Background())

	if f.kept(t, unplayed) || f.kept(t, stalled) {
		t.Error("an original past undo_retain_ceiling_hours was still held: the ceiling is what keeps a file " +
			"nobody watches from holding its original for ever")
	}
	if !f.kept(t, before) {
		t.Error("an original an hour short of the ceiling was released")
	}
	if rep.ReleasedCeiling != 2 || rep.ReleasedPlayed != 0 || rep.HeldPastWindow != 1 {
		t.Errorf("report = %+v, want 2 released at the ceiling and 1 held", rep)
	}
}

// Below the floor, the oldest originals held past their window on that filesystem go first, only
// as many as bring it back to the floor, each said at warn. An original still inside its window is
// never one of them, however old, and another filesystem with room releases nothing.
func TestUndoRetain_TheFloorReleasesTheOldestFirstAndOnlyAsManyAsNeeded(t *testing.T) {
	f := newRetainFixture(t, func(root string) config.Config {
		c := retainCfg(root)
		c.UndoRetainMinFreeGB = 1
		return c
	})
	oldest := f.retain(t, "a-oldest.mkv", 10*time.Hour)
	middle := f.retain(t, "b-middle.mkv", 5*time.Hour)
	newest := f.retain(t, "c-newest.mkv", 3*time.Hour)
	inWindow := f.retainWindow(t, "d-in-window.mkv", f.now.Add(-20*time.Hour), f.now.Add(time.Hour))
	elsewhere := f.retain(t, filepath.Join("other", "e-elsewhere.mkv"), 12*time.Hour)

	// The library root's filesystem is two units short of the floor while all three held originals
	// are there, and each one released returns one unit; "other" is another filesystem with room.
	const unit = 1 << 20
	floor := uint64(1) << 30
	f.u.fsID = func(p string) (string, error) {
		if strings.Contains(p, string(filepath.Separator)+"other") {
			return "fs-other", nil
		}
		return "fs-library", nil
	}
	f.u.freeBytes = func(p string) (uint64, error) {
		if strings.Contains(p, string(filepath.Separator)+"other") {
			return 2 * floor, nil
		}
		present := 0
		for _, r := range []store.Retained{oldest, middle, newest} {
			if _, err := os.Stat(r.RetainedPath); err == nil {
				present++
			}
		}
		return floor - 2*unit + uint64(3-present)*unit, nil
	}

	rep := f.u.ReleaseExpired(context.Background())

	if f.kept(t, oldest) || f.kept(t, middle) {
		t.Error("the two oldest originals held past their window were not released below the floor")
	}
	if !f.kept(t, newest) {
		t.Error("the floor released more originals than it took to get back to undo_retain_min_free_gb")
	}
	if !f.kept(t, inWindow) {
		t.Error("the floor released an original still inside its undo window")
	}
	if !f.kept(t, elsewhere) {
		t.Error("the floor released an original on a filesystem that has room")
	}
	if rep.ReleasedFloor != 2 || rep.Released != 2 || rep.HeldPastWindow != 2 {
		t.Errorf("report = %+v, want 2 released by the floor and 2 still held past the window", rep)
	}
	if !f.warned("undo_retain_min_free_gb") || !f.warned(oldest.SourcePath) {
		t.Errorf("no warn record names the floor and the released original:\n%s", f.logs.String())
	}

	// A filesystem whose free space cannot be read releases nothing.
	f.u.freeBytes = func(string) (uint64, error) { return 0, errors.New("statfs: stale handle") }
	f.u.ReleaseExpired(context.Background())
	if !f.kept(t, newest) || !f.kept(t, elsewhere) {
		t.Error("an unreadable free-space figure released an original: no answer is not a breach")
	}
}

// With the evidence source failing - or the evidence unreadable altogether - nothing is released
// early: every original past its window is held to the ceiling, and that is said at warn.
func TestUndoRetain_AnUnreachableSourceHoldsToTheCeiling(t *testing.T) {
	t.Run("the source's newest poll failed", func(t *testing.T) {
		f := newRetainFixture(t, retainCfg)
		f.poll(t, 0, "request-failed")
		r := f.retain(t, "film.mkv", 30*time.Hour)

		rep := f.u.ReleaseExpired(context.Background())
		if !f.kept(t, r) || rep.HeldPastWindow != 1 {
			t.Fatalf("an original was released while the evidence source could not be read (report %+v)", rep)
		}
		if !f.warned("request-failed") {
			t.Errorf("no warn record says the evidence source is failing:\n%s", f.logs.String())
		}

		f.now = f.now.Add(retainCeiling * time.Hour)
		rep = f.u.ReleaseExpired(context.Background())
		if f.kept(t, r) || rep.ReleasedCeiling != 1 {
			t.Errorf("past the ceiling with the source still failing, the original was not released (report %+v)", rep)
		}
	})
	t.Run("the recorded sessions cannot be read", func(t *testing.T) {
		f := newRetainFixture(t, retainCfg)
		r := f.retain(t, "film.mkv", 30*time.Hour)
		f.play(t, r, 1, "a")
		f.u.Store = unreadableEvidence{f.sql}

		rep := f.u.ReleaseExpired(context.Background())
		if !f.kept(t, r) {
			t.Fatal("an original was released while the playback evidence could not be read")
		}
		if rep.EvidenceUnread == "" || !f.warned("could not be read") {
			t.Errorf("the unreadable evidence was not reported (report %+v):\n%s", rep, f.logs.String())
		}
		f.now = f.now.Add(retainCeiling * time.Hour)
		if rep = f.u.ReleaseExpired(context.Background()); f.kept(t, r) || rep.ReleasedCeiling != 1 {
			t.Errorf("past the ceiling the original was not released (report %+v)", rep)
		}
	})
}

// unreadableEvidence is the ledger with its recorded sessions unreadable.
type unreadableEvidence struct{ store.Store }

func (unreadableEvidence) PlaybackEvidence(context.Context) ([]store.PlaybackSession, error) {
	return nil, errors.New("database is locked")
}

// Off - undo_retain_until_played unset, the default - the window closes exactly as it always did:
// an unplayed original is released when its window closes, and the evidence is not read at all.
func TestUndoRetain_OffReleasesAtTheWindowAsBefore(t *testing.T) {
	f := newRetainFixture(t, func(root string) config.Config {
		c := undoCfg(root, 1)
		c.PlaybackSource = config.PlaybackSourceTautulli // evidence collected, retention not asked for
		return c
	})
	r := f.retain(t, "film.mkv", 2*time.Hour)
	f.play(t, r, 0.1, "a")
	f.u.Store = unreadableEvidence{f.sql}

	rep := f.u.ReleaseExpired(context.Background())

	if f.kept(t, r) {
		t.Fatal("with undo_retain_until_played unset, an original was held past its undo window")
	}
	if rep.Released != 1 || rep.HeldPastWindow != 0 || rep.ReleasedPlayed+rep.ReleasedCeiling+rep.ReleasedFloor != 0 ||
		rep.EvidenceUnread != "" {
		t.Errorf("report = %+v, want exactly the window's own release", rep)
	}
}
