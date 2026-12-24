package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/event"
	"github.com/NSchatz/holdfast/internal/metrics"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newStore opens a temp SQLite store and seeds it with a couple of rows so the read
// endpoints have something to return.
func newStore(t *testing.T) *store.SQLite {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	// one active (encoding) + one terminal (done) row
	mustClaim(t, st, "/lib/active.mkv", "1:1")
	if err := st.Advance(ctx, "/lib/active.mkv", "1:1", store.Encoding); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, st, "/lib/done.mkv", "2:2")
	if err := st.Finish(ctx, "/lib/done.mkv", "2:2", store.Done, nil, 3); err != nil {
		t.Fatal(err)
	}
	return st
}

func mustClaim(t *testing.T, st *store.SQLite, path, fp string) {
	t.Helper()
	ok, err := st.Claim(context.Background(), path, fp, "w0", 3, store.DecisionInputs{})
	if err != nil || !ok {
		t.Fatalf("Claim(%s): ok=%v err=%v", path, ok, err)
	}
}

// harness bundles a wired Server with control seams for the fake scanner.
type harness struct {
	srv  *Server
	ctrl *Controller
	hub  *Hub
	// st is the harness's store, exposed so a test can seed extra rows (the outcome
	// tests need failed/skipped rows that newStore does not create).
	st *store.SQLite
	// scanStarted receives once per scan invocation; scanRelease gates each scan's
	// completion (buffered so a test can pre-fill it for auto-completing scans).
	scanStarted chan struct{}
	scanRelease chan struct{}
}

func newHarness(t *testing.T, token string) *harness {
	t.Helper()
	return newHarnessWith(t, token, "")
}

// newHarnessWith is newHarness with the seam the read-gate suite needs: a resolved READ
// token. Every other caller wants the default, which is why the one-argument form above
// stays.
func newHarnessWith(t *testing.T, token, readToken string) *harness {
	t.Helper()
	return newHarnessOn(t, newStore(t), token, readToken)
}

// newHarnessOn builds a harness over an EXISTING store, so two servers can answer from
// the same rows. That is what makes "a credentialled request is answered exactly as it
// would be with no read token configured" a comparison of two responses rather than of
// two libraries: a second newStore would seed its own timestamps and the bodies would
// differ for a reason that has nothing to do with the gate.
func newHarnessOn(t *testing.T, st *store.SQLite, token, readToken string) *harness {
	t.Helper()
	h := &harness{
		st:          st,
		scanStarted: make(chan struct{}, 8),
		scanRelease: make(chan struct{}, 8),
	}
	scan := func(ctx context.Context) error {
		h.scanStarted <- struct{}{}
		select {
		case <-h.scanRelease:
		case <-ctx.Done():
		}
		return nil
	}
	ctx := context.Background()
	h.ctrl = NewController(ctx, scan, discard())
	h.hub = NewHub(st, h.ctrl, discard())
	h.ctrl.SetOnChange(h.hub.Trigger)
	cfg := config.Config{}
	h.srv = New(ctx, cfg, secret.NewValue(token), secret.NewValue(readToken), st, h.ctrl, h.hub, nil, discard())
	return h
}

func TestReadEndpoints(t *testing.T) {
	h := newHarness(t, "")
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	t.Run("summary", func(t *testing.T) {
		var got controlState
		getJSON(t, ts.URL+"/api/summary", &got)
		if got.Summary[string(store.Done)] != 1 || got.Summary[string(store.Encoding)] != 1 {
			t.Fatalf("summary counts wrong: %+v", got.Summary)
		}
		if got.Paused || got.Scanning {
			t.Fatalf("fresh server should be neither paused nor scanning: %+v", got)
		}
	})

	t.Run("queue excludes terminal", func(t *testing.T) {
		var got struct {
			Queue []jobDTO `json:"queue"`
		}
		getJSON(t, ts.URL+"/api/queue", &got)
		if len(got.Queue) != 1 || got.Queue[0].Path != "/lib/active.mkv" {
			t.Fatalf("queue should hold only the active row, got %+v", got.Queue)
		}
	})

	t.Run("history holds terminal", func(t *testing.T) {
		var got struct {
			History []jobDTO `json:"history"`
		}
		getJSON(t, ts.URL+"/api/history", &got)
		if len(got.History) != 1 || got.History[0].Path != "/lib/done.mkv" {
			t.Fatalf("history should hold the done row, got %+v", got.History)
		}
	})
}

func TestAuth_MutatingEndpoints(t *testing.T) {
	t.Run("no token configured disables control (403)", func(t *testing.T) {
		h := newHarness(t, "") // no token
		ts := httptest.NewServer(h.srv)
		defer ts.Close()
		code, _ := post(t, ts.URL+"/api/rescan", "")
		if code != http.StatusForbidden {
			t.Fatalf("rescan with no token configured: code %d, want 403", code)
		}
	})

	t.Run("token configured, missing/bad bearer (401)", func(t *testing.T) {
		h := newHarness(t, "secret")
		ts := httptest.NewServer(h.srv)
		defer ts.Close()
		if code, _ := post(t, ts.URL+"/api/rescan", ""); code != http.StatusUnauthorized {
			t.Fatalf("rescan with no bearer: code %d, want 401", code)
		}
		if code, _ := post(t, ts.URL+"/api/rescan", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("rescan with wrong bearer: code %d, want 401", code)
		}
	})

	t.Run("token configured, correct bearer (202)", func(t *testing.T) {
		h := newHarness(t, "secret")
		h.scanRelease <- struct{}{} // let the scan auto-complete
		ts := httptest.NewServer(h.srv)
		defer ts.Close()
		code, _ := post(t, ts.URL+"/api/rescan", "secret")
		if code != http.StatusAccepted {
			t.Fatalf("rescan with correct bearer: code %d, want 202", code)
		}
		select {
		case <-h.scanStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("scan never started after an accepted rescan")
		}
	})
}

func TestRescan_RefusedWhileScanning(t *testing.T) {
	h := newHarness(t, "secret") // scanRelease left empty: the first scan blocks
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	if code, _ := post(t, ts.URL+"/api/rescan", "secret"); code != http.StatusAccepted {
		t.Fatalf("first rescan: want 202, got %d", code)
	}
	select {
	case <-h.scanStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first scan never started")
	}
	// A second rescan while the first is still running is refused with 409.
	if code, _ := post(t, ts.URL+"/api/rescan", "secret"); code != http.StatusConflict {
		t.Fatalf("overlapping rescan: want 409, got %d", code)
	}
	h.scanRelease <- struct{}{} // release the first scan
}

func TestPauseRefusesRescan(t *testing.T) {
	h := newHarness(t, "secret")
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	if code, _ := post(t, ts.URL+"/api/pause", "secret"); code != http.StatusOK {
		t.Fatalf("pause: want 200, got %d", code)
	}
	if !h.ctrl.Paused() {
		t.Fatal("controller not paused after POST /api/pause")
	}
	// Rescan while paused is refused (409) and starts no scan.
	if code, _ := post(t, ts.URL+"/api/rescan", "secret"); code != http.StatusConflict {
		t.Fatalf("rescan while paused: want 409, got %d", code)
	}
	select {
	case <-h.scanStarted:
		t.Fatal("a scan started while paused")
	case <-time.After(200 * time.Millisecond):
	}
	if code, _ := post(t, ts.URL+"/api/resume", "secret"); code != http.StatusOK {
		t.Fatalf("resume: want 200, got %d", code)
	}
	if h.ctrl.Paused() {
		t.Fatal("controller still paused after resume")
	}
}

func TestHub_BroadcastsSnapshotOnEvent(t *testing.T) {
	h := newHarness(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.hub.Run(ctx)

	sub, unsub := h.hub.Subscribe(ctx)
	defer unsub()
	drainFrames(sub) // the subscription's own first frame; the broadcast is the subject here

	h.hub.Observe(event.Event{Path: "/lib/x.mkv", Status: store.Encoding})

	select {
	case data := <-sub:
		var snap snapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			t.Fatalf("bad snapshot JSON: %v", err)
		}
		// The snapshot is rebuilt from the store, which has the seeded rows.
		if snap.Summary[string(store.Done)] != 1 {
			t.Fatalf("broadcast snapshot missing seeded rows: %+v", snap.Summary)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no snapshot broadcast after an event")
	}
}

// doneEvent builds the Done event the engine emits for a swap that reclaimed n bytes.
// Since TRANSCODE-13 the reclaimed figure is DERIVED from the two sizes the Outcome
// records rather than carried as its own field, so a test states both.
func doneEvent(reclaimed int64) event.Event {
	src, out := reclaimed+1000, int64(1000)
	return event.Event{
		Status:  store.Done,
		Outcome: &store.Outcome{SourceBytes: &src, OutputBytes: &out},
	}
}

func TestHub_BytesReclaimedAccumulates(t *testing.T) {
	h := newHarness(t, "")
	h.hub.Observe(doneEvent(100))
	h.hub.Observe(doneEvent(250))
	h.hub.Observe(event.Event{Status: store.Skipped}) // 0 - must not change the total
	if got := h.hub.BytesReclaimed(); got != 350 {
		t.Fatalf("bytes reclaimed = %d, want 350", got)
	}
}

// The published reclaimed figure must be DURABLE: a lifetime total that survives a
// restart, not a per-process counter that resets to 0. The Hub reads a baseline from
// the store's already-recorded done rows at construction, and the live figure is that
// baseline plus this process's reclaims. (TRANSCODE-14.)
func TestHub_ReclaimedLifetimeIsBaselinePlusSession(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	// Seed a prior-session done row worth 3,000,000 bytes reclaimed.
	mustClaim(t, st, "/lib/old.mkv", "9:9")
	src, out := int64(5_000_000), int64(2_000_000)
	if err := st.Finish(ctx, "/lib/old.mkv", "9:9", store.Done,
		&store.Outcome{SourceBytes: &src, OutputBytes: &out}, 3); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(ctx, func(context.Context) error { return nil }, discard())
	hub := NewHub(st, ctrl, discard()) // reads the 3,000,000 baseline here

	if got := hub.ReclaimedLifetime(); got != 3_000_000 {
		t.Fatalf("lifetime at startup = %d, want 3,000,000 (the baseline)", got)
	}

	// This process reclaims another 500,000. Lifetime is baseline + session; session
	// alone is only this run's number.
	hub.Observe(doneEvent(500_000))
	if got := hub.ReclaimedLifetime(); got != 3_500_000 {
		t.Errorf("lifetime after a reclaim = %d, want 3,500,000", got)
	}
	if got := hub.BytesReclaimed(); got != 500_000 {
		t.Errorf("session = %d, want 500,000 (this run only)", got)
	}

	// It rides the snapshot the SSE stream and /api/summary both serve.
	data, err := hub.SnapshotJSON(ctx)
	if err != nil {
		t.Fatalf("SnapshotJSON: %v", err)
	}
	var snap snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if snap.BytesReclaimedLifetime != 3_500_000 {
		t.Errorf("snapshot lifetime = %d, want 3,500,000", snap.BytesReclaimedLifetime)
	}
	if snap.BytesReclaimedSession != 500_000 {
		t.Errorf("snapshot session = %d, want 500,000", snap.BytesReclaimedSession)
	}
}

func TestSSEEndpoint_StreamsInitialSnapshot(t *testing.T) {
	h := newHarness(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.hub.Run(ctx)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	// Read the initial frame: an "event: snapshot" line followed by a "data:" line.
	gotEvent, gotData := readSSEFrame(t, resp.Body, 2*time.Second)
	if gotEvent != "snapshot" {
		t.Fatalf("first SSE event = %q, want snapshot", gotEvent)
	}
	var snap snapshot
	if err := json.Unmarshal([]byte(gotData), &snap); err != nil {
		t.Fatalf("SSE data not valid snapshot JSON: %v (%q)", err, gotData)
	}
	if snap.Summary[string(store.Done)] != 1 {
		t.Fatalf("initial SSE snapshot missing seeded rows: %+v", snap.Summary)
	}
}

// --- tiny HTTP helpers -------------------------------------------------------

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
}

func post(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// readSSEFrame reads one event/data pair from an SSE body within timeout.
func readSSEFrame(t *testing.T, body io.Reader, timeout time.Duration) (event, data string) {
	t.Helper()
	type frame struct{ event, data string }
	done := make(chan frame, 1)
	var once sync.Once
	go func() {
		sc := bufio.NewScanner(body)
		var ev, da string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				ev = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				da = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			case line == "" && da != "":
				once.Do(func() { done <- frame{ev, da} })
				return
			}
		}
	}()
	select {
	case f := <-done:
		return f.event, f.data
	case <-time.After(timeout):
		t.Fatal("timed out reading an SSE frame")
		return "", ""
	}
}

