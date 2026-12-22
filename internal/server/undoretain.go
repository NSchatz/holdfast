package server

import (
	"context"
	"strings"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// undoRetentionDTO is GET /api/summary's `undo_retention` block: what undo_retain_until_played
// is holding past the undo window, and whether the evidence it waits on is being read
// (docs/undo.md#retain-until-played). The whole block is null while the retention is off.
//
// The held originals are already inside bytes_held_by_undo_window; these two figures say how much
// of it is there only because the retention kept it past its window. Each figure is null where it
// could not be read, never 0.
type undoRetentionDTO struct {
	// UntilPlayedFraction, CeilingHours and MinFreeGB are the three keys as this daemon runs them.
	UntilPlayedFraction float64 `json:"until_played_fraction"`
	CeilingHours        int     `json:"ceiling_hours"`
	MinFreeGB           int     `json:"min_free_gb"`
	// OriginalsHeldPastWindow and BytesHeldPastWindow are the live retentions whose window has
	// closed, and their bytes.
	OriginalsHeldPastWindow *int64 `json:"originals_held_past_window"`
	BytesHeldPastWindow     *int64 `json:"bytes_held_past_window"`
	// EvidenceSource is playback_source. EvidenceCoveredThrough is when the newest poll that
	// read its history to the end began, and EvidenceLastFailure the class the newest poll failed
	// with; each null until it exists. While the source is failing or has never been read to its
	// end, nothing past its window is released before the ceiling except by a playback already
	// recorded or by the floor.
	EvidenceSource         string  `json:"evidence_source"`
	EvidenceCoveredThrough *int64  `json:"evidence_covered_through"`
	EvidenceLastFailure    *string `json:"evidence_last_failure"`
}

// undoRetention reads the block, or returns nil when undo_retain_until_played is not written. A
// read that fails is logged and leaves its figures null; it never fails the summary.
func (s *Server) undoRetention(ctx context.Context, now time.Time) *undoRetentionDTO {
	if !s.cfg.UndoRetainEnabled() {
		return nil
	}
	d := &undoRetentionDTO{
		UntilPlayedFraction: s.cfg.UndoRetainUntilPlayed,
		CeilingHours:        int(s.cfg.UndoRetainCeiling().Hours()),
		MinFreeGB:           s.cfg.UndoRetainMinFreeGB,
		EvidenceSource:      strings.TrimSpace(s.cfg.PlaybackSource),
	}
	if rows, err := s.reads().ListRetained(ctx); err != nil {
		s.log.Warn("undo retention held-past-window read failed (reported as unavailable)", "err", err)
	} else {
		n, b := store.HeldPastWindow(rows, now.Unix())
		d.OriginalsHeldPastWindow, d.BytesHeldPastWindow = &n, &b
	}
	poll, ok, err := s.reads().PlaybackPollOf(ctx, d.EvidenceSource)
	switch {
	case err != nil:
		s.log.Warn("undo retention evidence-state read failed (reported as unavailable)", "err", err)
	case ok:
		if poll.CoveredThrough > 0 {
			covered := poll.CoveredThrough
			d.EvidenceCoveredThrough = &covered
		}
		if poll.LastFailure != "" {
			failure := poll.LastFailure
			d.EvidenceLastFailure = &failure
		}
	}
	return d
}

// undoKeptDTO is GET /api/summary's `undo_kept_without_copy` block: the originals that outlived
// their undo window because the copy each was swapped for is not there to take its place
// (docs/undo.md#the-copy-is-looked-at-first). Each waits for a person, or for its copy. They are inside
// bytes_held_by_undo_window.
type undoKeptDTO struct {
	CopyMissing      int64 `json:"copy_missing"`
	CopyMissingBytes int64 `json:"copy_missing_bytes"`
	CopyDamaged      int64 `json:"copy_damaged"`
	CopyDamagedBytes int64 `json:"copy_damaged_bytes"`
}

func (s *Server) undoKept(ctx context.Context) *undoKeptDTO {
	rows, err := s.reads().ListRetained(ctx)
	if err != nil {
		s.log.Warn("kept originals read failed (reported as unavailable)", "err", err)
		return nil
	}
	var d undoKeptDTO
	d.CopyMissing, d.CopyMissingBytes = store.KeptWithoutCopy(rows, store.KeptCopyMissing)
	d.CopyDamaged, d.CopyDamagedBytes = store.KeptWithoutCopy(rows, store.KeptCopyDamaged)
	return &d
}
