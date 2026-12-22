package engine

import (
	"errors"
	"os"
	"strings"

	"github.com/NSchatz/holdfast/internal/health"
	"github.com/NSchatz/holdfast/internal/store"
)

// HealthSources hands every source a scan would offer to offer, in the enumeration's own
// order, for the library health sweep (docs/design/health-sweep.md#health-sweep). It stops
// when stop returns true or offer returns false.
//
// It is the SAME traversal a scan streams - the coverage set, the path filters, the
// retention area, the work-in-progress names and the record-based hold-backs all apply -
// so a sweep reads exactly the set the pipeline would be offered and nothing else. It
// lists every directory itself and never takes the startup walk's carried listings, which
// belong to the first scan.
//
// It returns what it could not read. Storage is asked about directory by directory, because
// a sweep decodes for hours between the first listing and the last, and every known root and
// mount is asked about at the end, because one that is away may have left the coverage.
func (e *Engine) HealthSources(stop func() bool, offer func(path string) bool) health.Missed {
	away, seen := []string(nil), map[string]bool{}
	ask := func(dir string) (present bool) {
		at, why := e.StorageAway(dir)
		if why != "" && !seen[at] {
			seen[at] = true
			away = append(away, at)
		}
		return why == ""
	}
	failed := map[string]string{}
	observed := e.enumerateStream(newListings(nil), sink{offer: offer, stopped: stop, looked: func(dir string, err error) {
		// A folder that is not there, on storage that is, was deleted.
		if ask(dir) && err != nil && !notThere(err) {
			failed[dir] = err.Error()
		}
	}})
	for _, dir := range e.storageGuard().known() {
		ask(dir)
	}
	return health.Missed{Away: away, Unread: store.HealthUnread{Dirs: failed, Why: func(dir string) string {
		if observed[dir] {
			return ""
		}
		return e.whyUnread(dir)
	}}}
}

// whyUnread says why a folder that no listing of this sweep returned was not read. It is ""
// for one that was deleted, and for one that is not this run's to read: outside the roots,
// excluded, or declined at the start and readable, which is a second way to a folder that is
// read elsewhere.
func (e *Engine) whyUnread(dir string) string {
	at, why := e.storageGuard().check(dir)
	_, err := e.listDir(dir)
	switch {
	case why == storageUncovered && e.storageGuard().unreadAtStart(at) && err != nil && !notThere(err):
		return err.Error()
	case why == storageUncovered || why == storageUnchecked:
		return ""
	case why != "":
		return why
	case notThere(err):
		return ""
	case err != nil:
		return err.Error()
	}
	return "this sweep was not given it to read"
}

// StorageAway says where what holds dir is not the storage it was at the start, and why; why
// is "" when it is all there. It is the guard's own answer (storageGuard.check), except that
// neither of these is storage that is away: a folder this run was never going to read, and an
// ordinary folder that cannot be looked at, which is a folder nobody may read.
func (e *Engine) StorageAway(dir string) (at, why string) {
	g := e.storageGuard()
	at, why = g.check(dir)
	if why == storageUncovered || why == storageUnchecked {
		return "", ""
	}
	if _, point := g.point(at); !point && strings.HasPrefix(why, storageUnidentified) {
		if _, err := os.Stat(at); errors.Is(err, os.ErrPermission) {
			return "", ""
		}
	}
	return at, why
}