// --- the persisted proof on the wire (TRANSCODE-13) --------------------------

// docs/api-reference.md documents `GET /api/history` as returning terminal jobs
// with their recorded outcome, the reason included. Until TRANSCODE-13 there was no reason field at
// all - the doc was an overclaim. This asserts the claim is now TRUE for both kinds of
// row that have one: a FAILED job (the error) and a SKIPPED job (which guard fired).
func TestHistoryEndpoint_ReturnsAReasonForFailedAndSkipped(t *testing.T) {
	h := newHarness(t, "")
	st := h.st
	ctx := context.Background()

	mustClaim(t, st, "/lib/broke.mkv", "3:3")
	if err := st.Finish(ctx, "/lib/broke.mkv", "3:3", store.Failed,
		&store.Outcome{Reason: "decode-integrity check failed (output does not fully decode)", Encoder: "cpu"}, 3); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, st, "/lib/thin.mkv", "4:4")
	if err := st.Finish(ctx, "/lib/thin.mkv", "4:4", store.Skipped,
		&store.Outcome{Reason: event.SkipLowBitrate}, 3); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	var got struct {
		History []jobDTO `json:"history"`
	}
	getJSON(t, ts.URL+"/api/history", &got)

	byPath := make(map[string]jobDTO, len(got.History))
	for _, j := range got.History {
		byPath[j.Path] = j
	}

	failed, ok := byPath["/lib/broke.mkv"]
	if !ok {
		t.Fatalf("failed job absent from history: %+v", got.History)
	}
	if !strings.Contains(failed.Reason, "decode-integrity") {
		t.Errorf("failed job reason = %q, want the gate error that rejected it", failed.Reason)
	}
	if failed.Encoder != "cpu" {
		t.Errorf("failed job encoder = %q, want %q", failed.Encoder, "cpu")
	}

	skipped, ok := byPath["/lib/thin.mkv"]
	if !ok {
		t.Fatalf("skipped job absent from history: %+v", got.History)
	}
	if skipped.Reason != event.SkipLowBitrate {
		t.Errorf("skipped job reason = %q, want the guard token %q - an operator must not have to read the logs to learn WHICH guard fired",
			skipped.Reason, event.SkipLowBitrate)
	}
}

// TestHistoryEndpoint_TheTwoSwapOutcomesShowAsThemselves is this surface's half of the
// rule that a job parked indeterminate, or one applied despite an error, is reported AS
// THE STATE IT IS IN. Leaving them out of the history view would have made a parked job -
// the one job in the whole report actually waiting for a human - the only job that
// never appears anywhere, which is the same failure as reporting it as a success.
func TestHistoryEndpoint_TheTwoSwapOutcomesShowAsThemselves(t *testing.T) {
	h := newHarness(t, "")
	st := h.st
	ctx := context.Background()

	mustClaim(t, st, "/lib/parked.mkv", "5:5")
	if err := st.RecordSwapIncident(ctx, store.SwapIncident{
		SourcePath: "/lib/parked.mkv", SourceFingerprint: "5:5",
		ReplacementPath:  "/lib/parked.__holdfast-replacement__.mkv",
		SourceAttrs:      "5:5",
		ReplacementAttrs: "4:6",
		Outcome:          store.Indeterminate,
		SwapError:        "swap failed - the storage is non-local (nfs), so a match proves nothing",
		JobOutcome: &store.Outcome{
			Encoder:             "cpu",
			GuardAttributes:     "size,mtime",
			GuardTimeResolution: "1s",
			GuardResidualWindow: store.ResidualWindowNetwork,
		},
	}); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, st, "/lib/applied.mkv", "6:6")
	if err := st.RecordSwapIncident(ctx, store.SwapIncident{
		SourcePath: "/lib/applied.mkv", SourceFingerprint: "6:6",
		ReplacementPath:  "/lib/applied.__transcoding__.mkv",
		SourceAttrs:      "6:6",
		ReplacementAttrs: "4:7",
		Outcome:          store.AppliedDespiteError,
		SwapError:        "the rename took effect despite reporting an error",
		SwapCause:        store.SwapCauseCrossFilesystem,
		JobOutcome:       &store.Outcome{Encoder: "cpu"},
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	var got struct {
		History []jobDTO `json:"history"`
	}
	getJSON(t, ts.URL+"/api/history", &got)
	byPath := make(map[string]jobDTO, len(got.History))
	for _, j := range got.History {
		byPath[j.Path] = j
	}

	parked, ok := byPath["/lib/parked.mkv"]
	if !ok {
		t.Fatalf("a parked job is absent from history: %+v", got.History)
	}
	if parked.Status != string(store.Indeterminate) {
		t.Errorf("parked job status = %q, want %q", parked.Status, store.Indeterminate)
	}
	if !strings.Contains(parked.Reason, "non-local") {
		t.Errorf("parked job reason = %q, want the recorded outcome", parked.Reason)
	}
	// The guard's granularity travels with it: the two measured facts, and the window as
	// a CLASS LABEL rather than a duration.
	if parked.GuardAttributes != "size,mtime" || parked.GuardTimeResolution != "1s" {
		t.Errorf("guard record = %q / %q, want the compared attributes and the measured resolution",
			parked.GuardAttributes, parked.GuardTimeResolution)
	}
	if parked.GuardResidualWindow != store.ResidualWindowNetwork {
		t.Errorf("window = %q, want %q", parked.GuardResidualWindow, store.ResidualWindowNetwork)
	}

	applied, ok := byPath["/lib/applied.mkv"]
	if !ok {
		t.Fatalf("an applied-despite-error job is absent from history: %+v", got.History)
	}
	if applied.Status != string(store.AppliedDespiteError) {
		t.Errorf("applied job status = %q, want %q", applied.Status, store.AppliedDespiteError)
	}
	if applied.SwapCause != store.SwapCauseCrossFilesystem {
		t.Errorf("swap cause = %q, want %q", applied.SwapCause, store.SwapCauseCrossFilesystem)
	}
	for _, j := range []jobDTO{parked, applied} {
		if j.Status == string(store.Done) || j.Status == string(store.Failed) {
			t.Errorf("%s was reported as %q", j.Path, j.Status)
		}
	}

	// And the summary counts them under their own names.
	var sum controlState
	getJSON(t, ts.URL+"/api/summary", &sum)
	if sum.Summary[string(store.Indeterminate)] != 1 || sum.Summary[string(store.AppliedDespiteError)] != 1 {
		t.Errorf("summary = %v, want one of each new outcome", sum.Summary)
	}
}

// A done row carries the fidelity proof, and an UNRECORDED field goes out as an explicit
// JSON `null` - never as 0. Asserted on the raw bytes, because that distinction only
// exists on the wire: decoding into a struct would turn both into the same Go value, and
// a client that reads 0 for "vmaf_min" would render a fabricated fidelity score for a
// swap nobody measured. That is the exact overclaim this whole track exists to prevent.
func TestHistoryEndpoint_UnrecordedOutcomeIsNullNotZero(t *testing.T) {
	h := newHarness(t, "")
	st := h.st
	ctx := context.Background()

	mean, min := 97.25, 88.5
	src, out, ms := int64(5_000_000), int64(2_000_000), int64(12_345)
	mustClaim(t, st, "/lib/proved.mkv", "5:5")
	if err := st.Finish(ctx, "/lib/proved.mkv", "5:5", store.Done, &store.Outcome{
		Encoder: "cpu", VmafMean: &mean, VmafMin: &min, VmafModel: "version=vmaf_v0.6.1",
		SourceBytes: &src, OutputBytes: &out, EncodeMs: &ms,
	}, 3); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	body := getRaw(t, ts.URL+"/api/history")

	// The proved row carries the whole thing - including the model, without which the
	// score is not an interpretable number.
	for _, want := range []string{
		`"vmaf_mean":97.25`, `"vmaf_min":88.5`, `"vmaf_model":"version=vmaf_v0.6.1"`,
		`"source_bytes":5000000`, `"output_bytes":2000000`, `"encode_ms":12345`, `"encoder":"cpu"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("history body missing %s\nbody: %s", want, body)
		}
	}
	// /lib/done.mkv was seeded by newStore with a nil outcome - the shape of every row
	// written before this phase. It must serialize as null, not 0.
	for _, want := range []string{`"vmaf_mean":null`, `"vmaf_min":null`, `"source_bytes":null`, `"encode_ms":null`} {
		if !strings.Contains(body, want) {
			t.Errorf("an unrecorded outcome must serialize as %s (a 0 would be a fabricated measurement)\nbody: %s", want, body)
		}
	}
	if strings.Contains(body, `"vmaf_mean":0`) || strings.Contains(body, `"vmaf_min":0`) {
		t.Errorf("an unrecorded VMAF must NEVER go out as 0\nbody: %s", body)
	}
}

// TestHistoryEndpoint_CarriesTheComparisonFormatAndChromaBesideTheScore is GATE-4's
// fourteenth acceptance criterion. A score on the wire has to carry the format the
// comparison was made IN and the chroma metric measured beside it, and a row that
// recorded neither must not send a zero or a placeholder in their place.
//
// Asserted on the RAW BYTES, for the reason this file already establishes twice: the
// distinction between "not recorded" and 0 exists only on the wire, and decoding into
// a struct erases it. A client that read 0 for the chroma figure would render a
// perfectly rejectable colour as an obliterated one - or, worse, take an absent
// comparison format for a real one and tell an operator which pixels were compared
// when nobody knows.
func TestHistoryEndpoint_CarriesTheComparisonFormatAndChromaBesideTheScore(t *testing.T) {
	h := newHarness(t, "")
	st := h.st
	ctx := context.Background()

	mean, worst, chroma := 98.4, 96.1, 41.2
	mustClaim(t, st, "/lib/scored.mkv", "6:6")
	if err := st.Finish(ctx, "/lib/scored.mkv", "6:6", store.Done, &store.Outcome{
		Encoder: "cpu", VmafMean: &mean, VmafMin: &worst, VmafModel: "version=vmaf_v0.6.1",
		VmafPixFmt: "yuv420p10le", VmafChroma: &chroma, VmafChromaMetric: "psnr_cb/psnr_cr min (dB)",
	}, 3); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	body := getRaw(t, ts.URL+"/api/history")

	for _, want := range []string{
		`"vmaf_pix_fmt":"yuv420p10le"`,
		`"vmaf_chroma":41.2`,
		`"vmaf_chroma_metric":"psnr_cb/psnr_cr min (dB)"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("history body missing %s - a score must carry which pixels were compared "+
				"and what the colour measured\nbody: %s", want, body)
		}
	}

	// /lib/done.mkv was seeded by newStore with a nil outcome - the shape of every row
	// written before this phase. Its two strings are OMITTED (as vmaf_model already is)
	// and its chroma figure is an explicit null. Neither is ever a zero.
	if strings.Contains(body, `"vmaf_pix_fmt":""`) || strings.Contains(body, `"vmaf_chroma_metric":""`) {
		t.Errorf("an unrecorded comparison format or metric must be OMITTED, not sent as an "+
			"empty string a client has to interpret\nbody: %s", body)
	}
	if !strings.Contains(body, `"vmaf_chroma":null`) {
		t.Errorf("an unrecorded chroma figure must serialize as null\nbody: %s", body)
	}
	if strings.Contains(body, `"vmaf_chroma":0`) {
		t.Errorf("an unrecorded chroma figure must NEVER go out as 0 - 0.0 dB is an obliterated "+
			"plane, which is the single most alarming thing this field could say\nbody: %s", body)
	}
}

