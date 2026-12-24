package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/event"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// testRef is the reference a test's notify_url is pretended to have come from. The
// notifier only ever gets a RESOLVED value plus the reference it was resolved from, so a
// test supplies both.
func testRef(t *testing.T) secret.Ref {
	t.Helper()
	ref, err := secret.ParseRef("notify_url", "file:/run/secrets/holdfast-notify")
	if err != nil {
		t.Fatalf("ParseRef: %v", err)
	}
	return ref
}

// newWithSink builds a Notifier whose send captures messages on a channel.
func newWithSink(t *testing.T, url string) (*Notifier, chan string) {
	t.Helper()
	sink := make(chan string, 16)
	n := New(testRef(t), secret.NewValue(url), discard())
	n.send = func(u, msg string) error {
		if u != url {
			t.Errorf("send called with url %q, want %q", u, url)
		}
		sink <- msg
		return nil
	}
	return n, sink
}

func recv(t *testing.T, sink chan string, within time.Duration) (string, bool) {
	t.Helper()
	select {
	case m := <-sink:
		return m, true
	case <-time.After(within):
		return "", false
	}
}

func TestNotify_PerFileFailure(t *testing.T) {
	n, sink := newWithSink(t, "generic://example")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	n.Observe(event.Event{Status: store.Failed, Path: "/lib/broken.mkv"})

	msg, ok := recv(t, sink, 2*time.Second)
	if !ok {
		t.Fatal("no failure notification sent")
	}
	if !strings.Contains(msg, "/lib/broken.mkv") || !strings.Contains(msg, "FAILED") {
		t.Fatalf("failure message unexpected: %q", msg)
	}
}

// doneEvent builds the Done event the engine emits for a swap that reclaimed n bytes.
// Since TRANSCODE-13 the reclaimed figure is DERIVED from the two recorded sizes
// rather than carried as its own field, so a test has to state both - which is the
// point: the ledger and the event can no longer disagree about it.
func doneEvent(reclaimed int64) event.Event {
	src, out := reclaimed+1000, int64(1000)
	return event.Event{
		Status:  store.Done,
		Outcome: &store.Outcome{SourceBytes: &src, OutputBytes: &out},
	}
}

func TestNotify_ScanSummary(t *testing.T) {
	n, sink := newWithSink(t, "generic://example")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	n.ScanStarted()
	n.Observe(doneEvent(3 * 1024 * 1024))
	n.Observe(doneEvent(1 * 1024 * 1024))
	n.Observe(event.Event{Status: store.Skipped})
	n.Observe(event.Event{Status: store.Failed, Path: "/x"}) // also fires a per-file msg
	n.ScanFinished()

	// Drain up to a few messages; find the summary.
	var summary string
	deadline := time.After(2 * time.Second)
	for summary == "" {
		select {
		case m := <-sink:
			if strings.Contains(m, "scan complete") {
				summary = m
			}
		case <-deadline:
			t.Fatal("no scan summary sent")
		}
	}
	for _, want := range []string{"2 transcoded", "4.0 MiB reclaimed", "1 skipped", "1 failed"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q missing %q", summary, want)
		}
	}
}

