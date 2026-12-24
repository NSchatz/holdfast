// Package notify sends best-effort notifications about holdfast activity
// (TRANSCODE-8) via shoutrrr - one service URL fans out to ntfy/Discord/Gotify/etc.
// It is strictly a side-channel: a send runs on a background goroutine (never on an
// engine worker, so a slow/hanging notification endpoint can never stall an encode),
// and a send failure is logged, never propagated - notifications can never crash the
// daemon or alter file handling. An empty service URL disables it entirely.
package notify

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/nicholas-fedor/shoutrrr"

	"github.com/NSchatz/holdfast/internal/event"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

// humanBytes renders a byte count in binary units for a human-readable summary.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// SendFunc delivers message to the shoutrrr service URL. Seam for tests; production
// uses shoutrrr.Send.
type SendFunc func(url, message string) error

// Notifier turns engine events into notifications: a message per failed file, and a
// summary per scan. Safe for concurrent Observe calls (engine workers).
type Notifier struct {
	url   secret.Value
	ref   secret.Ref
	label string // what a log line is allowed to say: the key and its reference
	log   *slog.Logger
	send  SendFunc

	ch chan string // outbound queue; enqueue is non-blocking (drop-and-log if full)

	mu    sync.Mutex
	tally tally
}

// label is what a failure is allowed to name: the configuration key and the REFERENCE it
// carries. A shoutrrr URL carries its credential in the URL itself - in the userinfo
// (discord://TOKEN@id), the host (slack://TOKEN-A/...), the path (gotify://host/TOKEN) or
// the query - so no part of the resolved URL is safe to log, not even its scheme, and the
// shoutrrr error string (which quotes the raw URL) must never reach the logs either. The
// reference names the secret without disclosing it, which is the whole point of it.
func label(ref secret.Ref) string {
	if !ref.Configured() {
		return ref.Key()
	}
	return ref.Key() + " (" + ref.String() + ")"
}

type tally struct {
	done, skipped, failed int
	// The two FILESYSTEM-1 outcomes are counted SEPARATELY and never folded into done
	// or failed. Folding either one in is the whole bug: a parked job reported as
	// "failed" tells an operator the source is fine, which is precisely what nobody
	// knows.
	indeterminate, appliedDespiteError int
	reclaimed                          int64
}

// New builds a Notifier for a RESOLVED shoutrrr service URL and the reference it came
// from (secrets K1). An empty value disables it. The reference is kept for the failure
// path and the resolved URL is kept nowhere else: it is handed to send and never logged.
func New(ref secret.Ref, url secret.Value, log *slog.Logger) *Notifier {
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{
		url:   url,
		ref:   ref,
		label: label(ref),
		log:   log,
		send:  func(u, m string) error { return shoutrrr.Send(u, m) },
		ch:    make(chan string, 64),
	}
}

// Enabled reports whether a service URL was resolved.
func (n *Notifier) Enabled() bool { return !n.url.Empty() }

// Run drains the outbound queue until ctx is cancelled, sending each message
// best-effort. Start it once in a goroutine before serving. A no-op sender loop when
// disabled (nothing is ever enqueued). On shutdown (ctx cancelled) it returns
// immediately WITHOUT flushing the buffer - a best-effort side-channel must not
// block shutdown on a slow endpoint, so an unsent message at stop is dropped.
func (n *Notifier) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-n.ch:
			if err := n.send(n.url.Expose(), msg); err != nil {
				// Best-effort: a notification failure must never crash or block the
				// daemon - log and move on, and the existing fail-open behaviour is
				// unchanged. CRUCIAL: never log err (nor the resolved URL) - the
				// shoutrrr error quotes the raw service URL, which IS the credential.
				// Log the key and its reference, which name the secret without
				// disclosing it or any credential-bearing part of the destination.
				n.log.Warn("notification send failed (ignored - check the notify endpoint)", "key", n.label)
			}
		}
	}
}

// enqueue hands a message to Run without blocking; if the buffer is full the message
// is dropped (logged) rather than stalling the caller (an engine worker).
func (n *Notifier) enqueue(msg string) {
	if !n.Enabled() {
		return
	}
	select {
	case n.ch <- msg:
	default:
		n.log.Warn("notification queue full - dropping message", "msg", msg)
	}
}