// TestHistoryEndpoint_CarriesTheScoredStreamBesideTheScore is the payload half of
// "which stream was compared travels with the score". It is on the wire on exactly the
// terms vmaf_model and vmaf_pix_fmt are: present as a token when a comparison was made,
// and the key ABSENT ENTIRELY when it was not.
//
// Asserted on the RAW BYTES, for the reason this file already establishes three times: a
// struct decode erases the difference between "the key was not there" and "the value was
// empty", and it is precisely that difference a client needs. `v:0` sent on a row whose
// gate never ran would tell an operator which stream was compared when nothing was.
func TestHistoryEndpoint_CarriesTheScoredStreamBesideTheScore(t *testing.T) {
	h := newHarness(t, "")
	st := h.st
	ctx := context.Background()

	mean, worst, chroma := 98.4, 96.1, 41.2
	mustClaim(t, st, "/lib/scored.mkv", "6:6")
	if err := st.Finish(ctx, "/lib/scored.mkv", "6:6", store.Done, &store.Outcome{
		Encoder: "cpu", VmafMean: &mean, VmafMin: &worst, VmafModel: "version=vmaf_v0.6.1",
		VmafPixFmt: "yuv420p10le", VmafChroma: &chroma, VmafChromaMetric: "psnr_cb/psnr_cr min (dB)",
		VmafStream: "v:0",
	}, 3); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	body := getRaw(t, ts.URL+"/api/history")

	if !strings.Contains(body, `"vmaf_stream":"v:0"`) {
		t.Errorf("history body missing \"vmaf_stream\":\"v:0\" - a score must carry which video "+
			"stream it was measured on\nbody: %s", body)
	}
	// /lib/done.mkv was seeded by newStore with a nil outcome - the shape of every row
	// written before this fact existed. Its key is OMITTED, exactly as vmaf_model's
	// already is, so a client never has to decide what an empty value means.
	if strings.Contains(body, `"vmaf_stream":""`) || strings.Contains(body, `"vmaf_stream":null`) {
		t.Errorf("an unrecorded scored stream must be OMITTED, not sent as an empty string or a "+
			"null a client has to interpret\nbody: %s", body)
	}
	if n := strings.Count(body, `"vmaf_stream"`); n != 1 {
		t.Errorf("the scored-stream key appears %d times, want 1 - only the row that recorded a "+
			"comparison may carry it\nbody: %s", n, body)
	}
}

// An in-flight retry must not advertise the PREVIOUS attempt's fidelity score on
// /api/queue. The queue and history views share one projection, so a stale outcome left
// on a re-claimed row would be served next to a file that is still encoding - a score
// belonging to an encode that was rejected and deleted.
func TestQueueEndpoint_InFlightRetryCarriesNoStaleProof(t *testing.T) {
	h := newHarness(t, "")
	st := h.st
	ctx := context.Background()

	mean, min := 87.5, 41.0
	mustClaim(t, st, "/lib/retry.mkv", "7:7")
	if err := st.Finish(ctx, "/lib/retry.mkv", "7:7", store.Failed, &store.Outcome{
		Reason: "VMAF worst-frame below floor", Encoder: "cpu", VmafMean: &mean, VmafMin: &min,
	}, 3); err != nil {
		t.Fatal(err)
	}
	// Retry: claim it again and put it in flight.
	mustClaim(t, st, "/lib/retry.mkv", "7:7")
	if err := st.Advance(ctx, "/lib/retry.mkv", "7:7", store.Encoding); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	var got struct {
		Queue []jobDTO `json:"queue"`
	}
	getJSON(t, ts.URL+"/api/queue", &got)

	var found bool
	for _, j := range got.Queue {
		if j.Path != "/lib/retry.mkv" {
			continue
		}
		found = true
		if j.VmafMean != nil || j.VmafMin != nil {
			t.Errorf("an encoding job is advertising the rejected attempt's VMAF (mean=%v min=%v)", j.VmafMean, j.VmafMin)
		}
		if j.Reason != "" {
			t.Errorf("an encoding job still carries the previous failure's reason: %q", j.Reason)
		}
	}
	if !found {
		t.Fatalf("the retried job is not in the queue: %+v", got.Queue)
	}
}

// --- the whole-ledger aggregates (DASH-7) ------------------------------------

// aggStore is the seam for the failure-isolation criteria: a real store whose aggregate
// report is post-processed, so a test can make exactly ONE figure unreadable and watch
// what happens to the rest of the snapshot. Everything else is the real SQLite store, so
// the summary/queue/history the test asserts on are genuinely read from a database.
type aggStore struct {
	*store.SQLite
	breakOne func(store.Aggregates) store.Aggregates
}

func (s aggStore) Aggregates(ctx context.Context) store.Aggregates {
	return s.breakOne(s.SQLite.Aggregates(ctx))
}

// seedOverCap fills st with more terminal rows than historyLimit and more non-terminal
// rows than queueLimit, and returns what the WHOLE table then holds. This is the shape
// of ledger every figure on the page has to survive: the views truncate, the figures
// must not.
func seedOverCap(t *testing.T, st *store.SQLite) (done, skipped, queued int) {
	t.Helper()
	ctx := context.Background()
	done, skipped, queued = historyLimit+11, historyLimit+7, queueLimit+3

	for i := 0; i < done; i++ {
		p := "/lib/over/done" + strconv.Itoa(i) + ".mkv"
		mustClaim(t, st, p, "d:d")
		src, out, ms := int64(4_000_000+i), int64(1_000_000+i), int64(30_000+i)
		mean, worst := 95.0+float64(i%10)/10.0, 70.0+float64(i%20)/10.0
		if err := st.Finish(ctx, p, "d:d", store.Done, &store.Outcome{
			Encoder: "cpu", VmafMean: &mean, VmafMin: &worst, VmafModel: "version=vmaf_v0.6.1",
			SourceBytes: &src, OutputBytes: &out, EncodeMs: &ms,
		}, 3); err != nil {
			t.Fatalf("seed done: %v", err)
		}
	}
	for i := 0; i < skipped; i++ {
		p := "/lib/over/skip" + strconv.Itoa(i) + ".mkv"
		mustClaim(t, st, p, "s:s")
		if err := st.Finish(ctx, p, "s:s", store.Skipped, &store.Outcome{Reason: event.SkipLowBitrate}, 3); err != nil {
			t.Fatalf("seed skipped: %v", err)
		}
	}
	for i := 0; i < queued; i++ {
		mustClaim(t, st, "/lib/over/queued"+strconv.Itoa(i)+".mkv", "q:q")
	}
	return done, skipped, queued
}

func snapshotOf(t *testing.T, hub *Hub) snapshot {
	t.Helper()
	data, err := hub.SnapshotJSON(context.Background())
	if err != nil {
		t.Fatalf("SnapshotJSON: %v", err)
	}
	var snap snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	return snap
}

// --- live progress on the wire (S0030) ---------------------------------------
//
// The page these fields feed is the only place an operator can answer "is this moving?".
// So the bar is not "a number appears" - it is that an unmeasured figure is visibly
// unmeasured, a measured one is in range, and a finished job stops carrying either.

// progressEvent builds the live progress report the engine emits for a running encode.
// dur is the source duration the position is measured against; nil is UNKNOWN.
func progressEvent(path string, positionSec float64, dur *float64) event.Event {
	return event.Event{
		Path:     path,
		Status:   store.Encoding,
		Progress: &event.Progress{PositionSec: positionSec, DurationSec: dur},
	}
}

// snapshotRaw is snapshotOf's counterpart for the assertions that must read the RAW
// bytes: the explicit-null convention only exists on the wire, and decoding into a
// struct would erase the very distinction those tests are pinning.
func snapshotRaw(t *testing.T, hub *Hub) string {
	t.Helper()
	data, err := hub.SnapshotJSON(context.Background())
	if err != nil {
		t.Fatalf("SnapshotJSON: %v", err)
	}
	return string(data)
}

func queueRowFor(t *testing.T, snap snapshot, path string) jobDTO {
	t.Helper()
	for _, j := range snap.Queue {
		if j.Path == path {
			return j
		}
	}
	t.Fatalf("%s is not in the queue: %+v", path, snap.Queue)
	return jobDTO{}
}

