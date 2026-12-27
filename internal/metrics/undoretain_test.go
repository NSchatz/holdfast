package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// The retention series are absent until SetUndoRetention (serve calls it only with
// undo_retain_until_played set), and then count the live retentions whose window has closed and
// their bytes - not those still inside it. No series names a file.
func TestMetrics_UndoRetentionSeries(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	now := time.Now().Unix()
	for _, r := range []store.Retained{
		{SourcePath: "/lib/past-a.mkv", SwappedPath: "/lib/past-a.mkv", RetainedPath: "/lib/.holdfast-undo/a",
			SourceBytes: 300, RetainedAt: now - 7200, ExpiresAt: now - 3600},
		{SourcePath: "/lib/past-b.mkv", SwappedPath: "/lib/past-b.mkv", RetainedPath: "/lib/.holdfast-undo/b",
			SourceBytes: 200, RetainedAt: now - 7200, ExpiresAt: now - 60},
		{SourcePath: "/lib/inside.mkv", SwappedPath: "/lib/inside.mkv", RetainedPath: "/lib/.holdfast-undo/c",
			SourceBytes: 1000, RetainedAt: now - 60, ExpiresAt: now + 3600},
	} {
		if err := st.Retain(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"holdfast_undo_originals_held_past_window ", "holdfast_bytes_held_past_undo_window "}

	m := New(st, nil)
	body := scrape(t, m)
	for _, n := range names {
		if strings.Contains(body, n) {
			t.Errorf("retention off: %s is published", n)
		}
	}
	m.SetUndoRetention(st)
	body = scrape(t, m)
	for _, want := range []string{"holdfast_undo_originals_held_past_window 2", "holdfast_bytes_held_past_undo_window 500",
		"holdfast_bytes_held_by_undo_window 1500"} {
		if !strings.Contains(body, want) {
			t.Errorf("the scrape does not carry %q", want)
		}
	}
	if strings.Contains(body, "/lib/") {
		t.Error("a retention series names a file")
	}
}

// The kept originals are published whatever the retention is set to, by reason, and a zero is a
// zero: an alert needs the series to be there.
func TestMetrics_KeptWithoutCopySeries(t *testing.T) {
	st := openStore(t)
	m := New(st, nil)
	m.SetUndoKept(st)
	if body := scrape(t, m); !strings.Contains(body, `holdfast_undo_originals_kept_without_copy{reason="copy-missing"} 0`) {
		t.Errorf("no series before anything is kept:\n%s", body)
	}
	if err := st.Retain(context.Background(), store.Retained{SourcePath: "/lib/a.mkv", SwappedPath: "/lib/a.mkv", RetainedPath: "/lib/.holdfast-undo/a",
		SourceBytes: 300, RetainedAt: 1, ExpiresAt: store.KeptCopyDamaged.Expiry()}); err != nil {
		t.Fatal(err)
	}
	body := scrape(t, m)
	for _, want := range []string{`holdfast_undo_originals_kept_without_copy{reason="copy-damaged"} 1`,
		`holdfast_bytes_kept_without_copy{reason="copy-damaged"} 300`, `holdfast_undo_originals_kept_without_copy{reason="copy-missing"} 0`} {
		if !strings.Contains(body, want) {
			t.Errorf("the scrape does not carry %q", want)
		}
	}
}

// unlisted is a ledger whose undo records cannot be read.
type unlisted struct{ store.Store }

func (unlisted) ListRetained(context.Context) ([]store.Retained, error) {
	return nil, errors.New("disk I/O error")
}

// A ledger that cannot be read publishes no 0, and takes no other series with it.
func TestMetrics_KeptWithoutCopyIsAbsentWhereItCannotBeRead(t *testing.T) {
	st := openStore(t)
	m := New(st, nil)
	m.SetUndoKept(unlisted{st})
	if body := scrape(t, m); strings.Contains(body, "kept_without_copy{") || !strings.Contains(body, "holdfast_files_total") {
		t.Errorf("a failed read published a figure, or took the others with it:\n%s", body)
	}
}
