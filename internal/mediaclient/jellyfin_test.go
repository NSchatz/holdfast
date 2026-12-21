package mediaclient

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/secret"
)

// A synthetic Jellyfin library as `GET /Library/VirtualFolders` documents it: an array of
// VirtualFolderInfo, PascalCase, each with `Locations`. Every path is synthetic.
const jellyfinFolders = `[
  {"Name": "Films", "Locations": ["/media/movies"], "CollectionType": "movies", "ItemId": "f1"},
  {"Name": "Shows", "Locations": ["/media/tv", "/media/more tv/"], "CollectionType": "tvshows", "ItemId": "f2"},
  {"Name": "Nothing", "Locations": [], "ItemId": "f3"},
  {"Name": "Relative", "Locations": ["media/relative"], "ItemId": "f4"}
]`

// jellyfinSessionsBody is `GET /Sessions` as SessionInfoDto documents it: an array, each
// session with PlayState and, while it plays, a NowPlayingItem whose `Path` is the file as
// Jellyfin sees it. One idle session with no NowPlayingItem rides along.
func jellyfinSessionsBody(files ...string) string {
	type item struct {
		Name string `json:"Name"`
		Type string `json:"Type"`
		Path string `json:"Path,omitempty"`
	}
	type session struct {
		ID             string         `json:"Id"`
		Client         string         `json:"Client"`
		PlayState      map[string]any `json:"PlayState"`
		NowPlayingItem *item          `json:"NowPlayingItem,omitempty"`
	}
	out := []session{{ID: "idle", Client: "Synthetic Web", PlayState: map[string]any{"CanSeek": false}}}
	for i, f := range files {
		out = append(out, session{ID: "s" + string(rune('a'+i)), Client: "Synthetic Player",
			PlayState:      map[string]any{"IsPaused": i%2 == 1, "PositionTicks": 1200000000},
			NowPlayingItem: &item{Name: "Synthetic", Type: "Movie", Path: f}})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// TestJellyfin_RescanReportsTheOneDirectoryBelowALibraryLocation: after a swap Jellyfin is
// read for its library folders, then sent ONE POST /Library/Media/Updated naming the file's
// directory as Jellyfin sees it, in the documented PascalCase body. The key travels in the
// Authorization header's MediaBrowser scheme only (never the legacy X-Emby-Token), never in
// the URL, and reaches no record.
func TestJellyfin_RescanReportsTheOneDirectoryBelowALibraryLocation(t *testing.T) {
	jf := newFake(t, jellyfinHandler(jellyfinFolders, nil))
	logs, log := newRecorder()
	run(t, []Target{jellyfinAt(jf)}, log,
		swapped("/mnt/media/movies/Synthetic Film (2001)/film.mkv"),
		swapped("/mnt/media/more tv/Show/Season 1/e01.mkv"))

	posts := jf.posts()
	if len(posts) != 2 {
		t.Fatalf("Jellyfin received %d write request(s), want one per swap: %+v", len(posts), posts)
	}
	for i, wantDir := range []string{"/media/movies/Synthetic Film (2001)", "/media/more tv/Show/Season 1"} {
		p := posts[i]
		if p.Method != http.MethodPost || p.Path != "/Library/Media/Updated" || p.RawQuery != "" {
			t.Errorf("the update went to %s %s?%s, want POST /Library/Media/Updated with no query", p.Method, p.Path, p.RawQuery)
		}
		var body struct {
			Updates []map[string]string `json:"Updates"`
		}
		if err := json.Unmarshal([]byte(p.Body), &body); err != nil {
			t.Fatalf("the update body is not JSON: %q", p.Body)
		}
		if len(body.Updates) != 1 || len(body.Updates[0]) != 2 ||
			body.Updates[0]["Path"] != wantDir || body.Updates[0]["UpdateType"] != "Modified" {
			t.Errorf("the update body is %s, want exactly one {Path: %q, UpdateType: Modified}", p.Body, wantDir)
		}
		if p.Header.Get("Content-Type") != "application/json" {
			t.Errorf("the update was sent as %q", p.Header.Get("Content-Type"))
		}
	}
	for _, r := range jf.seen() {
		if got := r.Header.Get("Authorization"); got != `MediaBrowser Token="`+jellyfinSecret+`"` {
			t.Errorf("%s %s carried Authorization %q, want the MediaBrowser scheme with the key", r.Method, r.Path, got)
		}
		if _, sent := r.Header["X-Emby-Token"]; sent {
			t.Errorf("%s %s carried the legacy X-Emby-Token header, want Authorization only", r.Method, r.Path)
		}
		if strings.Contains(strings.ToLower(r.RawQuery), "api") || strings.Contains(r.RawQuery, jellyfinSecret) {
			t.Errorf("%s %s carries a key in its URL: %q", r.Method, r.Path, r.RawQuery)
		}
	}
	if got := len(jf.where(http.MethodGet, "/Library/VirtualFolders")); got != 2 {
		t.Errorf("the library folders were read %d time(s), want once per swap", got)
	}
	infos := logs.at(slog.LevelInfo)
	if len(infos) != 2 || !strings.Contains(infos[0].Msg, "post-swap rescan requested") || infos[0].Attrs["target"] != "jellyfin" {
		t.Errorf("want one info record per swap naming target jellyfin, got %+v", logs.all())
	}
	assertNoCredential(t, logs)
}

// TestJellyfin_NothingIsSentForALibraryLocationItselfOrADirectoryNoLibraryOwns: a directory
// that IS a library folder would be a refresh of that whole folder, and a directory below no
// library would be walked up to whatever the server knows; neither is reported. A location
// matches on whole components only, so "/media/tv" never owns "/media/tv2".
func TestJellyfin_NothingIsSentForALibraryLocationItselfOrADirectoryNoLibraryOwns(t *testing.T) {
	for name, tc := range map[string]struct {
		file           string
		whole, noOwner bool
	}{
		"a file directly in a library folder":           {"/mnt/media/movies/film.mkv", true, false},
		"a trailing slash on the location":              {"/mnt/media/more tv/e01.mkv", true, false},
		"a sibling sharing a prefix":                    {"/mnt/media/tv2/Show/e01.mkv", false, true},
		"outside every library":                         {"/mnt/media/other/Film/film.mkv", false, true},
		"under a relative location, which owns nothing": {"/mnt/media/relative/Film/film.mkv", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			jf := newFake(t, jellyfinHandler(jellyfinFolders, nil))
			res := jellyfinAt(jf).Rescan(context.Background(), dirOf(tc.file))
			if res.Sent || res.Failure != nil || res.WholeLocation != tc.whole || res.NoOwner != tc.noOwner {
				t.Errorf("Rescan = %+v, want whole location %v, no owner %v, nothing sent", res, tc.whole, tc.noOwner)
			}
			if posts := jf.posts(); len(posts) != 0 {
				t.Errorf("a write request was sent: %+v", posts)
			}
		})
	}

	t.Run("the whole-location record", func(t *testing.T) {
		jf := newFake(t, jellyfinHandler(jellyfinFolders, nil))
		logs, log := newRecorder()
		run(t, []Target{jellyfinAt(jf)}, log, swapped("/mnt/media/movies/film.mkv"))
		recs := logs.all()
		if len(recs) != 1 || recs[0].Level != slog.LevelInfo || !strings.Contains(recs[0].Msg, "Jellyfin library folder itself") {
			t.Errorf("want one info record naming a Jellyfin library folder, got %+v", recs)
		}
	})
}

func dirOf(file string) string { return file[:strings.LastIndex(file, "/")] }

// TestJellyfin_AFailedRequestIsOneWarnRecordAndNoCredential: a lookup Jellyfin refuses, an
// answer that is not the documented array, and an update it refuses are each one warn record
// naming the request attempted and a failure class, with no key in it.
func TestJellyfin_AFailedRequestIsOneWarnRecordAndNoCredential(t *testing.T) {
	cases := map[string]struct {
		handler   func(w http.ResponseWriter, r request)
		class     string
		attempted string
	}{
		"the lookup is refused": {func(w http.ResponseWriter, _ request) { w.WriteHeader(http.StatusUnauthorized) },
			"unauthorized 401", "GET /Library/VirtualFolders"},
		"the lookup is not an array": {func(w http.ResponseWriter, _ request) { _, _ = io.WriteString(w, `{"Locations": ["/media"]}`) },
			ClassUnparseable, "GET /Library/VirtualFolders"},
		"the update is refused": {func(w http.ResponseWriter, r request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			jellyfinHandler(jellyfinFolders, nil)(w, r)
		}, "http-status 500", "POST /Library/Media/Updated"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			jf := newFake(t, tc.handler)
			logs, log := newRecorder()
			run(t, []Target{jellyfinAt(jf)}, log, swapped("/mnt/media/movies/Film/film.mkv"))
			warns := logs.at(slog.LevelWarn)
			if len(warns) != 1 || len(logs.all()) != 1 {
				t.Fatalf("want exactly one warn record, got %+v", logs.all())
			}
			w := warns[0]
			if w.Attrs["target"] != "jellyfin" || w.Attrs["failure"] != tc.class || !strings.HasPrefix(w.Attrs["attempted"], tc.attempted) {
				t.Errorf("the record is %+v, want target jellyfin, failure %q, attempted %q", w.Attrs, tc.class, tc.attempted)
			}
			assertNoCredential(t, logs)
		})
	}
}

