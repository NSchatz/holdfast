package enginetest

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// A path accepted over HTTP is not yet a path that may be replaced: storage mounted under a
// root after the start is refused when the queue hands the file on, whichever endpoint took
// it. The same event's other file, in a folder nothing was mounted over, goes through.
func TestSubmissions_StorageMountedAfterTheStartIsRefusedByEveryEndpoint(t *testing.T) {
	for name, send := range map[string]func(t *testing.T, h *webhookHarness) int{
		"POST /api/scan": func(t *testing.T, h *webhookHarness) int {
			code, _ := h.submitAs(t, hookControlTok, filepath.Join(h.root, hookEp1), filepath.Join(h.root, hookFilm))
			return code
		},
		"webhook": func(t *testing.T, h *webhookHarness) int {
			code := h.post(t, "sonarr", hookFixture(t, "sonarr-download-episodefile.json")).code
			if code != http.StatusAccepted {
				return code
			}
			return h.post(t, "radarr", hookFixture(t, "radarr-download-moviefile.json")).code
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWebhookHarness(t, hookTok)
			late, film := h.want(t, hookEp1), h.want(t, hookFilm)
			// The first folder under the root on the way to the episode, mounted late.
			rel, err := filepath.Rel(h.root, late)
			if err != nil {
				t.Fatal(err)
			}
			nas := filepath.Join(h.root, strings.Split(rel, string(filepath.Separator))[0])

			var mounted atomic.Bool
			view := func() startup.Platform {
				return unlistedUntil{Platform: startup.System(func(p string) (string, error) {
					if mounted.Load() && strings.HasPrefix(p, nas) {
						return "nfs4", nil
					}
					return "ext4", nil
				}, func(p string) (bool, error) { return mounted.Load() && p == nas, nil }), hidden: nas, mounted: &mounted}
			}
			res := startup.Run(startup.Check{Roots: []string{h.root}, StateDir: t.TempDir(), Platform: view(), Fresh: view})
			if !res.Start {
				t.Fatalf("the fixture did not start: %+v", res.Causes)
			}
			h.eng.SetWalk(res)
			h.eng.Log = slog.New(slog.NewTextHandler(h.logs, nil))
			mounted.Store(true)

			if code := send(t, h); code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", code)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); h.subs.Run(ctx) }()
			for deadline := time.Now().Add(time.Minute); len(h.subs.Results()) < 2 && time.Now().Before(deadline); {
				time.Sleep(2 * time.Millisecond)
			}
			cancel()
			<-done

			claimed := map[string]bool{}
			for _, r := range h.subs.Results() {
				claimed[r.Path] = r.Claimed
			}
			if len(claimed) != 2 || claimed[late] || !claimed[film] {
				t.Errorf("claimed = %v, want %s refused and %s taken", claimed, late, film)
			}
			rows, err := h.st.List(context.Background(), []store.Status{store.Pending, store.Probing, store.Skipped, store.Failed}, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.Path == late {
					t.Errorf("the refused file has a ledger row: %+v", row)
				}
			}
			if !strings.Contains(h.logs.String(), "declaration="+nas) {
				t.Errorf("the refusal does not name the declaration for %s:\n%s", nas, h.logs.String())
			}
		})
	}
}

// unlistedUntil hides one folder from the startup walk until it is mounted, as a mount point
// made after the start would be.
type unlistedUntil struct {
	startup.Platform
	hidden  string
	mounted *atomic.Bool
}

func (p unlistedUntil) ReadDir(dir string) (startup.Info, []startup.Entry, error) {
	info, ents, err := p.Platform.ReadDir(dir)
	var out []startup.Entry
	for _, e := range ents {
		if p.mounted.Load() || filepath.Join(dir, e.Name) != p.hidden {
			out = append(out, e)
		}
	}
	return info, out, err
}

func (p unlistedUntil) Inspect(path string) (startup.Info, error) {
	if !p.mounted.Load() && path == p.hidden {
		return startup.Info{}, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	}
	return p.Platform.Inspect(path)
}