// TestSnapshot_ActiveJobWithNoProgressIsUnknownNotZero is AC3 and AC10 together. A job
// whose encoder has reported nothing yet is still shown as running - it just has no
// figure - and "no figure" goes out as an explicit null. A zero here would read as "0%
// encoded", a measurement nobody took, on the page an operator uses to decide whether
// the tool is stuck.
func TestSnapshot_ActiveJobWithNoProgressIsUnknownNotZero(t *testing.T) {
	h := newHarness(t, "")

	snap := snapshotOf(t, h.hub)
	row := queueRowFor(t, snap, "/lib/active.mkv")
	if row.Status != string(store.Encoding) {
		t.Errorf("status = %q, want encoding - an unmeasured job is still a RUNNING job", row.Status)
	}
	if row.ProgressSeconds != nil || row.ProgressDuration != nil || row.ProgressFraction != nil {
		t.Errorf("a job whose encoder reported nothing is carrying a figure: %+v", row)
	}

	raw := snapshotRaw(t, h.hub)
	for _, want := range []string{
		`"progress_seconds":null`, `"progress_duration_seconds":null`, `"progress_fraction":null`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("unreported progress must serialize as %s\nbody: %s", want, raw)
		}
	}
	for _, banned := range []string{`"progress_fraction":0`, `"progress_seconds":0`} {
		if strings.Contains(raw, banned) {
			t.Errorf("unreported progress went out as %s - a fabricated zero\nbody: %s", banned, raw)
		}
	}
	// The elapsed basis rides the same frame (AC1's "derived from the timestamp on the
	// wire": the page needs the server's own clock to read updated_at against).
	if snap.Now <= 0 {
		t.Errorf("snapshot carries no server clock (now=%d) - elapsed would have to be guessed from the client's", snap.Now)
	}
	if row.UpdatedAt <= 0 {
		t.Errorf("the active row carries no transition timestamp (updated_at=%d)", row.UpdatedAt)
	}
}

// TestSnapshot_ReportedProgressRidesTheQueue is the positive case: once the encoder has
// reported a position, the queue row carries it, the duration it is measured against,
// and the two divided.
func TestSnapshot_ReportedProgressRidesTheQueue(t *testing.T) {
	h := newHarness(t, "")
	dur := 400.0
	h.hub.Observe(progressEvent("/lib/active.mkv", 100, &dur))

	row := queueRowFor(t, snapshotOf(t, h.hub), "/lib/active.mkv")
	if row.ProgressSeconds == nil || *row.ProgressSeconds != 100 {
		t.Fatalf("progress_seconds = %v, want 100", row.ProgressSeconds)
	}
	if row.ProgressDuration == nil || *row.ProgressDuration != 400 {
		t.Fatalf("progress_duration_seconds = %v, want 400", row.ProgressDuration)
	}
	if row.ProgressFraction == nil || *row.ProgressFraction != 0.25 {
		t.Fatalf("progress_fraction = %v, want 0.25", row.ProgressFraction)
	}

	// GET /api/queue serves the same picture as the stream - a client that polls must
	// not see a different running job than one that watches.
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	var got struct {
		Queue []jobDTO `json:"queue"`
		Now   int64    `json:"now"`
	}
	getJSON(t, ts.URL+"/api/queue", &got)
	if len(got.Queue) != 1 || got.Queue[0].ProgressFraction == nil || *got.Queue[0].ProgressFraction != 0.25 {
		t.Errorf("/api/queue does not carry the live figure the stream does: %+v", got.Queue)
	}
	if got.Now <= 0 {
		t.Errorf("/api/queue carries no server clock (now=%d)", got.Now)
	}
}

// TestSnapshot_UnknownSourceDurationPublishesNoFraction is AC5. Some containers report
// no duration at all (MPEG-TS is the standing example, and the probe layer refuses to
// coerce that to 0). With no length to measure against there is no fraction to compute,
// and computing one anyway is precisely the invented figure this surface must not carry.
func TestSnapshot_UnknownSourceDurationPublishesNoFraction(t *testing.T) {
	h := newHarness(t, "")

	for _, tc := range []struct {
		name string
		dur  *float64
	}{
		{"unknown duration", nil},
		{"zero duration", func() *float64 { z := 0.0; return &z }()},
		{"negative duration", func() *float64 { n := -5.0; return &n }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.hub.Observe(progressEvent("/lib/active.mkv", 90, tc.dur))
			row := queueRowFor(t, snapshotOf(t, h.hub), "/lib/active.mkv")
			if row.ProgressFraction != nil {
				t.Errorf("a %s published a fraction of %v - there is nothing to measure against", tc.name, *row.ProgressFraction)
			}
			if row.ProgressDuration != nil {
				t.Errorf("a %s published a duration of %v", tc.name, *row.ProgressDuration)
			}
			raw := snapshotRaw(t, h.hub)
			if !strings.Contains(raw, `"progress_fraction":null`) {
				t.Errorf("an unmeasurable fraction must serialize as null\nbody: %s", raw)
			}
		})
	}
}

// TestSnapshot_PositionOutOfRangeIsClamped is AC7. An encoder legitimately reports a
// position at or slightly past the source duration on its final report (a container's
// duration is itself an approximation), and ffmpeg emits negative timestamps during
// pre-roll on some inputs. Neither may reach the page as "103% encoded" or a negative.
func TestSnapshot_PositionOutOfRangeIsClamped(t *testing.T) {
	h := newHarness(t, "")
	dur := 120.0

	h.hub.Observe(progressEvent("/lib/active.mkv", 126, &dur)) // past the end
	row := queueRowFor(t, snapshotOf(t, h.hub), "/lib/active.mkv")
	if row.ProgressFraction == nil || *row.ProgressFraction != 1 {
		t.Errorf("a position past the source duration gave fraction %v, want exactly 1 (fully encoded)", row.ProgressFraction)
	}
	if row.ProgressSeconds == nil || *row.ProgressSeconds != 120 {
		t.Errorf("progress_seconds = %v, want it clamped to the 120s duration beside it", row.ProgressSeconds)
	}

	h.hub.Observe(progressEvent("/lib/active.mkv", -3, &dur)) // pre-roll
	row = queueRowFor(t, snapshotOf(t, h.hub), "/lib/active.mkv")
	if row.ProgressSeconds == nil || *row.ProgressSeconds != 0 {
		t.Errorf("a negative position gave progress_seconds %v, want 0", row.ProgressSeconds)
	}
	if row.ProgressFraction == nil || *row.ProgressFraction != 0 {
		t.Errorf("a negative position gave fraction %v, want 0", row.ProgressFraction)
	}
}

// TestSnapshot_TerminalJobStopsReportingProgress is AC8. The moment a job finishes it
// leaves the queue, its live entry is dropped, and no history row carries a progress
// figure - so nothing on a finished row can keep moving.
func TestSnapshot_TerminalJobStopsReportingProgress(t *testing.T) {
	h := newHarness(t, "")
	dur := 200.0
	h.hub.Observe(progressEvent("/lib/active.mkv", 50, &dur))
	if h.hub.liveProgressCount() != 1 {
		t.Fatalf("live progress entries = %d, want 1 before the job finishes", h.hub.liveProgressCount())
	}

	// The engine finishes the job: the store row goes terminal and a terminal event is
	// emitted, exactly as ProcessFile does.
	if err := h.st.Finish(context.Background(), "/lib/active.mkv", "1:1", store.Done, nil, 3); err != nil {
		t.Fatal(err)
	}
	h.hub.Observe(event.Event{Path: "/lib/active.mkv", Status: store.Done})

	if got := h.hub.liveProgressCount(); got != 0 {
		t.Errorf("live progress entries = %d after the job went terminal, want 0", got)
	}
	snap := snapshotOf(t, h.hub)
	for _, j := range snap.Queue {
		if j.Path == "/lib/active.mkv" {
			t.Errorf("a finished job is still in the queue: %+v", j)
		}
	}
	for _, j := range snap.History {
		if j.ProgressSeconds != nil || j.ProgressDuration != nil || j.ProgressFraction != nil {
			t.Errorf("a terminal history row carries a live progress figure: %+v", j)
		}
	}
}

// TestSnapshot_ProgressReachesAConnectedClientWithNoTransition is AC9: an encode that
// advances with no state change still pushes a fresh frame down the stream a client is
// already holding open. Without this the figure would only ever move when the job
// changed state, which is the illegibility this whole item exists to fix.
func TestSnapshot_ProgressReachesAConnectedClientWithNoTransition(t *testing.T) {
	h := newHarness(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.hub.Run(ctx)

	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Frame 1: the initial snapshot, before any progress has been reported.
	_, first := readSSEFrame(t, resp.Body, 2*time.Second)
	var before snapshot
	if err := json.Unmarshal([]byte(first), &before); err != nil {
		t.Fatalf("initial frame: %v", err)
	}
	if queueRowFor(t, before, "/lib/active.mkv").ProgressFraction != nil {
		t.Fatal("the initial frame already carries a figure - the test would prove nothing")
	}

	// The encode advances. No transition: the job is still `encoding` in the store.
	dur := 300.0
	h.hub.Observe(progressEvent("/lib/active.mkv", 150, &dur))

	// Frame 2 arrives on the SAME connection, with no request from the client.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, data := readSSEFrame(t, resp.Body, 2*time.Second)
		var snap snapshot
		if err := json.Unmarshal([]byte(data), &snap); err != nil {
			t.Fatalf("later frame: %v", err)
		}
		row := queueRowFor(t, snap, "/lib/active.mkv")
		if row.Status != string(store.Encoding) {
			t.Fatalf("the job changed state (%q) - this must prove delivery WITHOUT a transition", row.Status)
		}
		if row.ProgressFraction != nil {
			if *row.ProgressFraction != 0.5 {
				t.Errorf("delivered fraction = %v, want 0.5", *row.ProgressFraction)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the advanced figure never reached the already-connected client")
		}
	}
}

// TestSnapshot_NoActiveJobsPublishNoLiveProgress is AC13: with nothing running there are
// no live entries at all - including any left behind by a job that finished under a
// different path than it started under (a container-changing swap renames the file, so
// the Done event names the POST-swap path).
func TestSnapshot_NoActiveJobsPublishNoLiveProgress(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()

	// A stale entry under the PRE-swap name, of the kind a rename would strand.
	dur := 60.0
	h.hub.Observe(progressEvent("/lib/active.mkv", 30, &dur))
	h.hub.Observe(progressEvent("/lib/gone.mp4", 10, &dur))

	// Everything finishes; the queue empties.
	if err := h.st.Finish(ctx, "/lib/active.mkv", "1:1", store.Done, nil, 3); err != nil {
		t.Fatal(err)
	}

	snap := snapshotOf(t, h.hub)
	if len(snap.Queue) != 0 {
		t.Fatalf("queue is not empty: %+v", snap.Queue)
	}
	if got := h.hub.liveProgressCount(); got != 0 {
		t.Errorf("live progress entries = %d with no active job, want 0 - a stranded entry would grow without bound", got)
	}
	raw := snapshotRaw(t, h.hub)
	if strings.Contains(raw, `"progress_fraction":0.`) || strings.Contains(raw, `"progress_fraction":1`) {
		t.Errorf("a snapshot with no active jobs published a progress figure\nbody: %s", raw)
	}
}

// TestSnapshot_LiveProgressIsDroppedOnAnyExitFromEncoding is the general rule AC8's
// terminal case is one instance of, and the rule the spec states from the other side:
// "A progress percentage for the verify/VMAF phase" is out of scope and "the verifying
// state is covered by elapsed alone".
//
// A progress figure is a measurement taken BY A PROCESS, so it is live exactly while that
// process is running. The moment a job leaves `encoding` - terminal or not - the encoder
// that produced the figure has exited and the figure describes nothing that is still
// happening. Publishing it anyway would freeze a percentage next to a state it does not
// describe for the whole verify/VMAF phase, which on a feature-length source is the
// longest stretch an operator watches.
//
// Both routes out of `encoding` are covered, because the hub may only ever see one of
// them: the transition EVENT, and the STORE alone (the events channel drops when it is
// full, and RecoverStale returns a job to pending with no event at all).
func TestSnapshot_LiveProgressIsDroppedOnAnyExitFromEncoding(t *testing.T) {
	ctx := context.Background()
	dur := 400.0

	for _, tc := range []struct {
		name      string
		status    store.Status
		announced bool
	}{
		{"verifying, transition observed", store.Verifying, true},
		{"verifying, store only (the event was coalesced away)", store.Verifying, false},
		{"back to pending, store only (RecoverStale after a crash)", store.Pending, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.hub.Observe(progressEvent("/lib/active.mkv", 300, &dur))
			if h.hub.liveProgressCount() != 1 {
				t.Fatal("there was no live entry to drop - the case would prove nothing")
			}

			if err := h.st.Advance(ctx, "/lib/active.mkv", "1:1", tc.status); err != nil {
				t.Fatalf("Advance to %s: %v", tc.status, err)
			}
			if tc.announced {
				h.hub.Observe(event.Event{Path: "/lib/active.mkv", Status: tc.status, Worker: "w0"})
			}

			row := queueRowFor(t, snapshotOf(t, h.hub), "/lib/active.mkv")
			if row.Status != string(tc.status) {
				t.Fatalf("fixture is in %q, not %q", row.Status, tc.status)
			}
			if row.ProgressSeconds != nil || row.ProgressDuration != nil || row.ProgressFraction != nil {
				t.Errorf("a %s row still carries the finished encode's figure: seconds=%v duration=%v fraction=%v",
					tc.status, row.ProgressSeconds, row.ProgressDuration, row.ProgressFraction)
			}
			if got := h.hub.liveProgressCount(); got != 0 {
				t.Errorf("the hub holds %d live entries for a job whose encoder has exited, want 0", got)
			}
			// And it is absent the way this repo says absent: an explicit null, never a 0.
			raw := snapshotRaw(t, h.hub)
			for _, want := range []string{
				`"progress_seconds":null`, `"progress_duration_seconds":null`, `"progress_fraction":null`,
			} {
				if !strings.Contains(raw, want) {
					t.Errorf("a %s row does not carry %s\nbody: %s", tc.status, want, raw)
				}
			}
		})
	}
}