// Observe implements event.Observer. It tallies terminal outcomes for the scan
// summary and fires an immediate message on a failure. Non-blocking.
func (n *Notifier) Observe(ev event.Event) {
	switch ev.Status {
	case store.Done:
		n.mu.Lock()
		n.tally.done++
		n.tally.reclaimed += ev.BytesReclaimed()
		n.mu.Unlock()
	case store.Skipped:
		n.mu.Lock()
		n.tally.skipped++
		n.mu.Unlock()
	case store.Failed:
		n.mu.Lock()
		n.tally.failed++
		n.mu.Unlock()
		// The failure REASON now rides on the event (TRANSCODE-13), so the notification
		// can finally say what went wrong instead of sending an operator to the logs to
		// find out. It is still best-effort: an event with no recorded reason (there is
		// no such path in the engine today) degrades to the bare message rather than
		// printing an empty parenthetical.
		msg := fmt.Sprintf("holdfast: FAILED to transcode %s (source left untouched)", ev.Path)
		if ev.Outcome != nil && ev.Outcome.Reason != "" {
			msg = fmt.Sprintf("holdfast: FAILED to transcode %s: %s (source left untouched)", ev.Path, ev.Outcome.Reason)
		}
		n.enqueue(msg)

	// The two FILESYSTEM-1 outcomes are reported as themselves and NEVER folded into
	// the failed tally: a notification saying "failed, source left untouched" is
	// exactly the false comfort this phase exists to remove, and one saying "done"
	// would be worse. They are the two messages on this surface that actually want an
	// operator's attention, so they are sent immediately rather than waiting for the
	// scan summary.
	case store.Indeterminate:
		n.mu.Lock()
		n.tally.indeterminate++
		n.mu.Unlock()
		n.enqueue(fmt.Sprintf(
			"holdfast: PARKED %s - the swap failed and holdfast could not establish whether it was applied%s. "+
				"Both files are intact and nothing will be re-attempted until you resolve it (holdfast resolve).",
			ev.Path, reasonSuffix(ev)))

	case store.AppliedDespiteError:
		n.mu.Lock()
		n.tally.appliedDespiteError++
		n.mu.Unlock()
		n.enqueue(fmt.Sprintf(
			"holdfast: %s - the swap reported an error but the rename took effect%s. "+
				"The file at that path is the replacement; nothing will be re-attempted.",
			ev.Path, reasonSuffix(ev)))
	}
}

// reasonSuffix renders an event's recorded reason as a parenthetical, or nothing when
// none was recorded - never an empty pair of brackets.
func reasonSuffix(ev event.Event) string {
	if ev.Outcome == nil || ev.Outcome.Reason == "" {
		return ""
	}
	return ": " + ev.Outcome.Reason
}

// ScanStarted resets the per-scan tally. Call at the start of each scan.
func (n *Notifier) ScanStarted() {
	n.mu.Lock()
	n.tally = tally{}
	n.mu.Unlock()
}

// ScanFinished emits a per-scan summary (unless nothing happened) and resets the
// tally. Call when a scan completes.
func (n *Notifier) ScanFinished() { n.summarise("transcode scan complete", "") }

// ScanHeld is ScanFinished for a scan that a hold cut short: the same figures, in a message
// that names the hold and does not call the library done.
func (n *Notifier) ScanHeld(hold string) {
	n.summarise("transcode scan on hold ("+hold+")", ". The rest waits and starts by itself when the hold ends.")
}

// summarise emits the figures since the scan started between what and next (unless nothing
// happened) and resets the tally.
func (n *Notifier) summarise(what, next string) {
	n.mu.Lock()
	t := n.tally
	n.tally = tally{}
	n.mu.Unlock()

	if t.done == 0 && t.skipped == 0 && t.failed == 0 && t.indeterminate == 0 && t.appliedDespiteError == 0 {
		return // nothing to report
	}
	msg := fmt.Sprintf(
		"%s: %d transcoded (%s reclaimed), %d skipped, %d failed",
		what, t.done, humanBytes(t.reclaimed), t.skipped, t.failed)
	// Appended rather than folded in, and only when non-zero, so the sentence an
	// operator has read for four phases keeps meaning exactly what it meant.
	if t.indeterminate > 0 {
		msg += fmt.Sprintf(", %d PARKED (outcome unknown, awaiting your determination)", t.indeterminate)
	}
	if t.appliedDespiteError > 0 {
		msg += fmt.Sprintf(", %d applied despite a reported error", t.appliedDespiteError)
	}
	n.enqueue(msg + next)
}
