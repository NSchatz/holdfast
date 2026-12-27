package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

// summaryWith answers GET /api/summary from a server running cfg over st.
func summaryWith(t *testing.T, cfg config.Config, st store.Store) map[string]json.RawMessage {
	t.Helper()
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	ctrl := NewController(ctx, func(context.Context) error { return nil }, discard())
	srv := New(ctx, cfg, secret.Value{}, secret.Value{}, st, ctrl, NewHub(st, ctrl, log), nil, log)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	resp, err := http.Get(ts.URL + "/api/summary")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/summary = %d:\n%s", resp.StatusCode, body)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	return out
}

// undo_retention is null while the retention is off, and with it on carries the keys, what is
// held past the window, and the evidence source's state - a failing source included.
func TestSummary_UndoRetentionBlock(t *testing.T) {
	st := emptyStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	for _, r := range []store.Retained{
		{SourcePath: "/lib/past.mkv", SwappedPath: "/lib/past.mkv", RetainedPath: "/lib/.holdfast-undo/a",
			SourceBytes: 300, RetainedAt: now - 7200, ExpiresAt: now - 3600},
		{SourcePath: "/lib/inside.mkv", SwappedPath: "/lib/inside.mkv", RetainedPath: "/lib/.holdfast-undo/b",
			SourceBytes: 1000, RetainedAt: now - 60, ExpiresAt: now + 3600},
	} {
		if err := st.Retain(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetPlaybackPoll(ctx, store.PlaybackPoll{Source: "tautulli", LastAttemptAt: now,
		LastFailure: "request-failed"}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{LibraryRoots: []string{t.TempDir()}, UndoWindowHours: 1, PlaybackSource: "tautulli"}
	if got := string(summaryWith(t, cfg, st)["undo_retention"]); got != "null" {
		t.Errorf("retention off: undo_retention = %s, want null", got)
	}

	cfg.UndoRetainUntilPlayed, cfg.UndoRetainCeilingHours, cfg.UndoRetainMinFreeGB = 0.9, 96, 20
	var block undoRetentionDTO
	if err := json.Unmarshal(summaryWith(t, cfg, st)["undo_retention"], &block); err != nil {
		t.Fatal(err)
	}
	if block.UntilPlayedFraction != 0.9 || block.CeilingHours != 96 || block.MinFreeGB != 20 || block.EvidenceSource != "tautulli" {
		t.Errorf("keys: %+v", block)
	}
	if block.OriginalsHeldPastWindow == nil || *block.OriginalsHeldPastWindow != 1 ||
		block.BytesHeldPastWindow == nil || *block.BytesHeldPastWindow != 300 {
		t.Errorf("held past the window: %v originals, %v bytes; want 1 and 300", block.OriginalsHeldPastWindow, block.BytesHeldPastWindow)
	}
	if block.EvidenceLastFailure == nil || *block.EvidenceLastFailure != "request-failed" || block.EvidenceCoveredThrough != nil {
		t.Errorf("evidence state: failure %v, covered %v; want request-failed and null", block.EvidenceLastFailure, block.EvidenceCoveredThrough)
	}
}

func TestSummary_KeptWithoutCopyBlock(t *testing.T) {
	st := emptyStore(t)
	for i, reason := range []store.KeptReason{store.KeptCopyMissing, store.KeptCopyDamaged, store.KeptCopyDamaged} {
		p := "/lib/" + string(rune('a'+i)) + ".mkv"
		if err := st.Retain(context.Background(), store.Retained{SourcePath: p, SwappedPath: p, RetainedPath: p + ".u",
			SourceBytes: 100, RetainedAt: 1, ExpiresAt: reason.Expiry()}); err != nil {
			t.Fatal(err)
		}
	}
	var got undoKeptDTO
	if err := json.Unmarshal(summaryWith(t, config.Config{}, st)["undo_kept_without_copy"], &got); err != nil {
		t.Fatal(err)
	}
	if want := (undoKeptDTO{1, 100, 2, 200}); got != want {
		t.Errorf("undo_kept_without_copy = %+v, want %+v", got, want)
	}
}

// unlisted is a ledger whose undo records cannot be read.
type unlisted struct{ *store.SQLite }

func (unlisted) ListRetained(context.Context) ([]store.Retained, error) {
	return nil, errors.New("disk I/O error")
}

// A ledger that cannot be read is no finding that nothing is kept.
func TestSummary_KeptWithoutCopyIsNullWhereItCannotBeRead(t *testing.T) {
	if got := string(summaryWith(t, config.Config{}, unlisted{emptyStore(t)})["undo_kept_without_copy"]); got != "null" {
		t.Errorf("undo_kept_without_copy = %s, want null", got)
	}
}