// The criterion this phase exists for. Against a ledger holding MORE terminal rows than
// the history view ships and MORE non-terminal rows than the queue view ships, every
// published figure equals the whole-table value - while the rows on the wire are still
// capped exactly as before. Both halves matter: an aggregate that matched by shipping
// more rows would have fixed the number by breaking the payload.
func TestSnapshot_AggregatesAreWholeLedgerWhileRowsStayCapped(t *testing.T) {
	h := newHarness(t, "")
	done, skipped, _ := seedOverCap(t, h.st)
	// newStore seeds one done row and one active row on top of the over-cap seed.
	done++

	snap := snapshotOf(t, h.hub)

	if len(snap.Queue) != queueLimit {
		t.Errorf("queue shipped %d rows, want the unchanged cap of %d", len(snap.Queue), queueLimit)
	}
	if len(snap.History) != historyLimit {
		t.Errorf("history shipped %d rows, want the unchanged cap of %d", len(snap.History), historyLimit)
	}

	counts := map[string]int64{}
	for _, b := range snap.Aggregates.Outcomes.Buckets {
		counts[b.Key] = b.Count
	}
	if counts[string(store.Done)] != int64(done) || counts[string(store.Skipped)] != int64(skipped) {
		t.Errorf("outcome counts = %v, want done=%d skipped=%d - the whole table, not the %d rows shipped",
			counts, done, skipped, len(snap.History))
	}
	if got := snap.Aggregates.SkipsByGuard.Buckets; len(got) != 1 || got[0].Key != event.SkipLowBitrate || got[0].Count != int64(skipped) {
		t.Errorf("skip breakdown = %+v, want %d rows under %q", got, skipped, event.SkipLowBitrate)
	}
	if snap.Aggregates.SizeRatio.Counted != int64(done-1) {
		t.Errorf("size ratio counted %d rows, want the %d done rows that recorded sizes",
			snap.Aggregates.SizeRatio.Counted, done-1)
	}
	// The one done row newStore seeds carries no outcome at all - excluded and counted,
	// never folded in as a zero.
	if snap.Aggregates.SizeRatio.Excluded != 1 {
		t.Errorf("size ratio excluded = %d, want 1 (the outcome-less done row)", snap.Aggregates.SizeRatio.Excluded)
	}
	if snap.Aggregates.EncodeMs.Counted != int64(done-1) || snap.Aggregates.VmafMean.Counted != int64(done-1) {
		t.Errorf("encode/vmaf counted %d/%d, want %d each",
			snap.Aggregates.EncodeMs.Counted, snap.Aggregates.VmafMean.Counted, done-1)
	}
}

// Every published figure states the set it covers, and a figure that is NOT over its
// whole set has to say what bounds it. Nothing published today is bounded - which is the
// assertion, not an omission: an unstated window is exactly the failure mode the phase
// names, so `window` is on the wire for every figure and empty for every figure, and the
// projection is proved to carry a bound when one exists.
func TestSnapshot_EveryAggregateStatesTheSetItCovers(t *testing.T) {
	h := newHarness(t, "")
	snap := snapshotOf(t, h.hub)
	a := snap.Aggregates

	for name, cov := range map[string][2]string{
		"outcomes":       {a.Outcomes.Covers, a.Outcomes.Window},
		"skips_by_guard": {a.SkipsByGuard.Covers, a.SkipsByGuard.Window},
		"size_ratio":     {a.SizeRatio.Covers, a.SizeRatio.Window},
		"encode_ms":      {a.EncodeMs.Covers, a.EncodeMs.Window},
		"vmaf_mean":      {a.VmafMean.Covers, a.VmafMean.Window},
		"vmaf_min":       {a.VmafMin.Covers, a.VmafMin.Window},
	} {
		if cov[0] == "" {
			t.Errorf("%s ships no `covers` - a figure whose set is unstated will be read as covering the whole library", name)
		}
		if !strings.Contains(cov[0], "ledger") {
			t.Errorf("%s covers %q, which does not name the ledger it is over", name, cov[0])
		}
		if cov[1] != "" {
			t.Errorf("%s claims window %q but is computed over its whole matching set", name, cov[1])
		}
	}

	// A bounded figure states its bound ALONGSIDE the figure, on the wire, in the same
	// object. This drives the projection with a windowed aggregate to prove the
	// statement travels rather than being dropped on the way out.
	windowed := spreadOf(figureReading[store.Spread]{served: true, value: store.Spread{
		Coverage: store.Coverage{Set: "done rows in the ledger", Window: "the most recent 200 rows"},
		Counted:  5,
	}})
	if windowed.Window != "the most recent 200 rows" || windowed.Covers != "done rows in the ledger" {
		t.Errorf("a bounded figure lost its window on the wire: %+v", windowed)
	}
	body, err := json.Marshal(windowed)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(body), `"window":"the most recent 200 rows"`) {
		t.Errorf("the window is not stated alongside the figure: %s", body)
	}
}

// A figure nobody could compute is "no data", on the wire, as explicit nulls - never 0,
// never an average of 0, and never an empty breakdown that reads as a set of zero
// counts. Asserted on the raw bytes, because the distinction only exists there:
// decoding into a struct turns null and 0 into the same Go value, and a client that
// read 0 would publish a fabricated library-wide statistic.
func TestSnapshot_AnAggregateWithNoDataIsNullNotZero(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	// A done row with NO recorded outcome: the shape of every row written before the
	// outcome columns existed.
	mustClaim(t, st, "/lib/unmeasured.mkv", "1:1")
	if err := st.Finish(ctx, "/lib/unmeasured.mkv", "1:1", store.Done, nil, 3); err != nil {
		t.Fatal(err)
	}

	ctrl := NewController(ctx, func(context.Context) error { return nil }, discard())
	hub := NewHub(st, ctrl, discard())
	data, err := hub.SnapshotJSON(ctx)
	if err != nil {
		t.Fatalf("SnapshotJSON: %v", err)
	}
	body := string(data)

	for _, want := range []string{`"min":null`, `"mean":null`, `"max":null`, `"excluded":1`} {
		if !strings.Contains(body, want) {
			t.Errorf("an unmeasured aggregate must ship %s\nbody: %s", want, body)
		}
	}
	if strings.Contains(body, `"mean":0`) || strings.Contains(body, `"min":0`) {
		t.Errorf("an unmeasured aggregate went out as a zero - that is a claim about a library nobody measured\nbody: %s", body)
	}
}