// TestJellyfin_TheUpdateBodyNamesOneAbsoluteDirectory: the one function that builds the body
// refuses an empty, relative, uncleaned or root directory, and builds exactly one update.
func TestJellyfin_TheUpdateBodyNamesOneAbsoluteDirectory(t *testing.T) {
	for _, bad := range []string{"", "media/movies", "/", "/media/movies/", "/media/./movies", "/media/../etc"} {
		if b, err := mediaUpdated(bad); err == nil {
			t.Errorf("mediaUpdated(%q) built %s", bad, b)
		}
	}
	b, err := mediaUpdated("/media/movies/Film")
	if err != nil || string(b) != `{"Updates":[{"Path":"/media/movies/Film","UpdateType":"Modified"}]}` {
		t.Errorf("mediaUpdated = %s, %v", b, err)
	}
}

// TestJellyfin_TheOwningLocationIsTheLongestOnWholeComponents: nested library folders pick
// the nearest one, so a directory that is an inner library's folder is a whole location even
// though an outer library also covers it.
func TestJellyfin_TheOwningLocationIsTheLongestOnWholeComponents(t *testing.T) {
	folders := []jellyfinFolder{{Locations: []string{"/media"}}, {Locations: []string{"/media/tv"}}, {Locations: []string{"", "rel"}}}
	for dir, want := range map[string]string{
		"/media/tv/Show": "/media/tv",
		"/media/tv":      "/media/tv",
		"/media/tv2":     "/media",
		"/media/movies":  "/media",
	} {
		if got, ok := owningLocation(folders, dir); !ok || got != want {
			t.Errorf("owningLocation(%q) = %q, %v; want %q", dir, got, ok, want)
		}
	}
	for _, dir := range []string{"/other", "", "media/tv"} {
		if got, ok := owningLocation(folders, dir); ok {
			t.Errorf("owningLocation(%q) found %q", dir, got)
		}
	}
}

