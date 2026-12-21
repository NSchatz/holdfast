package config

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Retention past the undo window (docs/undo.md#retain-until-played, issue #200 proposal E).
//
// The undo window releases a retained original when undo_window_hours runs out, whatever has
// happened to the file swapped in over it. A replacement that passed every gate can still fail
// real players, and the first failed playback can come days after the window closed. With
// undo_retain_until_played written, an original whose window has closed is kept until the
// playback evidence (playback_source) records a session on the swapped file past that fraction
// of its duration, or until undo_retain_ceiling_hours after the swap, whichever comes first; and
// while free space on its filesystem is below undo_retain_min_free_gb the oldest such originals
// are released first. All of it is off until undo_retain_until_played is written.
const (
	undoRetainPlayedKey  = "undo_retain_until_played"
	undoRetainCeilingKey = "undo_retain_ceiling_hours"
	undoRetainFloorKey   = "undo_retain_min_free_gb"
)

// DefaultUndoRetainCeilingHours is undo_retain_ceiling_hours when it is not written: 30 days.
// In issue #200 the first failed playback came three days after the swap and the operator heard
// of it four weeks later; a month covers both and still ends, so a file nobody watches does not
// hold its original for ever.
const DefaultUndoRetainCeilingHours = 30 * 24

// ErrUndoRetention is the class of every refusal of the three keys above, so a caller can tell a
// misconfigured retention from any other refusal with errors.Is. Each refusal names the keys.
var ErrUndoRetention = errors.New("undo retention past the window is misconfigured")

// UndoRetainEnabled reports whether a retained original outlives its undo window until it has
// been played (undo_retain_until_played written and above 0).
func (c *Config) UndoRetainEnabled() bool { return c.UndoRetainUntilPlayed > 0 }

// UndoRetainCeiling is how long after the swap a retained original is held at most while the
// retention is on, 0 when it is off. A value of 0 or less never reaches here from a file
// (Validate refuses it with the retention on); one constructed in code reads as the default.
func (c *Config) UndoRetainCeiling() time.Duration {
	if !c.UndoRetainEnabled() {
		return 0
	}
	h := c.UndoRetainCeilingHours
	if h <= 0 {
		h = DefaultUndoRetainCeilingHours
	}
	return time.Duration(h) * time.Hour
}

// UndoRetainMinFreeBytes is undo_retain_min_free_gb in bytes, 0 when the floor is off. A value
// too large to express in bytes reads as every byte there is, which releases every original held
// past its window rather than wrapping to a floor nobody wrote.
func (c *Config) UndoRetainMinFreeBytes() uint64 {
	if !c.UndoRetainEnabled() || c.UndoRetainMinFreeGB <= 0 {
		return 0
	}
	if uint64(c.UndoRetainMinFreeGB) > math.MaxUint64>>30 {
		return math.MaxUint64
	}
	return uint64(c.UndoRetainMinFreeGB) << 30
}

// validateUndoRetain refuses a fraction outside (0,1], a negative ceiling or floor, and - with
// the retention on - a configuration that cannot honour it: no undo window to extend, no playback
// evidence to read, or a ceiling shorter than the window it is meant to outlast. A floor written
// with the retention off is refused too: it would read as a guard that is not there.
func (c *Config) validateUndoRetain() error {
	// Written as "not inside the range", so a NaN, which compares false both ways, is refused.
	if f := c.UndoRetainUntilPlayed; f != 0 && !(f > 0 && f <= 1) {
		return fmt.Errorf("%w: %s %g out of range: it is the fraction of the swapped file a playback must "+
			"pass before the original is released, above 0 and at most 1 (unset or 0 keeps the undo window "+
			"as it is)", ErrUndoRetention, undoRetainPlayedKey, f)
	}
	if c.UndoRetainCeilingHours < 0 {
		return fmt.Errorf("%w: %s %d must be >= 0 (0 means the default of %d)", ErrUndoRetention,
			undoRetainCeilingKey, c.UndoRetainCeilingHours, DefaultUndoRetainCeilingHours)
	}
	if c.UndoRetainMinFreeGB < 0 {
		return fmt.Errorf("%w: %s %d must be >= 0 (0 is no floor)", ErrUndoRetention,
			undoRetainFloorKey, c.UndoRetainMinFreeGB)
	}
	if !c.UndoRetainEnabled() {
		if c.UndoRetainMinFreeGB > 0 {
			return fmt.Errorf("%w: %s is %d but %s is not set, so nothing is held past the undo window and the "+
				"floor guards nothing; set %s, or remove %s", ErrUndoRetention, undoRetainFloorKey,
				c.UndoRetainMinFreeGB, undoRetainPlayedKey, undoRetainPlayedKey, undoRetainFloorKey)
		}
		return nil
	}
	if !c.UndoEnabled() {
		return fmt.Errorf("%w: %s is set but undo_window_hours is 0, so no original is retained for it to "+
			"keep; set undo_window_hours (e.g. 24) or remove %s", ErrUndoRetention, undoRetainPlayedKey,
			undoRetainPlayedKey)
	}
	if !c.PlaybackEnabled() {
		return fmt.Errorf("%w: %s is set but %s is not, so no playback could ever be recorded and every "+
			"original would be held to %s; set %s: %s (with tautulli_url and tautulli_api_key) or remove %s",
			ErrUndoRetention, undoRetainPlayedKey, playbackSourceKey, undoRetainCeilingKey, playbackSourceKey,
			PlaybackSourceTautulli, undoRetainPlayedKey)
	}
	if ceiling := c.UndoRetainCeiling(); ceiling < c.UndoWindow() {
		return fmt.Errorf("%w: %s %d is shorter than undo_window_hours %d; the ceiling is how long an original "+
			"is held past its window at most, so it must be at least the window", ErrUndoRetention,
			undoRetainCeilingKey, int(ceiling.Hours()), c.UndoWindowHours)
	}
	return nil
}

// undoRetainNotice is the startup statement of what the retention holds and for how long, or ""
// when it is off: holding originals past the window is space the operator is choosing not to get
// back yet, and it is said where the window itself is said.
func (c *Config) undoRetainNotice() string {
	if !c.UndoRetainEnabled() {
		return ""
	}
	floor := "no free-space floor (undo_retain_min_free_gb is 0)"
	if c.UndoRetainMinFreeGB > 0 {
		floor = fmt.Sprintf("released oldest first while a filesystem has less than %d GiB free (%s)",
			c.UndoRetainMinFreeGB, undoRetainFloorKey)
	}
	return fmt.Sprintf("%s is %g: a retained original is NOT released when its %dh undo window closes, but "+
		"when the playback evidence (%s) records a session on the swapped file past that fraction of it, or "+
		"%dh after the swap (%s), whichever comes first; %s. While the evidence source cannot be read, "+
		"originals are held to the ceiling, never released early. The space they hold is reported as "+
		"bytes_held_by_undo_window.", undoRetainPlayedKey, c.UndoRetainUntilPlayed, c.UndoWindowHours,
		playbackSourceKey, int(c.UndoRetainCeiling().Hours()), undoRetainCeilingKey, floor)
}