// One unreadable figure must cost exactly itself. buildSnapshot returns an error on any
// store read failure and broadcast then SKIPS the frame, so an aggregate read on that
// path would blank the live page for every subscriber the moment one query failed. This
// breaks a single aggregate and asserts the summary, the queue and the history still
// ship, the other figures still compute, and the broadcast still fires.
func TestSnapshot_OneUnreadableAggregateStillShipsEverythingElse(t *testing.T) {
	real := newStore(t)
	broken := aggStore{SQLite: real, breakOne: func(a store.Aggregates) store.Aggregates {
		a.VmafMean.Err = errors.New("simulated aggregate read failure")
		a.VmafMean.Counted, a.VmafMean.Mean = 0, nil
		return a
	}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl := NewController(ctx, func(context.Context) error { return nil }, discard())
	hub := NewHub(broken, ctrl, discard())
	srv := New(ctx, config.Config{}, secret.Value{}, secret.Value{}, broken, ctrl, hub, nil, discard())

	snap := snapshotOf(t, hub)
	if snap.Summary[string(store.Done)] != 1 || len(snap.Queue) != 1 || len(snap.History) != 1 {
		t.Fatalf("a failing aggregate suppressed the snapshot's rows: summary=%v queue=%d history=%d",
			snap.Summary, len(snap.Queue), len(snap.History))
	}
	if snap.Aggregates.VmafMean.Available {
		t.Error("the broken figure is marked available")
	}
	if snap.Aggregates.VmafMean.Unavailable == "" {
		t.Error("the broken figure ships no unavailable statement, so the page cannot say why it is blank")
	}
	if snap.Aggregates.VmafMean.Mean != nil {
		t.Errorf("an unreadable figure published a value: %v", *snap.Aggregates.VmafMean.Mean)
	}
	for name, ok := range map[string]bool{
		"outcomes": snap.Aggregates.Outcomes.Available, "skips_by_guard": snap.Aggregates.SkipsByGuard.Available,
		"size_ratio": snap.Aggregates.SizeRatio.Available, "encode_ms": snap.Aggregates.EncodeMs.Available,
		"vmaf_min": snap.Aggregates.VmafMin.Available,
	} {
		if !ok {
			t.Errorf("%s went unavailable because a DIFFERENT figure failed", name)
		}
	}

	// The broadcast still fires - a subscriber gets the frame, it is not skipped.
	go hub.Run(ctx)
	sub, unsub := hub.Subscribe(ctx)
	defer unsub()
	drainFrames(sub) // the subscription's own first frame; the broadcast is the subject here
	hub.Observe(event.Event{Path: "/lib/x.mkv", Status: store.Encoding})
	select {
	case data := <-sub:
		var got snapshot
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("broadcast frame is not a snapshot: %v", err)
		}
		if got.Summary[string(store.Done)] != 1 {
			t.Errorf("the broadcast frame lost its summary: %+v", got.Summary)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no broadcast after an event - one failing aggregate skipped the frame for every subscriber")
	}

	// And the read endpoints answer too, rather than 500ing on the failed figure.
	ts := httptest.NewServer(srv)
	defer ts.Close()
	var state controlState
	getJSON(t, ts.URL+"/api/summary", &state)
	if state.Summary[string(store.Done)] != 1 {
		t.Errorf("/api/summary lost its counts to a failing aggregate: %+v", state)
	}
	if state.Aggregates.VmafMean.Available || !state.Aggregates.SizeRatio.Available {
		t.Errorf("/api/summary reported the wrong figures as unavailable: %+v", state.Aggregates)
	}
	var q struct {
		Queue []jobDTO `json:"queue"`
	}
	getJSON(t, ts.URL+"/api/queue", &q)
	if len(q.Queue) != 1 {
		t.Errorf("/api/queue lost its rows to a failing aggregate: %+v", q.Queue)
	}
}

// The new fields widen what the unauthenticated read surface says about the LIBRARY and
// must widen nothing about a FILE. Two halves: the endpoints carrying them still need no
// authorization (the localhost bind stays the control, exactly as before), and the
// aggregates object contains no per-file datum - no path, no worker, no fingerprint, and
// no key outside the published aggregate vocabulary.
func TestSnapshot_AggregatesAddNoAuthorizationAndNoPerFileDatum(t *testing.T) {
	h := newHarness(t, "a-token-is-configured") // control IS gated; reads must not be
	ctx := context.Background()
	mustClaim(t, h.st, "/lib/a-very-distinctive-path.mkv", "9:9")
	src, out := int64(9_000_000), int64(3_000_000)
	if err := h.st.Finish(ctx, "/lib/a-very-distinctive-path.mkv", "9:9", store.Done,
		&store.Outcome{Encoder: "cpu", SourceBytes: &src, OutputBytes: &out}, 3); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	// No Authorization header anywhere below.
	for _, path := range []string{"/api/summary", "/api/events"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		code := resp.StatusCode
		_ = resp.Body.Close()
		if code != http.StatusOK {
			t.Errorf("GET %s with no token = %d, want 200 - the aggregates must not add an authorization requirement", path, code)
		}
	}

	// Peel the aggregates object out of the summary response and inspect it on its own.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(getRaw(t, ts.URL+"/api/summary")), &raw); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	aggRaw, ok := raw["aggregates"]
	if !ok {
		t.Fatal("/api/summary carries no aggregates")
	}
	agg := string(aggRaw)
	for _, forbidden := range []string{"a-very-distinctive-path", "/lib/", ".mkv", `"path"`, `"worker"`, `"fingerprint"`} {
		if strings.Contains(agg, forbidden) {
			t.Errorf("the aggregates expose %q - a per-file datum has leaked into a library-wide figure\n%s", forbidden, agg)
		}
	}

	// Stronger than a substring hunt: every key inside every aggregate is from the
	// published vocabulary, so a future field cannot arrive here unnoticed.
	var members map[string]map[string]json.RawMessage
	if err := json.Unmarshal(aggRaw, &members); err != nil {
		t.Fatalf("decode aggregates: %v", err)
	}
	// age_seconds is here deliberately (S0096): it is how old the VALUE being served is,
	// a fact about the read rather than about any file, and it names nothing a library
	// contains. It is what lets a figure be published from a bounded refresh without
	// being published as though it had been computed for this frame.
	allowed := map[string]bool{
		"available": true, "unavailable": true, "covers": true, "window": true,
		"age_seconds": true,
		"counted":     true, "excluded": true, "min": true, "mean": true, "max": true, "buckets": true,
	}
	for name, fields := range members {
		for k := range fields {
			if !allowed[k] {
				t.Errorf("aggregate %q ships unpublished key %q", name, k)
			}
		}
	}
	// A breakdown's bucket keys are the closed vocabularies the API already ships per
	// row (a status, or an engine guard token) - never anything file-specific.
	var breakdown struct {
		Buckets []bucketDTO `json:"buckets"`
	}
	if err := json.Unmarshal(members["skips_by_guard"]["buckets"], &breakdown.Buckets); err != nil && len(members["skips_by_guard"]["buckets"]) > 4 {
		t.Fatalf("decode buckets: %v", err)
	}
	for _, b := range breakdown.Buckets {
		if strings.ContainsAny(b.Key, "/.") {
			t.Errorf("skip bucket key %q looks like a path, not a guard token", b.Key)
		}
	}
}

func getRaw(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return string(b)
}

// --- the authorization posture behind a reverse proxy ------------------------
//
// The read endpoints are "protected by the localhost-default bind,
// not a token". The moment a reverse proxy fronts this daemon that bind protects
// nothing and the proxy is the only barrier, and the whole safety argument for such a
// deployment rests on ONE property of this package: a proxy-supplied identity header is
// never authorization for a mutating endpoint. Only a matching bearer token is.
//
// The property holds. These tests LOCK it, so a later refactor that reads Remote-User
// "because the proxy already authenticated the request" reds here rather than shipping a
// control surface a forgeable header can start a scan on.

// identityHeaderSet is one shape a forward-auth proxy is known to add.
type identityHeaderSet struct {
	name    string
	headers map[string]string
}

// allProxyIdentityHeaders is the Authelia Remote-* set plus the X-Forwarded-*
// equivalents, as one request would carry them.
var allProxyIdentityHeaders = map[string]string{
	"Remote-User":        "rowan",
	"Remote-Groups":      "admins,media",
	"Remote-Email":       "rowan@example.invalid",
	"Remote-Name":        "Rowan Vale",
	"X-Forwarded-User":   "rowan",
	"X-Forwarded-Email":  "rowan@example.invalid",
	"X-Forwarded-Proto":  "https",
	"X-Forwarded-Host":   "holdfast.example.invalid",
	"X-Forwarded-For":    "192.168.0.10",
	"X-Forwarded-Method": "POST",
}

// proxyIdentityHeaderSets is every combination asserted: all of them at once, and each
// identity header on its own. A surface that honoured ONE of these and not the others
// would be no better than one that honoured all of them, so each is asserted rather
// than sampled.
func proxyIdentityHeaderSets() []identityHeaderSet {
	sets := []identityHeaderSet{{name: "every proxy identity header at once", headers: allProxyIdentityHeaders}}
	for _, h := range []string{
		"Remote-User", "Remote-Groups", "Remote-Email", "Remote-Name",
		"X-Forwarded-User", "X-Forwarded-Email",
	} {
		sets = append(sets, identityHeaderSet{name: h + " alone", headers: map[string]string{h: allProxyIdentityHeaders[h]}})
	}
	return sets
}

var mutatingEndpoints = []string{"/api/rescan", "/api/pause", "/api/resume"}

// assertNothingChanged proves a refusal was a refusal: no scan started, and the pause
// flag is exactly where it was. A 403 that had already kicked a scan would be a refusal
// in the status line only.
func assertNothingChanged(t *testing.T, h *harness, wasPaused bool) {
	t.Helper()
	select {
	case <-h.scanStarted:
		t.Fatal("a refused request started a scan")
	case <-time.After(150 * time.Millisecond):
	}
	if h.ctrl.Scanning() {
		t.Fatal("a refused request left the controller scanning")
	}
	if h.ctrl.Paused() != wasPaused {
		t.Fatalf("a refused request changed the pause state: paused=%v, want %v", h.ctrl.Paused(), wasPaused)
	}
}

// With NO control token configured the mutating endpoints are disabled outright: 403 to
// every caller, however the request is dressed. That is the posture a proxied deployment
// ships with the token unset - the proxy authenticates a surface whose controls are
// already off.
func TestProxyIdentityHeaders_NoTokenConfigured_403AndNothingChanged(t *testing.T) {
	for _, set := range proxyIdentityHeaderSets() {
		for _, ep := range mutatingEndpoints {
			t.Run(set.name+" "+ep, func(t *testing.T) {
				h := newHarness(t, "") // no control token configured
				ts := httptest.NewServer(h.srv)
				defer ts.Close()
				wasPaused := h.ctrl.Paused()

				code, body := postWithHeaders(t, ts.URL+ep, set.headers)
				if code != http.StatusForbidden {
					t.Fatalf("POST %s with %s: code %d, want 403 (body %q)", ep, set.name, code, body)
				}
				assertNothingChanged(t, h, wasPaused)
			})
		}
	}
}

// With a control token CONFIGURED, a proxy identity header is still no substitute for
// it: no Authorization header means 401, whatever the proxy claims about who the caller
// is.
func TestProxyIdentityHeaders_TokenConfigured_401AndNothingChanged(t *testing.T) {
	for _, set := range proxyIdentityHeaderSets() {
		for _, ep := range mutatingEndpoints {
			t.Run(set.name+" "+ep, func(t *testing.T) {
				h := newHarness(t, "a-real-control-token")
				ts := httptest.NewServer(h.srv)
				defer ts.Close()
				wasPaused := h.ctrl.Paused()

				code, body := postWithHeaders(t, ts.URL+ep, set.headers)
				if code != http.StatusUnauthorized {
					t.Fatalf("POST %s with %s: code %d, want 401 (body %q)", ep, set.name, code, body)
				}
				assertNothingChanged(t, h, wasPaused)
			})
		}
	}
}

// A bearer token that does not match is 401 whether or not proxy identity headers
// accompany it: the headers must not upgrade a wrong token into a right one, and must
// not weaken the comparison either.
func TestWrongBearer_Is401_WithAndWithoutProxyIdentityHeaders(t *testing.T) {
	for _, withHeaders := range []bool{false, true} {
		for _, ep := range mutatingEndpoints {
			name := ep + " bare"
			if withHeaders {
				name = ep + " with proxy identity headers"
			}
			t.Run(name, func(t *testing.T) {
				h := newHarness(t, "a-real-control-token")
				ts := httptest.NewServer(h.srv)
				defer ts.Close()
				wasPaused := h.ctrl.Paused()

				headers := map[string]string{"Authorization": "Bearer not-the-token"}
				if withHeaders {
					for k, v := range allProxyIdentityHeaders {
						headers[k] = v
					}
				}
				code, body := postWithHeaders(t, ts.URL+ep, headers)
				if code != http.StatusUnauthorized {
					t.Fatalf("POST %s with a wrong bearer: code %d, want 401 (body %q)", ep, code, body)
				}
				assertNothingChanged(t, h, wasPaused)
			})
		}
	}
}

// The read endpoints are UNAUTHENTICATED BY DESIGN, and this asserts it rather than
// leaving it assumed. A deployment behind a proxy claims the proxy is the ONLY barrier
// in front of the read API; that claim is only true if these really do
// answer a credential-less request. If this ever starts failing because holdfast grew
// read authentication of its own, that deployment's statement needs rewriting - which is
// exactly why it is asserted here.
func TestReadEndpoints_AnswerWithNoCredentialsOfAnyKind(t *testing.T) {
	h := newHarness(t, "a-real-control-token") // even WITH control enabled
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.hub.Run(ctx)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	for _, ep := range []string{"/api/summary", "/api/queue", "/api/history", "/api/events"} {
		t.Run(ep, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+ep, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET %s: %v", ep, err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s with no credentials: status %d, want 200", ep, resp.StatusCode)
			}
			if ch := resp.Header.Get("WWW-Authenticate"); ch != "" {
				t.Fatalf("GET %s challenged for credentials: %q", ep, ch)
			}
		})
	}
}