// TestJellyfin_PlayingNamesEachSessionsItemInHoldfastsView: a session's NowPlayingItem.Path
// is mapped back through the path map and cleaned; a session playing nothing, or naming no
// absolute path, contributes nothing; with a map, a path no entry covers is dropped.
func TestJellyfin_PlayingNamesEachSessionsItemInHoldfastsView(t *testing.T) {
	jf := newFake(t, jellyfinHandler(jellyfinFolders, func() string {
		return jellyfinSessionsBody("/media/tv/Show/Season 1/e01.mkv", "/media/movies/Film/./film.mkv",
			"relative/film.mkv", "/elsewhere/film.mkv")
	}))
	files, class, ok := jellyfinAt(jf).Playing(context.Background())
	if !ok || class != "" {
		t.Fatalf("Playing() = ok %v, class %q", ok, class)
	}
	want := map[string]bool{"/mnt/media/tv/Show/Season 1/e01.mkv": true, "/mnt/media/movies/Film/film.mkv": true}
	if len(files) != len(want) {
		t.Errorf("Playing() = %v, want %v", files, want)
	}
	for f := range want {
		if !files[f] {
			t.Errorf("Playing() does not name %q: %v", f, files)
		}
	}
	unmapped, _, ok := NewJellyfin(jf.srv.URL, testKey, nil).Playing(context.Background())
	if !ok || len(unmapped) != 3 || !unmapped["/elsewhere/film.mkv"] {
		t.Errorf("with no path map, Playing() = %v; want the three absolute paths as written", unmapped)
	}
	reqs := jf.where(http.MethodGet, "/Sessions")
	if len(reqs) != 2 || reqs[0].RawQuery != "" {
		t.Errorf("the sessions were asked as %+v", reqs)
	}
}