// A hold that cut a scan short leaves the library unfinished, so its summary carries the same
// figures and never says that the scan is complete.
func TestNotify_AScanThatAHoldCutShortIsNotCalledComplete(t *testing.T) {
	n, sink := newWithSink(t, "generic://example")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	const hold = "outside run window 01:00-05:00"
	n.ScanStarted()
	n.Observe(doneEvent(3 * 1024 * 1024))
	n.Observe(event.Event{Status: store.Skipped})
	n.ScanHeld(hold)
	msg, ok := recv(t, sink, 2*time.Second)
	if !ok {
		t.Fatal("no summary of the scan that was cut short")
	}
	for _, want := range []string{hold, "1 transcoded (3.0 MiB reclaimed)", "1 skipped", "0 failed", "starts by itself"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the summary %q does not say %q", msg, want)
		}
	}
	if strings.Contains(msg, "complete") {
		t.Errorf("the summary calls an unfinished scan complete: %q", msg)
	}

	// The figures are of one scan: the next starts from zero, and a scan in which nothing
	// happened sends nothing, held or not.
	n.ScanStarted()
	n.ScanHeld(hold)
	n.ScanStarted()
	n.Observe(event.Event{Status: store.Skipped})
	n.ScanFinished()
	msg, ok = recv(t, sink, 2*time.Second)
	if want := "transcode scan complete: 0 transcoded (0 B reclaimed), 1 skipped, 0 failed"; !ok || msg != want {
		t.Errorf("the next summary is %q, want %q", msg, want)
	}
}

// TestNotify_TheTwoSwapOutcomesAreReportedAsThemselves is this surface's half of the
// rule that a job parked indeterminate, or one applied despite an error, is reported AS
// THE STATE IT IS IN. The pre-existing failure message ends "(source left untouched)",
// which on either of these would be the exact false comfort the phase exists to remove -
// so neither is ever folded into the failed tally or the failed message.
func TestNotify_TheTwoSwapOutcomesAreReportedAsThemselves(t *testing.T) {
	n, sink := newWithSink(t, "generic://example")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	n.ScanStarted()
	n.Observe(event.Event{
		Status:  store.Indeterminate,
		Path:    "/lib/parked.mkv",
		Outcome: &store.Outcome{Reason: "the storage is non-local (nfs)"},
	})
	n.Observe(event.Event{
		Status:  store.AppliedDespiteError,
		Path:    "/lib/applied.mkv",
		Outcome: &store.Outcome{Reason: "the rename took effect despite reporting an error"},
	})

	var parked, applied string
	deadline := time.After(2 * time.Second)
	for parked == "" || applied == "" {
		select {
		case m := <-sink:
			switch {
			case strings.Contains(m, "/lib/parked.mkv"):
				parked = m
			case strings.Contains(m, "/lib/applied.mkv"):
				applied = m
			}
		case <-deadline:
			t.Fatalf("missing notification (parked=%q applied=%q)", parked, applied)
		}
	}
	if !strings.Contains(parked, "PARKED") || !strings.Contains(parked, "could not establish") {
		t.Errorf("the parked job was not reported as parked: %q", parked)
	}
	if strings.Contains(parked, "source left untouched") || strings.Contains(parked, "FAILED") {
		t.Errorf("a parked job was reported as a failure that left the source intact: %q", parked)
	}
	if !strings.Contains(applied, "took effect") {
		t.Errorf("the applied job was not reported as applied: %q", applied)
	}
	if strings.Contains(applied, "source left untouched") {
		t.Errorf("an applied swap was reported as leaving the source untouched: %q", applied)
	}

	// The scan summary counts them separately, and does not disturb the sentence an
	// operator has been reading for four phases.
	n.ScanFinished()
	var summary string
	deadline = time.After(2 * time.Second)
	for summary == "" {
		select {
		case m := <-sink:
			if strings.Contains(m, "scan complete") {
				summary = m
			}
		case <-deadline:
			t.Fatal("no scan summary sent")
		}
	}
	for _, want := range []string{"0 transcoded", "0 failed", "1 PARKED", "1 applied despite a reported error"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q missing %q", summary, want)
		}
	}
}

func TestNotify_DisabledSendsNothing(t *testing.T) {
	n, sink := newWithSink(t, "") // empty URL disables
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	if n.Enabled() {
		t.Fatal("empty URL must be disabled")
	}
	n.Observe(event.Event{Status: store.Failed, Path: "/x"})
	n.ScanStarted()
	n.Observe(doneEvent(100))
	n.ScanFinished()

	if _, ok := recv(t, sink, 300*time.Millisecond); ok {
		t.Fatal("disabled notifier sent a message")
	}
}

