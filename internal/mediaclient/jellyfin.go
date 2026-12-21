package mediaclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/secret"
)

// Jellyfin is the client for one Jellyfin server. Emby shares much of this API, but it is
// untested and unsupported here.
//
// What it rests on is Jellyfin's own source at the release tag v12.4 (commit 83d0d0e7f76e,
// https://github.com/jellyfin/jellyfin/tree/v12.4) and the stable OpenAPI document
// (https://api.jellyfin.org/openapi/jellyfin-openapi-stable.json, version 12.4.0), read
// 2026-12-21:
//
//   - The credential is an API key (Dashboard, API Keys). It travels in
//     `Authorization: MediaBrowser Token="<key>"`, which AuthorizationContext.cs always
//     accepts. It is the only header sent: the legacy `X-Emby-Token` is accepted by
//     Jellyfin only while `EnableLegacyAuthorization` is true, which v12 turns off by
//     default. The key is never put in a URL here: the `ApiKey` and `api_key` query
//     parameters Jellyfin accepts are never used. An API key carries the administrator role
//     (CustomAuthenticationHandler.cs).
//   - `GET /Library/VirtualFolders` (LibraryStructureController.cs, policy
//     FirstTimeSetupOrElevated) answers an array of VirtualFolderInfo, each with
//     `Locations`, a string array of the library's folders on disk.
//   - `POST /Library/Media/Updated` (LibraryController.cs PostUpdatedMedia, plain
//     [Authorize]) takes `{"Updates": [{"Path": ..., "UpdateType": ...}]}`
//     (MediaUpdateInfoDto, MediaUpdateInfoPathDto) and answers 204. Each path goes to
//     LibraryMonitor.ReportFileSystemChanged, whose refresher walks up from the path to the
//     nearest item the library knows and refreshes that item (FileRefresher.cs
//     GetAffectedBaseItem), so a DIRECTORY is a valid path. `UpdateType` ("Created,
//     Modified, Deleted" in the DTO's comment) is not read by the controller; "Modified" is
//     sent because it is what happened.
//   - `GET /Sessions` (SessionController.cs, [Authorize]) answers an array of
//     SessionInfoDto. An API key sees every session (SessionManager.cs). A session's
//     `NowPlayingItem` is a BaseItemDto whose `Path` is filled in by default, as the server
//     sees it AFTER its own network-path substitution (DtoService.cs GetMappedPath).
//   - Jellyfin writes PascalCase property names (JsonDefaults.cs, no naming policy), so
//     that is the spelling read and sent.
//
// ASSUMED, because no live server was asked (this program never contacts one; the owner's
// live check, scripts/client-report.sh --service jellyfin, is what settles them):
//   - that Jellyfin's refresher, when two reports in sibling directories arrive inside its
//     LibraryMonitorDelay, merges them up to their common parent (LibraryMonitor.cs
//     CreateRefresher): that coalescing is the server's own, and can widen one refresh to
//     a library location this client would not have named.
//   - how Jellyfin's ignore rules treat the `.holdfast-undo` folder beside a swapped file.
type Jellyfin struct {
	call  *caller
	paths config.PathMap
}

// jellyfinAuthorization renders the API key into Jellyfin's `MediaBrowser` scheme. A key
// carrying a character that would end or split the quoted value is not rendered at all: the
// request then goes out without a usable Authorization header and is answered as
// unauthorized, which names the misconfiguration, rather than as a header that says
// something other than the key.
func jellyfinAuthorization(key string) string {
	if key == "" || strings.ContainsAny(key, "\",\\\r\n") {
		return ""
	}
	return `MediaBrowser Token="` + key + `"`
}

// NewJellyfin builds the Jellyfin client from its address, its RESOLVED API key and its path
// map.
func NewJellyfin(baseURL string, key secret.Value, paths config.PathMap) *Jellyfin {
	return &Jellyfin{paths: paths, call: newCallerAuth(baseURL, []authHeader{
		{name: "Authorization", render: jellyfinAuthorization},
	}, key, map[string]string{"Accept": "application/json"})}
}

// Name is jellyfin.
func (j *Jellyfin) Name() string { return "jellyfin" }

// jellyfinFolder is the part of one VirtualFolderInfo this client reads.
type jellyfinFolder struct {
	Locations []string `json:"Locations"`
}

// jellyfinUpdate is the ONE body POST /Library/Media/Updated is sent with.
type jellyfinUpdate struct {
	Updates []jellyfinUpdatePath `json:"Updates"`
}

type jellyfinUpdatePath struct {
	Path       string `json:"Path"`
	UpdateType string `json:"UpdateType"`
}

// errUnspecificUpdate is why mediaUpdated refuses: the report would not name one directory.
var errUnspecificUpdate = errors.New("a media update must name one absolute directory below a library location")

// mediaUpdated is the ONE place the update body is built, and it cannot build one that names
// no directory, a relative one, or more than one: the controller hands every path it is given
// to the library monitor, and a path it cannot place is a refresh of whatever it walks up to.
func mediaUpdated(dir string) ([]byte, error) {
	if dir == "" || dir[0] != '/' || path.Clean(dir) != dir || dir == "/" {
		return nil, errUnspecificUpdate
	}
	return json.Marshal(jellyfinUpdate{Updates: []jellyfinUpdatePath{{Path: dir, UpdateType: "Modified"}}})
}

