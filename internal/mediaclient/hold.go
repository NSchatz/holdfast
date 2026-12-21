package mediaclient

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"time"
)

// HoldCacheTTL is how long one answer from a media server about what is being played is
// reused. A burst of jobs asking at once costs one request, and a swap never acts on an
// answer older than this.
const HoldCacheTTL = 2 * time.Second

// HoldFailureTTL is how long a FAILED question is reused. It is longer than HoldCacheTTL so
// that a Plex which accepts connections and never answers costs the workers one request
// timeout a minute rather than one per question; the price is that the hold comes back up to
// this long after Plex does. Jellyfin's hold uses the same two figures.
const HoldFailureTTL = 60 * time.Second

// HoldReason is why a file Plex is playing is held, as the engine's record states it.
const HoldReason = "the file is being played in Plex"

// JellyfinHoldReason is why a file Jellyfin is playing is held.
const JellyfinHoldReason = "the file is being played in Jellyfin"

// PlaySource is what a PlayHold asks: a media server that can say which files are being
// played, as holdfast sees them. Plex and Jellyfin are the two; the unexported methods keep
// the set closed, because the hold's records name what each one asked.
type PlaySource interface {
	// Name is the target's name in a record: plex or jellyfin.
	Name() string
	// Playing answers the files being played, as holdfast sees them. ok is false when the
	// server could not be asked or its answer could not be read, and class then says why.
	Playing(ctx context.Context) (files map[string]bool, class string, ok bool)
	// holdLabel is the server's name in a sentence, the request Playing sends, and the
	// reason a file it is playing is held.
	holdLabel() (display, attempted, reason string)
}

// PlayHold answers whether a file is being played in ONE media server right now, for the
// engine to hold that file's job and its swap while it is
// (docs/design/media-clients.md#play-hold). AnyHeld combines the holds of several servers.
//
// It FAILS OPEN, as the Tautulli pause does: when the server cannot be asked - refused, a
// non-2xx answer, an answer that does not parse, no answer in time - no file is held. That
// outage is one warn record, not one per file per poll: nothing more is said until the server
// has answered again.
type PlayHold struct {
	source PlaySource
	log    *slog.Logger
	ttl    time.Duration
	// failTTL is how long a failed question is reused (HoldFailureTTL outside a test).
	failTTL time.Duration
	now     func() time.Time

	mu      sync.Mutex
	at      time.Time
	asked   bool
	playing map[string]bool
	failing bool
}

// NewPlayHold builds the hold over one media server's client: a *Plex or a *Jellyfin. ttl <= 0
// uses HoldCacheTTL.
func NewPlayHold(source PlaySource, ttl time.Duration, log *slog.Logger) *PlayHold {
	return newPlayHold(source, ttl, log)
}

// AnyHeld is the engine's play hold over several servers' holds: a file is held when ANY of
// them is playing it, and the reason is the first one's to say so, in the order given. Each
// hold keeps its own cache and its own fail-open state, so one server's outage neither holds
// a file nor stops the other server's hold. With no holds it holds nothing.
func AnyHeld(holds ...*PlayHold) func(ctx context.Context, path string) (bool, string) {
	return func(ctx context.Context, path string) (bool, string) {
		for _, h := range holds {
			if held, why := h.Held(ctx, path); held {
				return true, why
			}
		}
		return false, ""
	}
}

func newPlayHold(source PlaySource, ttl time.Duration, log *slog.Logger) *PlayHold {
	if log == nil {
		log = slog.Default()
	}
	if ttl <= 0 {
		ttl = HoldCacheTTL
	}
	return &PlayHold{source: source, log: log, ttl: ttl, failTTL: HoldFailureTTL, now: time.Now}
}

// Held reports whether path (a file as holdfast sees it) is being played, and why it is held
// when it is. It matches the path a session names exactly, after the path map and cleaning;
// it resolves no symbolic link. Safe for concurrent callers: one of them asks the server and
// the rest reuse the answer.
func (h *PlayHold) Held(ctx context.Context, path string) (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reuse := h.ttl
	if h.failing {
		reuse = h.failTTL
	}
	if !h.asked || h.now().Sub(h.at) >= reuse {
		h.refresh(ctx)
	}
	if h.playing[filepath.Clean(path)] {
		_, _, reason := h.source.holdLabel()
		return true, reason
	}
	return false, ""
}

// refresh asks the server once and records the answer, or the fact that there was none.
func (h *PlayHold) refresh(ctx context.Context) {
	display, attempted, _ := h.source.holdLabel()
	files, class, ok := h.source.Playing(ctx)
	if ctx.Err() != nil {
		// The caller was cancelled mid-request. That is not an outage and not an answer, so
		// nothing is recorded and the next caller asks again.
		return
	}
	h.asked, h.at = true, h.now()
	if !ok {
		h.playing = nil
		if !h.failing {
			h.failing = true
			h.log.Warn("the "+display+" play hold could not ask "+display+" what is being played, so NO file "+
				"is held (the hold fails open); this is said once and not again until "+display+" answers",
				"target", h.source.Name(), "attempted", attempted, "failure", class,
				"next", "jobs and swaps proceed without the "+display+" play hold; it resumes when "+display+" answers")
		}
		return
	}
	if h.failing {
		h.failing = false
		h.log.Info("the "+display+" play hold is in force again: "+display+" answered", "target", h.source.Name())
	}
	h.playing = files
}