// A proxy in the path makes a dropped SSE connection ordinary rather than exceptional:
// an idle timeout, a dynamic-config hot reload, a restarted proxy. EventSource
// reconnects by itself, and the page comes back CORRECT without a reload only if the
// new connection's first message is a FULL snapshot rather than a delta whose base the
// client missed.
func TestSSE_AReconnectGetsAFullSnapshotAsItsFirstMessage(t *testing.T) {
	h := newHarness(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.hub.Run(ctx)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()

	open := func() *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/events: %v", err)
		}
		return resp
	}

	// First connection: read its snapshot, then DROP it mid-stream.
	first := open()
	if ev, _ := readSSEFrame(t, first.Body, 2*time.Second); ev != "snapshot" {
		t.Fatalf("first connection's first event = %q, want snapshot", ev)
	}
	_ = first.Body.Close()

	// Something happens while the client is away, so a client replaying only deltas
	// from its reconnect point would be wrong rather than merely stale.
	mustClaim(t, h.st, "/lib/arrived-while-away.mkv", "9:9")

	second := open()
	defer func() { _ = second.Body.Close() }()
	ev, data := readSSEFrame(t, second.Body, 2*time.Second)
	if ev != "snapshot" {
		t.Fatalf("reconnect's first event = %q, want snapshot", ev)
	}
	var snap snapshot
	if err := json.Unmarshal([]byte(data), &snap); err != nil {
		t.Fatalf("reconnect's first frame is not snapshot JSON: %v (%q)", err, data)
	}
	// FULL, not a delta: summary, queue and history are all there, and the row that
	// arrived while the client was disconnected is in it.
	if snap.Summary[string(store.Done)] != 1 {
		t.Fatalf("reconnect snapshot lost the terminal rows: %+v", snap.Summary)
	}
	if len(snap.History) != 1 {
		t.Fatalf("reconnect snapshot carries %d history rows, want the full history", len(snap.History))
	}
	sawNewRow := false
	for _, j := range snap.Queue {
		if j.Path == "/lib/arrived-while-away.mkv" {
			sawNewRow = true
		}
	}
	if !sawNewRow {
		t.Fatalf("the row that arrived during the disconnect is missing from the reconnect snapshot: %+v", snap.Queue)
	}
	if len(snap.Queue) < 2 {
		t.Fatalf("reconnect snapshot carries %d queue rows, want the whole queue", len(snap.Queue))
	}
}

// subscriberCount reads the hub's live subscriber set. In-package on purpose: a leaked
// subscription is invisible from the wire - the symptom is a hub holding a channel
// nobody drains.
func subscriberCount(h *Hub) int { return h.subscriberCount() }

// drainFrames empties whatever is already waiting on a subscription channel. Subscribe
// seeds each new subscriber with its own first frame (S0096), so a test whose subject is
// a LATER publish takes that one off first rather than reading it and calling it the
// broadcast it was waiting for.
func drainFrames(ch <-chan []byte) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// A proxy makes cancelled requests routine: a client that navigates away, a health probe
// that gives up, a proxy that times its upstream out during a reload. If the request
// dies between Subscribe and the first write, the subscription must go with it -
// otherwise every such probe leaves a channel in the hub nobody drains.
func TestSSE_ARequestCancelledBeforeTheFirstEventLeaksNoSubscriber(t *testing.T) {
	h := newHarness(t, "")
	hubCtx, cancelHub := context.WithCancel(context.Background())
	defer cancelHub()
	go h.hub.Run(hubCtx)

	if n := subscriberCount(h.hub); n != 0 {
		t.Fatalf("hub starts with %d subscribers, want 0", n)
	}

	// Cancelled BEFORE the handler runs, so no event can have been written yet.
	reqCtx, cancelReq := context.WithCancel(context.Background())
	cancelReq()
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.srv.ServeHTTP(rec, req); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the SSE handler did not return on a request cancelled before the first event")
	}

	if body := rec.Body.String(); strings.Contains(body, "event: snapshot") {
		t.Fatalf("a snapshot was written for a request cancelled before the first event: %q", body)
	}
	if n := subscriberCount(h.hub); n != 0 {
		t.Fatalf("the cancelled request left %d subscriber(s) in the hub", n)
	}

	// And the hub still publishes: a later event reaches a live subscriber promptly, so
	// nothing the cancelled request left behind blocks a publisher.
	ch, unsub := h.hub.Subscribe(context.Background())
	defer unsub()
	drainFrames(ch) // the subscription's own first frame; the later publish is the subject
	h.hub.Trigger()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("a later publisher never reached a live subscriber after a cancelled request")
	}
}