// syncBuf is a concurrency-safe io.Writer for capturing log output.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// AC-8: an outbound notification that fails names the key and its reference and carries
// neither the resolved value nor any credential-bearing component of the destination -
// not even its scheme, which in a shoutrrr URL is the only part that never carries one but
// is also the part that identifies which third party a failure was sent to. shoutrrr's own
// error quotes the raw URL verbatim, so the notifier must report the REFERENCE instead.
// The fail-open behaviour is unchanged: the error is swallowed, never propagated.
func TestNotify_AC8_SendFailureNamesTheReferenceAndNeverTheURL(t *testing.T) {
	const secretURL = "discord://SUPERSECRETTOKEN@channel12345"
	buf := &syncBuf{}
	n := New(testRef(t), secret.NewValue(secretURL), slog.New(slog.NewTextHandler(buf, nil)))
	// Simulate shoutrrr: its error embeds the raw URL verbatim.
	n.send = func(u, msg string) error {
		return fmt.Errorf("sending message via service at %q: connection refused", u)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	n.Observe(event.Event{Status: store.Failed, Path: "/lib/x.mkv"})

	// Wait for the log line to appear.
	deadline := time.After(2 * time.Second)
	for !strings.Contains(buf.String(), "notification send failed") {
		select {
		case <-deadline:
			t.Fatal("no failure log line appeared")
		case <-time.After(10 * time.Millisecond):
		}
	}
	logged := buf.String()
	if strings.Contains(logged, "SUPERSECRETTOKEN") {
		t.Fatalf("credential leaked into logs:\n%s", logged)
	}
	if strings.Contains(logged, secretURL) {
		t.Fatalf("raw notify_url leaked into logs:\n%s", logged)
	}
	if strings.Contains(logged, "discord") {
		t.Fatalf("the destination's scheme still names the third party the message went to:\n%s", logged)
	}
	if !strings.Contains(logged, "notify_url (file:/run/secrets/holdfast-notify)") {
		t.Fatalf("expected the key and its reference in the failure line; got:\n%s", logged)
	}
}

// AC-8: the label a failure is allowed to print is the key plus its reference, and an
// unconfigured key degrades to the bare key rather than to an empty parenthesis.
func TestNotify_AC8_LabelIsTheKeyAndItsReferenceOnly(t *testing.T) {
	ref, err := secret.ParseRef("notify_url", "cmd:/usr/local/bin/fetch-notify-url --json")
	if err != nil {
		t.Fatalf("ParseRef: %v", err)
	}
	if got, want := label(ref), "notify_url (cmd:/usr/local/bin/fetch-notify-url --json)"; got != want {
		t.Errorf("label = %q, want %q", got, want)
	}
	if got, want := label(secret.Ref{}), ""; got != want {
		t.Errorf("label of an unconfigured ref = %q, want %q", got, want)
	}
	unset, err := secret.ParseRef("notify_url", "")
	if err != nil {
		t.Fatalf("ParseRef(empty): %v", err)
	}
	if got, want := label(unset), "notify_url"; got != want {
		t.Errorf("label of an unset key = %q, want %q", got, want)
	}
}

func TestNotify_SendErrorNeverCrashesAndKeepsGoing(t *testing.T) {
	var calls atomic.Int32
	n := New(testRef(t), secret.NewValue("generic://example"), discard())
	first := make(chan struct{})
	n.send = func(u, msg string) error {
		if calls.Add(1) == 1 {
			close(first)
			return errors.New("simulated send failure")
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	// First send errors - must be swallowed, and the worker must keep running.
	n.Observe(event.Event{Status: store.Failed, Path: "/a"})
	<-first
	// A subsequent notification is still delivered (the loop survived the error).
	n.Observe(event.Event{Status: store.Failed, Path: "/b"})
	deadline := time.After(2 * time.Second)
	for calls.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("worker stopped after a send error")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
