package engine

// Missing storage: absence is evidence only while the storage is the same storage.
//
// Two deletes read "the file is not there" as "the file is gone": the retention pass prunes a
// ledger row (rowIsSpent) and the undo window drops the record of a retained original
// (releaseOne). When the storage under a library goes away while the daemon runs, its bare
// mountpoint still lists, empty, and every file on it is "not there". Acting on that encodes
// the library again when the mount returns, and orphans originals that still exist.
//
// So both ask the guard here first. It holds what storage each library root and each mount
// beneath one was on at the start, and draws no conclusion about a path while any of those
// above it is missing, cannot be listed, has become empty or is on other storage. Nor where a
// directory between the nearest of them and the file is on other storage, which is a mount
// that appeared since.
//
// An ORDINARY directory that is empty or gone, on storage that is present, stays evidence. Only
// a root and a mount carry the emptiness rule.

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/NSchatz/holdfast/internal/diskfree"
	"github.com/NSchatz/holdfast/internal/startup"
)

// The reasons a path is not on the storage recorded for it, where the reason is fixed text.
const (
	storageMissing      = "it is not there"
	storageOther        = "it is on other storage than at the start"
	storageEmptied      = "it is empty and was not before"
	storageUnidentified = "its storage could not be identified: "
	storageUnlisted     = "it could not be listed: "
	storageUnrecorded   = "it is under no recorded library root"
)

// storagePoint is a library root or a mount beneath one, as recorded.
type storagePoint struct {
	// id is diskfree.ID's answer, "" where it could not be read, which matches nothing.
	id string
	// hadEntries is whether it has ever listed anything in this process, which is what makes
	// an empty listing now a change.
	hadEntries atomic.Bool
}

// storageGuard is the recorded storage of one engine. No lock is held across a filesystem
// call, so a mount that has stopped answering blocks only the pass that asked about it.
type storageGuard struct {
	mu     sync.Mutex
	points map[string]*storagePoint // by cleaned path
	away   map[string]string        // where storage is away now, and why: what has been warned about

	// identify names the storage holding a path. Production leaves it nil and reads
	// diskfree.ID; a test cannot mount, so it substitutes the answer.
	identify func(path string) (string, error)
}

// RecordStorage records the storage under every library root and every mount the startup walk
// found beneath one. Call it once, when that walk has started the run. An engine it is never
// called on records its roots alone, at first use.
func (e *Engine) RecordStorage(res startup.Result) {
	g := e.storageGuard()
	for _, rec := range res.Records {
		if rec.Kind == startup.KindMount {
			g.record(rec.Path)
		}
	}
}

// storageGuard returns the engine's guard, its library roots recorded.
func (e *Engine) storageGuard() *storageGuard {
	e.storageOnce.Do(func() {
		for _, root := range e.Cfg.LibraryRoots {
			e.storage.record(root)
		}
	})
	return &e.storage
}

func (g *storageGuard) idOf(path string) (string, error) {
	if g.identify != nil {
		return g.identify(path)
	}
	return diskfree.ID(path)
}