// Rescan tells Jellyfin that dir (a directory as holdfast sees it) was modified, once the
// mapped directory is known to lie BELOW one of its library locations. A directory that is
// itself a library location is not reported, because the refresh of the item it names is a
// scan of that whole location; a directory no library owns is not reported, because the
// server would walk up from it to whatever it does know.
func (j *Jellyfin) Rescan(ctx context.Context, dir string) Result {
	res, _ := j.rescan(ctx, dir)
	return res
}

// rescan is Rescan, and also answers what the update request itself came to, for the live
// check: the lookup, whether a library owns the directory, whether the update was sent and
// the status it was answered with.
func (j *Jellyfin) rescan(ctx context.Context, dir string) (Result, commandOutcome) {
	var out commandOutcome
	mapped := j.paths.Map(dir)
	res := Result{Dir: mapped, Attempted: "GET /Library/VirtualFolders to find the library that owns the directory"}

	var folders []jellyfinFolder
	status, f := j.call.send(ctx, "GET", "/Library/VirtualFolders", nil, func(r io.Reader) error {
		var err error
		folders, err = decodeFolders(r)
		return err
	})
	out.lookup = probeOf(status, f)
	if f != nil {
		res.Failure = f
		return res, out
	}
	location, found := owningLocation(folders, mapped)
	if !found {
		res.NoOwner = true
		return res, out
	}
	out.ownerFound = true
	if location == mapped {
		res.WholeLocation = true
		return res, out
	}
	res.Attempted = "POST /Library/Media/Updated for the directory"
	body, err := mediaUpdated(mapped)
	if err != nil {
		res.Failure = &failure{class: ClassRefused}
		return res, out
	}
	out.requested = true
	status, f = j.call.send(ctx, "POST", "/Library/Media/Updated", bytes.NewReader(body), nil)
	out.status = status
	if f != nil {
		res.Failure = f
		return res, out
	}
	res.Sent = true
	return res, out
}

// decodeFolders reads the library list, which is a JSON array; anything else is not the
// documented answer.
func decodeFolders(r io.Reader) ([]jellyfinFolder, error) {
	var out []jellyfinFolder
	err := eachElement(r, func(raw json.RawMessage) {
		var f jellyfinFolder
		if json.Unmarshal(raw, &f) == nil {
			out = append(out, f)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// owningLocation picks the LONGEST library location that owns dir on a whole-component
// boundary. Two libraries sharing that location are no ambiguity here, because the request
// names the directory and never a library. A location that is not absolute owns nothing.
func owningLocation(folders []jellyfinFolder, dir string) (location string, found bool) {
	if dir == "" || dir[0] != '/' {
		return "", false
	}
	bestLen := -1
	for _, f := range folders {
		for _, loc := range f.Locations {
			if loc == "" || loc[0] != '/' {
				continue
			}
			p := path.Clean(loc)
			if _, ok := config.UnderPrefix(dir, p); !ok {
				continue
			}
			if len(p) > bestLen {
				location, bestLen = p, len(p)
			}
		}
	}
	return location, bestLen >= 0
}

// jellyfinSession is the part of one SessionInfoDto this client reads.
type jellyfinSession struct {
	NowPlayingItem *struct {
		Path string `json:"Path"`
	} `json:"NowPlayingItem"`
}

// Playing asks Jellyfin which files are being played right now and answers them as holdfast
// sees them: each session's `NowPlayingItem.Path`, mapped back through the path map and
// cleaned. A session playing nothing, or naming no absolute path, contributes nothing; a
// paused session still names its item, so it holds it. Where a path map is configured, a file
// no entry covers is dropped, as Plex's is. ok is false when Jellyfin could not be asked or
// its answer was not the documented array, and class then says why.
func (j *Jellyfin) Playing(ctx context.Context) (files map[string]bool, class string, ok bool) {
	var sessions []jellyfinSession
	if f := j.call.do(ctx, "GET", "/Sessions", nil, func(r io.Reader) error {
		return eachElement(r, func(raw json.RawMessage) {
			var s jellyfinSession
			if json.Unmarshal(raw, &s) == nil {
				sessions = append(sessions, s)
			}
		})
	}); f != nil {
		return nil, f.String(), false
	}
	files = map[string]bool{}
	for _, s := range sessions {
		if file, held := j.heldFile(s); held {
			files[file] = true
		}
	}
	return files, "", true
}

// heldFile is the ONE rule for what a session holds: its NowPlayingItem's absolute `Path`,
// mapped back to holdfast's view, and dropped where a path map is configured and no entry
// covers it. The live check counts sessions by it, so a report says what the hold would do.
func (j *Jellyfin) heldFile(s jellyfinSession) (file string, held bool) {
	if s.NowPlayingItem == nil || s.NowPlayingItem.Path == "" || s.NowPlayingItem.Path[0] != '/' {
		return "", false
	}
	file, covered := j.paths.ReverseMatched(s.NowPlayingItem.Path)
	if len(j.paths) > 0 && !covered {
		return "", false
	}
	return file, true
}

// holdLabel is Jellyfin's name in a hold record, the request Playing sends, and its reason.
func (j *Jellyfin) holdLabel() (display, attempted, reason string) {
	return "Jellyfin", "GET /Sessions", JellyfinHoldReason
}
