package server

// POST /api/scan's place in the route set. What the endpoint accepts and refuses is graded
// against the real engine in internal/server/enginetest.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// ---- AC5a: no route beyond scan ----------------------------------------------

// The HTTP surface gains POST /api/scan and NOTHING else. requeue, restore and resolve are
// LOCAL commands by ratified operator decision, because each re-offers, overwrites or
// disposes of a media file on an operator's say-so - and POST /api/scan must not become a
// network-reachable spelling of any of them.
//
// The route set is read from the ROUTER, so a route added tomorrow is covered on the day
// it lands rather than when somebody remembers to add it to a list.
func TestScanEndpoint_AddsNoRouteBeyondScan(t *testing.T) {
	h := newHarness(t, "tok")
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	if h.srv.mux == nil {
		t.Fatal("the server holds no chi router, so its routes cannot be enumerated " +
			"and this check would pass over anything")
	}
	var routes chi.Routes = h.srv.mux
	var served []string
	if err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		served = append(served, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("walking the routes: %v", err)
	}

	// The whole API surface, as it stands with this work in. A route added without being
	// named here reds, which is the point: the decision this pins is about what the
	// surface IS, not about which words a route happens to contain.
	//
	// The four S0094 routes are named here because that item's criteria admit exactly
	// them, and each is on the right side of the line this test draws. `GET /api/search`
	// is a READ of the ledger, token-gated only because it serves per-file rows the capped
	// reads never have. The three `/api/exclusions` routes only ever WITHHOLD a path from
	// the pipeline or stop withholding one: the direction is out, never in, so none of them
	// is a network-reachable spelling of requeue, restore or resolve - S0094 criterion 13
	// is the assertion that holds that shut, and criterion 12 is why the removal exists.
	// The trailing slashes are chi's own rendering of a subrouter mounted at /exclusions.
	want := map[string]bool{
		"GET /api/summary": true, "GET /api/queue": true, "GET /api/history": true,
		"GET /api/events":  true,
		"POST /api/rescan": true, "POST /api/scan": true,
		"POST /api/pause": true, "POST /api/resume": true,
		"GET /api/search":         true,
		"GET /api/exclusions/":    true,
		"POST /api/exclusions/":   true,
		"DELETE /api/exclusions/": true,
		// S0128's self-describing surface. It is a pure READ of the router and the
		// response types - paths, methods, status codes, media types, field names and
		// field types - so it re-offers, overwrites and disposes of nothing.
		"GET /api/schema": true,
		// The health sweep's report is a READ: the sweep never changes a file, and nothing
		// on this route starts, stops or acts on one.
		"GET /api/health": true,
		// Playback evidence's report is a READ of what viewers' sessions said: nothing on this
		// route restores, re-encodes or releases a file, and the restore command it may name
		// is a LOCAL command an operator runs.
		"GET /api/playback": true,
		// The worker nodes and their leases are a READ of the hub's view and the lease
		// ledger: the route grants, ends, adopts and re-opens no lease, and it serves no
		// lease id, so nothing read here can be used to act on one.
		"GET /api/nodes": true,
		// The Sonarr and Radarr webhook intake (T28). Each is a second CALLER of the
		// targeted scan and nothing else: an accepted file goes through the same admission
		// step POST /api/scan uses, so neither re-offers a row a terminal answer closed,
		// restores an original or resolves a parked incident.
		"POST /api/webhook/sonarr": true,
		"POST /api/webhook/radarr": true,
		// The same two handlers under PUT, the other method an arr's connection sends.
		"PUT /api/webhook/sonarr": true,
		"PUT /api/webhook/radarr": true,
		// The worker-node lease endpoints (docs/design/nodes.md). A node leases one job's
		// encode and uploads its output into the working file the server named, where it is
		// only a candidate for the engine's own gates: none of the five re-offers a row a
		// terminal answer closed, restores an original or resolves a parked incident.
		"POST /api/node/v1/leases":                true,
		"POST /api/node/v1/leases/{id}/heartbeat": true,
		"PUT /api/node/v1/leases/{id}/output":     true,
		"POST /api/node/v1/leases/{id}/complete":  true,
		"POST /api/node/v1/leases/{id}/fail":      true,
		// The source stream of http mode: a read of one leased source by the holder of that
		// live lease. It offers no row again, restores nothing and resolves nothing.
		"GET /api/node/v1/leases/{id}/source": true,
	}
	for _, r := range served {
		// EVERY method under /api/ is the surface this pins, so a route added under PUT,
		// PATCH or any other method reds exactly as one under GET or POST does.
		_, route, _ := strings.Cut(r, " ")
		if !strings.HasPrefix(route, "/api/") {
			continue // the root page and /metrics are not the API surface
		}
		if !want[r] {
			t.Errorf("the HTTP surface serves %q, which this work did not put there and no criterion "+
				"admits. requeue, restore and resolve stay LOCAL commands by ratified operator decision", r)
		}
	}
	for r := range want {
		found := false
		for _, got := range served {
			if got == r {
				found = true
			}
		}
		if !found {
			t.Errorf("the router does not serve %q; the enumeration is not seeing the real surface", r)
		}
	}

	// And the shapes somebody would reach for are 404 or 405, asked with a VALID token so
	// the answer cannot be an authorization result in disguise.
	for _, path := range []string{
		"/api/requeue", "/api/restore", "/api/resolve", "/api/reopen",
		"/api/scan/requeue", "/api/jobs/requeue", "/requeue", "/restore",
	} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"paths":["/x.mkv"]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer tok")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s %s answered %d; re-opening a row, restoring an original and resolving a "+
					"parked incident must not be reachable over HTTP at all", method, path, resp.StatusCode)
			}
		}
	}
}