// record takes dir's storage as it is now, unless dir is recorded already.
func (g *storageGuard) record(dir string) {
	dir = filepath.Clean(dir)
	if g.point(dir) != nil {
		return
	}
	p := &storagePoint{}
	if id, err := g.idOf(dir); err == nil {
		p.id = id
	}
	if empty, err := isEmptyDir(dir); err == nil && !empty {
		p.hadEntries.Store(true)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.points == nil {
		g.points = map[string]*storagePoint{}
	}
	if g.points[dir] == nil {
		g.points[dir] = p
	}
}

func (g *storageGuard) point(dir string) *storagePoint {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.points[dir]
}

// recordNewMount records the mount dir is on where it appeared after the start, so that the
// undo record a swap there leaves is held when that mount goes away again. A root or mount
// already recorded is never re-recorded: other storage at its path is the thing being guarded
// against.
func (g *storageGuard) recordNewMount(dir string) {
	if at, why := g.check(dir); why == storageOther && g.point(at) == nil {
		g.record(at)
	}
}

// check reports where the storage holding dir is not what was recorded, and why; why is "" when
// it all is. dir itself need not exist: a directory deleted from storage that is present is an
// ordinary deletion.
func (g *storageGuard) check(dir string) (at, why string) {
	dir = filepath.Clean(dir)
	var chain []string // the recorded points at or above dir, nearest first
	for d := dir; ; d = filepath.Dir(d) {
		if g.point(d) != nil {
			chain = append(chain, d)
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	if len(chain) == 0 {
		return dir, storageUnrecorded
	}
	for _, d := range slices.Backward(chain) {
		if why := g.checkPoint(d, g.point(d)); why != "" {
			return d, why
		}
	}
	nearest := chain[0]
	want := g.point(nearest).id
	for d := dir; d != nearest; d = filepath.Dir(d) {
		id, err := g.idOf(d)
		if err != nil {
			if notThere(err) {
				continue
			}
			return d, storageUnidentified + err.Error()
		}
		if id == want {
			return "", ""
		}
		// Named by the mount and not by the directory asked about, so one mount is one report.
		for up := filepath.Dir(d); up != nearest; up = filepath.Dir(up) {
			if upID, err := g.idOf(up); err != nil || upID != id {
				break
			}
			d = up
		}
		return d, storageOther
	}
	return "", ""
}

// checkPoint is check for one recorded root or mount.
func (g *storageGuard) checkPoint(dir string, p *storagePoint) string {
	id, err := g.idOf(dir)
	switch {
	case notThere(err):
		return storageMissing
	case err != nil:
		return storageUnidentified + err.Error()
	case id != p.id:
		return storageOther
	}
	empty, err := isEmptyDir(dir)
	switch {
	case err != nil:
		return storageUnlisted + err.Error()
	case !empty:
		p.hadEntries.Store(true)
	case p.hadEntries.Load():
		return storageEmptied
	}
	return ""
}

// confirmGone reports whether path is gone from storage that is present. The caller has already
// looked and not found it; gone looks again. The storage is checked on BOTH sides of that
// second look, so neither a mount that goes away before it nor one that comes back after the
// caller's look can pass for a deletion.
func (g *storageGuard) confirmGone(log *slog.Logger, path string, gone func() bool) bool {
	present := func() bool {
		at, why := g.check(filepath.Dir(path))
		if why == "" {
			return true
		}
		g.report(log, at, why)
		return false
	}
	return present() && gone() && present()
}

// report warns that the storage at a path is away, once until it clears (beginPass).
func (g *storageGuard) report(log *slog.Logger, at, why string) {
	g.mu.Lock()
	_, known := g.away[at]
	if !known {
		if g.away == nil {
			g.away = map[string]string{}
		}
		g.away[at] = why
	}
	g.mu.Unlock()
	if known {
		return
	}
	log.Warn("library storage is not what it was at the start, so a file missing there is not taken as deleted: "+
		"no ledger row is pruned and no undo record is dropped for it",
		"path", at, "why", why,
		"next", "this clears by itself when the storage is back; if the change is meant, restart holdfast to accept it")
}

// beginPass reports, once per change and not once per pass, each root and mount whose storage
// went away or came back since the last pass.
func (g *storageGuard) beginPass(log *slog.Logger) {
	g.mu.Lock()
	dirs := make([]string, 0, len(g.points)+len(g.away))
	for d := range g.points {
		dirs = append(dirs, d)
	}
	for d := range g.away {
		if g.points[d] == nil {
			dirs = append(dirs, d)
		}
	}
	g.mu.Unlock()
	slices.Sort(dirs)
	for _, d := range dirs {
		at, why := g.check(d)
		if why != "" {
			g.report(log, at, why) // at is d, or the recorded point above it that hides d
			continue
		}
		g.mu.Lock()
		was, cleared := g.away[d]
		delete(g.away, d)
		g.mu.Unlock()
		if cleared {
			log.Info("library storage is back: a file missing there is taken as deleted again", "path", d, "was", was)
		}
	}
}

// isEmptyDir reports whether dir lists nothing, reading one entry at most.
func isEmptyDir(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); err == io.EOF {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return false, nil
}
