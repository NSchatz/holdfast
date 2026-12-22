package engine

import (
	"path/filepath"
	"slices"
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
		if ask(dir) && err != nil && !notThere(err) && !e.madeBySystem(dir) {
			failed[dir] = err.Error()
		}
	}})
	g := e.storageGuard()
	for _, dir := range g.known() {
		ask(dir)
	}
	for dir := range g.unread {
		if !observed[dir] && g.unreadAtStart(dir) && !e.madeBySystem(dir) && !isGone(dir) {
			_, failed[dir] = e.whyUnread(dir, observed)
		}
	}
	return health.Missed{Away: away, Unread: store.HealthUnread{Dirs: failed, Why: func(dir string) (at, why string) {
		if observed[dir] {
			return "", ""
		}
		return e.whyUnread(dir, observed)
	}}}
}

// madeBySystem reports whether dir is, or is in, a folder that a system or a file manager makes
// by itself, as litter and a leading dot tell it. Many are for root alone, lost+found on every
// ext4 disk among them, so one that cannot be read is no news. It is still named where an
// earlier sweep had results in it: HealthUnread.Why answers for those.
func (e *Engine) madeBySystem(dir string) bool {
	for d := filepath.Clean(dir); d != filepath.Dir(d); d = filepath.Dir(d) {
		if slices.ContainsFunc(e.Cfg.LibraryRoots, func(root string) bool { return filepath.Clean(root) == d }) {
			return false
		}
		if name := filepath.Base(d); strings.HasPrefix(name, ".") || litter[strings.ToLower(name)] {
			return true
		}
	}
	return false
}

const (
	notReadAtStart = "it could not be read when holdfast started; restart holdfast to have it read"
	notGiven       = "this sweep was not given it to read"
)

// whyUnread says why a folder that no listing of this sweep returned was not read, and which
// folder is the cause: the folder itself, or one above it. why is "" for one that was deleted,
// and for one that is not this run's to read: outside the roots, excluded, or declined at the
// start as a second path to a folder that is read elsewhere.
func (e *Engine) whyUnread(dir string, observed map[string]bool) (at, why string) {
	g := e.storageGuard()
	at, why = g.check(dir)
	_, err := e.listDir(dir)
	if why == "" && notThere(err) {
		at, why = g.check(dir) // the storage can have gone between the two, as in confirmGone
	}
	switch {
	case why == storageUnchecked:
		return "", ""
	case why == storageUncovered && !observed[at]:
		if !g.unreadAtStart(at) {
			return "", ""
		}
		if _, err := e.listDir(at); err != nil && !notThere(err) {
			return at, err.Error()
		}
		return at, notReadAtStart
	case why != "" && why != storageUncovered && !g.unidentified(at, why):
		return at, why
	case notThere(err) && (why == "" || why == storageUncovered):
		return "", ""
	}
	// It is there, and was not read. The cause is the topmost folder above it of which the same
	// is true: one folder nobody may enter hides every folder beneath it.
	at, why = dir, notGiven
	if err != nil && !notThere(err) {
		why = err.Error()
	}
	for above := dir; !observed[above]; above = filepath.Dir(above) {
		_, err := e.listDir(above)
		switch {
		case notThere(err):
		case err != nil:
			at, why = above, err.Error()
		case why == notGiven:
			at = above
		}
		if _, root := g.point(above); root || above == filepath.Dir(above) {
			break
		}
	}
	return at, why
}

// StorageAway says where what holds dir is not the storage it was at the start, and why; why
// is "" when it is all there. It is the guard's own answer (storageGuard.check), except that
// neither of these is storage that is away: a folder this run was never going to read, and an
// ordinary folder that cannot be looked at, whose storage was looked at above it.
func (e *Engine) StorageAway(dir string) (at, why string) {
	g := e.storageGuard()
	at, why = g.check(dir)
	if why == storageUncovered || why == storageUnchecked || g.unidentified(at, why) {
		return "", ""
	}
	return at, why
}
