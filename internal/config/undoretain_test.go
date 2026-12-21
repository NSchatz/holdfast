package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// retainOn is a configuration the retention past the undo window accepts: a window, playback
// evidence from a (synthetic) Tautulli, and the fraction.
const retainOn = "undo_window_hours: 24\n" + tautulliKeys + "playback_source: tautulli\n"

// Off by default: nothing written holds anything past the window, the ceiling reads its default
// only once the retention is on, and no notice is owed.
func TestUndoRetain_OffByDefault(t *testing.T) {
	cfg, err := loadHealthYAML(t, retainOn)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UndoRetainEnabled() || cfg.UndoRetainCeiling() != 0 || cfg.UndoRetainMinFreeBytes() != 0 {
		t.Errorf("a configuration that writes no undo_retain_until_played: enabled %v, ceiling %v, floor %d",
			cfg.UndoRetainEnabled(), cfg.UndoRetainCeiling(), cfg.UndoRetainMinFreeBytes())
	}
	for _, n := range cfg.Notices() {
		if strings.Contains(n, undoRetainPlayedKey) {
			t.Errorf("a notice about the retention is given with it off: %s", n)
		}
	}
}

func TestUndoRetain_KeysLoadAndDefault(t *testing.T) {
	cfg, err := loadHealthYAML(t, retainOn+"undo_retain_until_played: 0.75\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.UndoRetainEnabled() || cfg.UndoRetainUntilPlayed != 0.75 {
		t.Errorf("undo_retain_until_played: 0.75 loaded as enabled %v, %g", cfg.UndoRetainEnabled(), cfg.UndoRetainUntilPlayed)
	}
	if cfg.UndoRetainCeiling() != DefaultUndoRetainCeilingHours*time.Hour || DefaultUndoRetainCeilingHours != 720 {
		t.Errorf("default ceiling %v, want 720h", cfg.UndoRetainCeiling())
	}
	if cfg.UndoRetainMinFreeBytes() != 0 {
		t.Errorf("default floor %d bytes, want none", cfg.UndoRetainMinFreeBytes())
	}
	noticed := false
	for _, n := range cfg.Notices() {
		noticed = noticed || (strings.Contains(n, undoRetainPlayedKey) && strings.Contains(n, "720h"))
	}
	if !noticed {
		t.Errorf("no startup notice states the retention and its ceiling: %q", cfg.Notices())
	}

	cfg, err = loadHealthYAML(t, retainOn+"undo_retain_until_played: 1\nundo_retain_ceiling_hours: 24\nundo_retain_min_free_gb: 50\n")
	if err != nil {
		t.Fatalf("the edges (fraction 1, a ceiling equal to the window) were refused: %v", err)
	}
	if cfg.UndoRetainCeiling() != 24*time.Hour || cfg.UndoRetainMinFreeBytes() != 50<<30 {
		t.Errorf("loaded ceiling %v, floor %d", cfg.UndoRetainCeiling(), cfg.UndoRetainMinFreeBytes())
	}

	t.Setenv("HOLDFAST_UNDO_RETAIN_UNTIL_PLAYED", "0.5")
	if cfg, err = loadHealthYAML(t, retainOn); err != nil || cfg.UndoRetainUntilPlayed != 0.5 {
		t.Errorf("from the environment: %v, %+v", err, cfg)
	}
}

// Every refusal is an ErrUndoRetention that names the keys it is about.
func TestUndoRetain_RefusalsNameTheKeys(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       []string
	}{
		{"fraction above 1", retainOn + "undo_retain_until_played: 1.5\n",
			[]string{"undo_retain_until_played 1.5 out of range"}},
		{"fraction negative", retainOn + "undo_retain_until_played: -0.2\n",
			[]string{"undo_retain_until_played -0.2 out of range"}},
		{"fraction NaN", retainOn + "undo_retain_until_played: .nan\n",
			[]string{"undo_retain_until_played NaN out of range"}},
		{"no undo window", tautulliKeys + "playback_source: tautulli\nundo_retain_until_played: 0.9\n",
			[]string{"undo_retain_until_played is set but undo_window_hours is 0"}},
		{"no playback evidence", "undo_window_hours: 24\n" + tautulliKeys + "undo_retain_until_played: 0.9\n",
			[]string{"undo_retain_until_played is set but playback_source is not"}},
		{"ceiling shorter than the window", retainOn + "undo_retain_until_played: 0.9\nundo_retain_ceiling_hours: 23\n",
			[]string{"undo_retain_ceiling_hours 23 is shorter than undo_window_hours 24"}},
		{"ceiling negative", retainOn + "undo_retain_until_played: 0.9\nundo_retain_ceiling_hours: -1\n",
			[]string{"undo_retain_ceiling_hours -1 must be >= 0"}},
		{"floor negative", retainOn + "undo_retain_until_played: 0.9\nundo_retain_min_free_gb: -1\n",
			[]string{"undo_retain_min_free_gb -1 must be >= 0"}},
		{"floor without the retention", retainOn + "undo_retain_min_free_gb: 10\n",
			[]string{"undo_retain_min_free_gb is 10 but undo_retain_until_played is not set"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadHealthYAML(t, tc.yaml)
			if err == nil {
				t.Fatal("accepted")
			}
			if !errors.Is(err, ErrUndoRetention) {
				t.Errorf("the refusal is not an ErrUndoRetention: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the refusal %q does not say %q", err, w)
				}
			}
		})
	}
	// Whole numbers only, refused at load like every other whole-number key.
	for _, body := range []string{"undo_retain_ceiling_hours: 48.5\n", "undo_retain_min_free_gb: 1.5\n"} {
		if _, err := loadHealthYAML(t, retainOn+"undo_retain_until_played: 0.9\n"+body); err == nil ||
			!strings.Contains(err.Error(), "must be a whole number") {
			t.Errorf("%q: %v, want a whole-number refusal", strings.TrimSpace(body), err)
		}
	}
	// A daemon-level key: inside a library_roots entry it is refused, not silently ignored.
	if _, err := load(t, "library_roots:\n  - path: /mnt/tv\n    undo_retain_until_played: 0.9\n"); err == nil ||
		!strings.Contains(err.Error(), "DAEMON-level") {
		t.Errorf("undo_retain_until_played inside a root entry: %v", err)
	}
}
