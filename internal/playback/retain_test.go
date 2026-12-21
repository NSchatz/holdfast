package playback

import (
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// RetentionVerdict releases only on a session past the fraction, reads the end margin as Derive
// does, reads a session with no offset or no duration as nothing, and never releases a stall.
func TestRetentionVerdict(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).Unix()
	dur := int64(8_700_000)
	at := func(off int64, client string) store.PlaybackSession {
		o, d := off, dur
		return store.PlaybackSession{OffsetMS: &o, DurationMS: &d, Client: client, StartedAt: now - 3600}
	}
	rules := RulesFor(&config.Config{})
	for _, tc := range []struct {
		name     string
		sessions []store.PlaybackSession
		fraction float64
		release  bool
	}{
		{"no session", nil, 0.5, false},
		{"exactly at the fraction", []store.PlaybackSession{at(dur/2, "a")}, 0.5, true},
		{"just below it", []store.PlaybackSession{at(dur/2-1000, "a")}, 0.5, false},
		{"inside the end margin", []store.PlaybackSession{at(dur-EndMargin.Milliseconds(), "a")}, 1, true},
		{"no offset", []store.PlaybackSession{{DurationMS: &dur, StartedAt: now}}, 0.1, false},
		{"no duration", []store.PlaybackSession{{OffsetMS: &dur, StartedAt: now}}, 0.1, false},
		{"a stall beside a play-through",
			[]store.PlaybackSession{at(dur, "a"), at(2_000_000, "b"), at(2_040_000, "c")}, 0.9, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RetentionVerdict(tc.sessions, tc.fraction, rules, now); got.Release != tc.release {
				t.Errorf("Release = %v (%+v), want %v", got.Release, got, tc.release)
			}
		})
	}
}
