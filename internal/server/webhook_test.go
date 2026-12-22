package server

// The path map's own arithmetic. The Sonarr and Radarr webhook intake is graded against the
// real engine in internal/server/enginetest, the rest of this test included.

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
)

// The credentials the node token's own test presents to the endpoints they do not open.
const (
	hookControlTok = "control-token-5b1e9a"
	hookReadTok    = "read-token-2f7c40"
	hookTok        = "webhook-token-c83d16"
)

func bearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func basic(user, password string) func(*http.Request) {
	return func(r *http.Request) { r.SetBasicAuth(user, password) }
}

const hookEp1 = "tv/Synthetic Series/Season 01/Synthetic Series - S01E01.mkv"

func TestWebhook_PathIsMappedBackThroughThePathMap(t *testing.T) {
	t.Run("the map direction is the reverse of the rescan client's", func(t *testing.T) {
		root := t.TempDir()
		// A path written in HOLDFAST's view of a mapped prefix is not the arr's view, and
		// the forward direction is never applied to it: from /tv to root/tv, never back.
		m := config.PathMap{{From: filepath.Join(root, "tv"), To: "/tv"}}
		if got, ok := mapWebhookPath(m, "/"+hookEp1); !ok || got != filepath.Join(root, hookEp1) {
			t.Errorf("mapWebhookPath = %q, %v, want the path under the root", got, ok)
		}
		if got, ok := mapWebhookPath(m, filepath.Join(root, hookEp1)); !ok || got != filepath.Join(root, hookEp1) {
			t.Errorf("a holdfast-view path was mapped forward to %q (ok=%v)", got, ok)
		}
		// A path that is not absolute is handed on untouched, for the engine to refuse.
		for _, sent := range []string{"", "tv/x.mkv", "./tv/x.mkv", "../tv/x.mkv", `C:\tv\x.mkv`, " /tv/x.mkv"} {
			if got, ok := mapWebhookPath(m, sent); !ok || got != sent {
				t.Errorf("mapWebhookPath(%q) = %q, %v, want it untouched", sent, got, ok)
			}
		}
		// An absolute path that is not clean is never mapped and never cleaned.
		for _, sent := range []string{
			"/tv/a/../b.mkv", "/tv/../b.mkv", "/tv/./b.mkv", "/tv//b.mkv", "//tv/b.mkv", "/tv/b.mkv/", "/tv/..", "/.", "/tv/b.mkv/.",
		} {
			if got, ok := mapWebhookPath(m, sent); ok || got != "" {
				t.Errorf("mapWebhookPath(%q) = %q, %v, want it refused", sent, got, ok)
			}
		}
		// The root itself and an ordinary clean path are clean.
		for _, sent := range []string{"/", "/tv", "/other/b.mkv"} {
			if _, ok := mapWebhookPath(m, sent); !ok {
				t.Errorf("mapWebhookPath(%q) refused a clean path", sent)
			}
		}
	})
}