// TestJellyfin_PlayHoldFailsOpenAndWarnsOncePerOutage: the Jellyfin hold holds a file a
// session is playing, holds nothing while Jellyfin cannot be asked or answers something that
// is not the documented array, says so once per outage naming jellyfin and GET /Sessions,
// and is in force again once Jellyfin answers.
func TestJellyfin_PlayHoldFailsOpenAndWarnsOncePerOutage(t *testing.T) {
	const file = "/mnt/media/movies/Film/film.mkv"
	for name, fail := range map[string]func(w http.ResponseWriter){
		"a 401 answer":            func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) },
		"an object, not an array": func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"Items": []}`) },
	} {
		t.Run(name, func(t *testing.T) {
			var broken atomic.Bool
			jf := newFake(t, func(w http.ResponseWriter, r request) {
				if broken.Load() {
					fail(w)
					return
				}
				jellyfinHandler(jellyfinFolders, func() string { return jellyfinSessionsBody("/media/movies/Film/film.mkv") })(w, r)
			})
			logs, log := newRecorder()
			hold := NewPlayHold(jellyfinAt(jf), time.Nanosecond, log)
			hold.failTTL = time.Nanosecond

			if held, why := hold.Held(context.Background(), file); !held || why != JellyfinHoldReason {
				t.Fatalf("a file Jellyfin is playing: Held = %v, %q", held, why)
			}
			if held, _ := hold.Held(context.Background(), "/mnt/media/movies/Film/other.mkv"); held {
				t.Error("a file Jellyfin is not playing was held")
			}
			broken.Store(true)
			for i := 0; i < 3; i++ {
				if held, _ := hold.Held(context.Background(), file); held {
					t.Fatal("with Jellyfin failing a file was held: the hold must fail open")
				}
			}
			warns := logs.at(slog.LevelWarn)
			if len(warns) != 1 {
				t.Fatalf("want one warn record for the outage, got %+v", logs.all())
			}
			if warns[0].Attrs["target"] != "jellyfin" || warns[0].Attrs["attempted"] != "GET /Sessions" ||
				!strings.Contains(warns[0].Msg, "Jellyfin play hold") || !strings.Contains(warns[0].Msg, "fails open") {
				t.Errorf("the outage record is %s", warns[0].text())
			}
			broken.Store(false)
			if held, _ := hold.Held(context.Background(), file); !held {
				t.Error("with Jellyfin answering again the file is not held")
			}
			if infos := logs.at(slog.LevelInfo); len(infos) != 1 || !strings.Contains(infos[0].Msg, "in force again") ||
				infos[0].Attrs["target"] != "jellyfin" {
				t.Errorf("want one info record saying the Jellyfin hold is back, got %+v", logs.all())
			}
			assertNoCredential(t, logs)
		})
	}
}

// TestJellyfin_AnyHeldHoldsWhatEitherServerPlaysAndEachFailsOpenAlone: with Plex and
// Jellyfin both configured a file either is playing is held with that server's reason, and
// Plex being down neither holds a file nor stops Jellyfin's hold.
func TestJellyfin_AnyHeldHoldsWhatEitherServerPlaysAndEachFailsOpenAlone(t *testing.T) {
	var plexDown atomic.Bool
	plex := sessionsFake(t, func(w http.ResponseWriter, _ request) {
		if plexDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, sessionsBody("/data/tv/Show/e01.mkv"))
	})
	jf := newFake(t, jellyfinHandler(jellyfinFolders, func() string { return jellyfinSessionsBody("/media/movies/Film/film.mkv") }))
	logs, log := newRecorder()
	plexHold := NewPlayHold(plexAt(plex), time.Nanosecond, log)
	plexHold.failTTL = time.Nanosecond
	held := AnyHeld(plexHold, NewPlayHold(jellyfinAt(jf), time.Nanosecond, log))

	for path, want := range map[string]string{
		"/mnt/media/tv/Show/e01.mkv":      HoldReason,
		"/mnt/media/movies/Film/film.mkv": JellyfinHoldReason,
		"/mnt/media/movies/Film/b.mkv":    "",
	} {
		if h, why := held(context.Background(), path); h != (want != "") || why != want {
			t.Errorf("held(%q) = %v, %q; want %q", path, h, why, want)
		}
	}
	plexDown.Store(true)
	if h, _ := held(context.Background(), "/mnt/media/tv/Show/e01.mkv"); h {
		t.Error("with Plex down, the file only Plex was playing is still held")
	}
	if h, why := held(context.Background(), "/mnt/media/movies/Film/film.mkv"); !h || why != JellyfinHoldReason {
		t.Errorf("with Plex down, Jellyfin's hold stopped: %v, %q", h, why)
	}
	if warns := logs.at(slog.LevelWarn); len(warns) != 1 || warns[0].Attrs["target"] != "plex" {
		t.Errorf("want one warn record, for Plex, got %+v", logs.all())
	}
	if h, why := AnyHeld()(context.Background(), "/mnt/media/tv/Show/e01.mkv"); h || why != "" {
		t.Error("AnyHeld over no hold held a file")
	}
}

// TestJellyfin_AKeyThatWouldBreakTheQuotedValueIsNotRendered: the MediaBrowser scheme quotes
// the key, so a key carrying a quote, a comma, a backslash or a line break is not rendered into
// it (the request is then answered as unauthorized), and an ordinary key is.
func TestJellyfin_AKeyThatWouldBreakTheQuotedValueIsNotRendered(t *testing.T) {
	for _, bad := range []string{"", `ab"cd`, "ab,cd", `ab\cd`, "ab\ncd"} {
		if got := jellyfinAuthorization(bad); got != "" {
			t.Errorf("jellyfinAuthorization(%q) = %q, want nothing", bad, got)
		}
	}
	if got := jellyfinAuthorization(jellyfinSecret); got != `MediaBrowser Token="`+jellyfinSecret+`"` {
		t.Errorf("jellyfinAuthorization = %q", got)
	}
	var _ PlaySource = NewJellyfin("http://jellyfin.invalid", secret.NewValue(jellyfinSecret), config.PathMap{})
	var _ PlaySource = NewPlex("http://plex.invalid", secret.NewValue(plexSecret), config.PathMap{})
}