// postWithHeaders POSTs with an arbitrary header set (proxy identity headers, a bearer
// token, or both) and returns the status and body.
func postWithHeaders(t *testing.T, url string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		t.Fatalf("new request %s: %v", url, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// --- would-transcode under a live engine (S0172) ------------------------------
//
// "Live" is a process serving with `dry_run: false`, "dry" one serving with `dry_run: true`.
// N is the ledger's would-transcode rows and P its pending rows. Every case reads a REAL
// store through the real handler, hub and collector; the setting reaches them the way
// `holdfast serve` hands it over, through SetLiveEngine.

// liveFixtureP and liveFixtureN are the pending and would-transcode rows liveFixture seeds.
const (
	liveFixtureP = 2
	liveFixtureN = 3
)

// liveFixture seeds a ledger a dry run left behind and a real run has started on: P
// pending rows, N would-transcode rows written over real files under lib, and one row in
// each of encoding, done, skipped and failed. It returns the store, the paths of the
// would-transcode rows and the whole ledger's per-status counts as the store reads them.
func liveFixture(t *testing.T) (st *store.SQLite, candidates []string, ledger map[store.Status]int) {
	t.Helper()
	ctx := context.Background()
	var err error
	if st, err = store.Open(filepath.Join(t.TempDir(), "jobs.db")); err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	lib := t.TempDir()

	// Pending first: RecoverStale returns every claimed row to pending.
	for i := 0; i < liveFixtureP; i++ {
		mustClaim(t, st, filepath.Join(lib, "pending"+strconv.Itoa(i)+".mkv"), "p:p")
	}
	if _, err := st.RecoverStale(ctx); err != nil {
		t.Fatalf("RecoverStale: %v", err)
	}
	for i := 0; i < liveFixtureN; i++ {
		p := filepath.Join(lib, "candidate"+strconv.Itoa(i)+".mkv")
		if err := os.WriteFile(p, []byte("the bytes of candidate "+strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, p)
		seedCandidate(t, st, p, "c:c", &store.Outcome{
			SourceCodec: "h264", SourceBytes: i64p(int64(1000 + i)), TargetPath: p,
			Decision: store.Decision{LibraryRoot: lib, ProfileDigest: "digest-" + strconv.Itoa(i)},
		})
	}
	for name, status := range map[string]store.Status{
		"done.mkv": store.Done, "skipped.mkv": store.Skipped, "failed.mkv": store.Failed,
	} {
		p := filepath.Join(lib, name)
		mustClaim(t, st, p, "t:t")
		if err := st.Finish(ctx, p, "t:t", status, &store.Outcome{Reason: "seeded"}, 3); err != nil {
			t.Fatalf("Finish(%s): %v", status, err)
		}
	}
	mustClaim(t, st, filepath.Join(lib, "encoding.mkv"), "e:e")
	if err := st.Advance(ctx, filepath.Join(lib, "encoding.mkv"), "e:e", store.Encoding); err != nil {
		t.Fatal(err)
	}

	if ledger, err = st.Summary(ctx); err != nil {
		t.Fatal(err)
	}
	if ledger[store.Pending] != liveFixtureP || ledger[store.WouldTranscode] != liveFixtureN {
		t.Fatalf("the fixture holds %d pending and %d would-transcode rows, want %d and %d: %v",
			ledger[store.Pending], ledger[store.WouldTranscode], liveFixtureP, liveFixtureN, ledger)
	}
	return st, candidates, ledger
}

// servedOver wires a server, hub and metric set over st the way `holdfast serve` does,
// with the engine live or dry.
func servedOver(t *testing.T, st store.Store, live bool) (*httptest.Server, *Hub) {
	t.Helper()
	ctx := context.Background()
	ctrl := NewController(ctx, func(context.Context) error { return nil }, discard())
	hub := NewHub(st, ctrl, discard())
	hub.SetLiveEngine(live)
	mx := metrics.New(st, nil)
	mx.SetLiveEngine(live)
	ts := httptest.NewServer(New(ctx, configZero(), secret.Value{}, secret.Value{}, st, ctrl, hub, mx.Handler(), discard()))
	t.Cleanup(ts.Close)
	return ts, hub
}

// polledSummary is the `summary` map of GET /api/summary.
func polledSummary(t *testing.T, base string) map[string]int {
	t.Helper()
	var got controlState
	getJSON(t, base+"/api/summary", &got)
	return got.Summary
}

// streamedSummary is the `summary` map of the first frame GET /api/events publishes.
func streamedSummary(t *testing.T, base string) map[string]int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	event, data := readSSEFrame(t, resp.Body, 5*time.Second)
	if event != "snapshot" {
		t.Fatalf("first SSE event = %q, want snapshot", event)
	}
	var snap snapshot
	if err := json.Unmarshal([]byte(data), &snap); err != nil {
		t.Fatalf("SSE data is not a snapshot: %v", err)
	}
	return snap.Summary
}

var queueDepthSample = regexp.MustCompile(`(?m)^holdfast_queue_depth\{state="([^"]*)"\} (\S+)$`)

// scrapedDepth is every holdfast_queue_depth sample of GET /metrics, by state.
func scrapedDepth(t *testing.T, base string) map[string]int {
	t.Helper()
	resp, err := http.Get(base + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics = %d", resp.StatusCode)
	}
	out := map[string]int{}
	for _, m := range queueDepthSample.FindAllStringSubmatch(string(body), -1) {
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			t.Fatalf("holdfast_queue_depth{state=%q} is not a number: %q", m[1], m[2])
		}
		out[m[1]] = int(v)
	}
	return out
}

// foldedLedger is the per-status counts a live engine must report for ledger, written out
// here independently of the code under test: would-transcode leaves, pending gains it.
func foldedLedger(ledger map[store.Status]int) map[string]int {
	out := map[string]int{}
	for st, n := range ledger {
		out[string(st)] = n
	}
	out["pending"] += out["would-transcode"]
	delete(out, "would-transcode")
	return out
}

// TestS0172_AC1_LiveSummaryCountsWouldTranscodeInsidePending grades [AC-1]: under a live
// engine the summary map has no would-transcode key, pending is P + N, and every other
// status is exactly what the ledger holds.
func TestS0172_AC1_LiveSummaryCountsWouldTranscodeInsidePending(t *testing.T) {
	st, _, ledger := liveFixture(t)
	ts, _ := servedOver(t, st, true)

	got := polledSummary(t, ts.URL)

	if n, ok := got["would-transcode"]; ok {
		t.Errorf("a live engine's summary carries a would-transcode key (%d)", n)
	}
	if got["pending"] != liveFixtureP+liveFixtureN {
		t.Errorf("pending = %d, want P + N = %d", got["pending"], liveFixtureP+liveFixtureN)
	}
	for _, status := range []store.Status{store.Encoding, store.Done, store.Skipped, store.Failed} {
		if got[string(status)] != ledger[status] || ledger[status] != 1 {
			t.Errorf("%s = %d, the ledger holds %d", status, got[string(status)], ledger[status])
		}
	}
	if want := foldedLedger(ledger); !reflect.DeepEqual(got, want) {
		t.Errorf("summary = %v, want %v", got, want)
	}
}

// TestS0172_AC2_LiveSnapshotSummaryIsThePolledSummary grades [AC-2]: the SSE snapshot's
// summary map is identical, key for key and count for count, to GET /api/summary's over
// the same ledger - on the first frame and on a frame a later transition publishes.
func TestS0172_AC2_LiveSnapshotSummaryIsThePolledSummary(t *testing.T) {
	st, _, ledger := liveFixture(t)
	ts, hub := servedOver(t, st, true)

	polled, streamed := polledSummary(t, ts.URL), streamedSummary(t, ts.URL)
	if !reflect.DeepEqual(polled, streamed) {
		t.Errorf("the stream and the poll disagree over one ledger:\n stream %v\n poll   %v", streamed, polled)
	}
	if _, ok := streamed["would-transcode"]; ok || streamed["pending"] != liveFixtureP+liveFixtureN {
		t.Errorf("the SSE snapshot's summary is not the live reading: %v", streamed)
	}
	if want := foldedLedger(ledger); !reflect.DeepEqual(streamed, want) {
		t.Errorf("the SSE snapshot's summary = %v, want %v", streamed, want)
	}

	// A broadcast frame goes through the same rule as the first one.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.Run(ctx)
	ch, unsub := hub.Subscribe(ctx)
	defer unsub()
	drainFrames(ch)
	hub.Trigger()
	select {
	case data := <-ch:
		var snap snapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(snap.Summary, polled) {
			t.Errorf("a broadcast frame's summary = %v, the poll says %v", snap.Summary, polled)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no broadcast frame arrived")
	}
}

// TestS0172_AC4_LiveGaugeAndSummaryShareOneVocabulary grades [AC-4]: for one ledger state
// the set of `state` label values on holdfast_queue_depth equals the set of keys in the
// summary map, and each label's value equals that key's count.
func TestS0172_AC4_LiveGaugeAndSummaryShareOneVocabulary(t *testing.T) {
	st, _, _ := liveFixture(t)
	ts, _ := servedOver(t, st, true)

	summary, depth := polledSummary(t, ts.URL), scrapedDepth(t, ts.URL)

	if len(depth) == 0 {
		t.Fatal("/metrics carries no holdfast_queue_depth sample at all")
	}
	if !reflect.DeepEqual(summary, depth) {
		t.Errorf("the two surfaces report different vocabularies or counts for one ledger:\n summary     %v\n queue depth %v",
			summary, depth)
	}
	if _, ok := depth["would-transcode"]; ok {
		t.Errorf("a live engine's gauge carries state=\"would-transcode\": %v", depth)
	}
}

// TestS0172_AC5_DrySummaryReportsWouldTranscodeAsItself grades [AC-5] on the summary and
// the stream (internal/metrics grades the gauge): under a dry engine, and for a hub nobody
// told either way, would-transcode is its own key with value N and pending is P.
func TestS0172_AC5_DrySummaryReportsWouldTranscodeAsItself(t *testing.T) {
	st, _, ledger := liveFixture(t)
	asLedger := map[string]int{}
	for status, n := range ledger {
		asLedger[string(status)] = n
	}

	dry, _ := servedOver(t, st, false)
	// A hub SetLiveEngine was never called on: the constructors' zero value.
	h := newHarnessOn(t, st, "", "")
	untold := httptest.NewServer(h.srv)
	defer untold.Close()

	for name, base := range map[string]string{"dry": dry.URL, "never told": untold.URL} {
		for surface, got := range map[string]map[string]int{
			"summary": polledSummary(t, base), "stream": streamedSummary(t, base),
		} {
			if got["would-transcode"] != liveFixtureN || got["pending"] != liveFixtureP {
				t.Errorf("%s %s: would-transcode = %d and pending = %d, want %d and %d",
					name, surface, got["would-transcode"], got["pending"], liveFixtureN, liveFixtureP)
			}
			if !reflect.DeepEqual(got, asLedger) {
				t.Errorf("%s %s = %v, want the ledger's own counts %v", name, surface, got, asLedger)
			}
		}
	}
	if depth := scrapedDepth(t, dry.URL); !reflect.DeepEqual(depth, asLedger) {
		t.Errorf("the dry gauge = %v, want the ledger's own counts %v", depth, asLedger)
	}
}

// TestS0172_AC6_TheRelabelConservesTheTotal grades [AC-6]: live or dry, on the summary,
// the stream and the gauge, the reported counts sum to the number of rows in the ledger.
func TestS0172_AC6_TheRelabelConservesTheTotal(t *testing.T) {
	st, _, ledger := liveFixture(t)
	rows := 0
	for _, n := range ledger {
		rows += n
	}
	if rows != liveFixtureP+liveFixtureN+4 {
		t.Fatalf("the fixture holds %d rows", rows)
	}
	all, err := st.List(context.Background(), nil, 0)
	if err != nil || len(all) != rows {
		t.Fatalf("List: %d rows, %v; the ledger counts %d", len(all), err, rows)
	}

	for _, live := range []bool{true, false} {
		ts, _ := servedOver(t, st, live)
		for surface, got := range map[string]map[string]int{
			"summary": polledSummary(t, ts.URL), "stream": streamedSummary(t, ts.URL), "gauge": scrapedDepth(t, ts.URL),
		} {
			sum := 0
			for _, n := range got {
				sum += n
			}
			if sum != rows {
				t.Errorf("live=%v %s reports %d rows in total, the ledger holds %d: %v", live, surface, sum, rows, got)
			}
		}
	}
}

// TestS0172_AC7_LiveReadsLeaveTheLedgerAndTheLibraryUnchanged grades [AC-7]: reading the
// summary, the stream and /metrics under a live engine rewrites nothing. Every
// would-transcode row keeps its status and its recorded outcome, and every file those rows
// name is byte-identical. The server is handed the WRITE handle, so "wrote nothing" is a
// fact about the code and not about the door.
func TestS0172_AC7_LiveReadsLeaveTheLedgerAndTheLibraryUnchanged(t *testing.T) {
	st, candidates, _ := liveFixture(t)
	ctx := context.Background()

	digests := func() map[string][sha256.Size]byte {
		t.Helper()
		out := map[string][sha256.Size]byte{}
		for _, p := range candidates {
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("a file a would-transcode row names is gone: %v", err)
			}
			out[p] = sha256.Sum256(b)
		}
		return out
	}
	rows := func() []store.Job {
		t.Helper()
		jobs, err := st.List(ctx, nil, 0)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		return jobs
	}
	filesBefore, rowsBefore := digests(), rows()

	ts, _ := servedOver(t, st, true)
	for i := 0; i < 5; i++ {
		if got := polledSummary(t, ts.URL); got["pending"] != liveFixtureP+liveFixtureN {
			t.Fatalf("the reads under test are not the live reading: %v", got)
		}
		streamedSummary(t, ts.URL)
		scrapedDepth(t, ts.URL)
	}

	if !reflect.DeepEqual(filesBefore, digests()) {
		t.Error("a file a would-transcode row names changed under the reads")
	}
	rowsAfter := rows()
	if !reflect.DeepEqual(rowsBefore, rowsAfter) {
		t.Errorf("the ledger changed under the reads:\n before %+v\n after  %+v", rowsBefore, rowsAfter)
	}
	kept := 0
	for _, j := range rowsAfter {
		if j.Status != store.WouldTranscode {
			continue
		}
		kept++
		o := j.Outcome
		if o.SourceCodec != "h264" || o.SourceBytes == nil || *o.SourceBytes < 1000 || o.TargetPath != j.Path ||
			o.LibraryRoot != filepath.Dir(j.Path) || !strings.HasPrefix(o.ProfileDigest, "digest-") {
			t.Errorf("%s lost a recorded outcome field: %+v", j.Path, o)
		}
	}
	if kept != liveFixtureN {
		t.Errorf("%d rows still read would-transcode in the ledger, want all %d: the relabel is a "+
			"reading, never a rewrite", kept, liveFixtureN)
	}
}

// unreadableLedger is a store whose Summary fails: the dependency behind the per-status
// counts, outside the server's boundary.
type unreadableLedger struct{ *store.SQLite }

func (unreadableLedger) Summary(context.Context) (map[store.Status]int, error) {
	return nil, errors.New("database disk image is malformed")
}

// TestS0172_AC12_AnUnreadableLedgerIsStillA5xxUnderALiveEngine grades [AC-12]: when the
// ledger cannot be read, a live engine's /api/summary answers the 5xx it gives today and
// never a 200 carrying a partial or folded map.
func TestS0172_AC12_AnUnreadableLedgerIsStillA5xxUnderALiveEngine(t *testing.T) {
	st, _, _ := liveFixture(t)
	bodies := map[bool]string{}
	for _, live := range []bool{true, false} {
		ts, _ := servedOver(t, unreadableLedger{st}, live)
		resp, err := http.Get(ts.URL + "/api/summary")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("live=%v: GET /api/summary over an unreadable ledger = %d, want 500", live, resp.StatusCode)
		}
		for _, leak := range []string{"pending", "would-transcode", "{"} {
			if strings.Contains(string(body), leak) {
				t.Errorf("live=%v: the error response carries %q: %q", live, leak, body)
			}
		}
		bodies[live] = string(body)
	}
	if bodies[true] != bodies[false] || bodies[true] != "internal error reading summary\n" {
		t.Errorf("the live error response %q is not the one given today %q", bodies[true], bodies[false])
	}
}
