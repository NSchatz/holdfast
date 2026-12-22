// Package enginetest is internal/server's tests that need the real engine behind the
// endpoint: POST /api/scan and the webhook intake over a real engine.Submissions. It holds
// tests only. They live apart from internal/server so that package's own tests do not
// import the engine, and a change to the engine does not run all of them.
package enginetest

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
)

// The two endpoints' answers as a client reads them, spelled here rather than taken from
// internal/server: the field names are the wire format, and a renamed one reds these tests.

type scanResult struct {
	Path      string `json:"path"`
	Accepted  bool   `json:"accepted"`
	Resolved  string `json:"resolved,omitempty"`
	Rule      string `json:"rule,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Retryable bool   `json:"retryable"`
}

type scanResponse struct {
	Accepted  int          `json:"accepted"`
	Rejected  int          `json:"rejected"`
	Rule      string       `json:"rule,omitempty"`
	Error     string       `json:"error,omitempty"`
	Retryable bool         `json:"retryable"`
	Results   []scanResult `json:"results"`
}

type webhookResult struct {
	Path      string `json:"path"`
	Mapped    string `json:"mapped,omitempty"`
	Accepted  bool   `json:"accepted"`
	Resolved  string `json:"resolved,omitempty"`
	Rule      string `json:"rule,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Retryable bool   `json:"retryable"`
}

type webhookResponse struct {
	App       string          `json:"app"`
	EventType string          `json:"event_type"`
	Accepted  int             `json:"accepted"`
	Rejected  int             `json:"rejected"`
	Rule      string          `json:"rule,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Retryable bool            `json:"retryable"`
	Results   []webhookResult `json:"results"`
}

// The two rule tokens of the request, rather than of a path, that these tests name.
const (
	ruleDuplicate = "duplicate-in-request"
	ruleQueueFull = "submission-queue-full"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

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

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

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
