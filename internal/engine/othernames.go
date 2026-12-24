package engine

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/NSchatz/holdfast/internal/store"
)

// One film can reach the pipeline under several names: the scan uses the name the walk covered its
// folder by, and a submission the folder's real one. What the ledger holds a file by - a path an
// operator withheld, an original they restored, a failure that is parked - is written under one of
// them and counts under all.

// heldPaths is the paths the ledger holds a file by (store.HeldPaths), by file name. The walk knows
// the names of its own start only, and a start made while the storage of a name is away does not
// meet that name. So a path in the ledger with the same file name may be one as well.
type heldPaths struct {
	once   sync.Once
	byName map[string][]string
	err    error

	mu      sync.Mutex
	waiting int    // the films leaveForName left
	name    string // the last name it left one for
}

// report says how many films this pass left for a name that cannot be looked at. leaveForName warns of a
// name once, and films can wait for it long after.
func (h *heldPaths) report(log *slog.Logger) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waiting > 0 {
		log.Info("this pass left films for the next scan, because the ledger holds a file by a name that may be another name "+
			"of theirs, and that name cannot be looked at now (docs/filesystem.md says how to end that)",
			"films", h.waiting, "one_of_those_names", h.name)
	}
}

// heldByName returns the paths the ledger holds a file by that have f's file name. A pass reads the
// ledger once for all its files, and a file that comes outside a pass has it read afresh.
func (e *Engine) heldByName(ctx context.Context, f string) ([]string, error) {
	h := e.heldPaths.Load()
	if h == nil {
		h = &heldPaths{}
	}
	h.once.Do(func() {
		var paths []string
		paths, h.err = e.Store.HeldPaths(ctx, e.Cfg.MaxFailures)
		h.byName = map[string][]string{}
		for _, p := range paths {
			name := foldName(filepath.Base(p))
			h.byName[name] = append(h.byName[name], p)
		}
	})
	return h.byName[foldName(filepath.Base(f))], h.err
}

// otherNames returns the other names of f: same are those that lead to that file now, and unsure
// those nobody can say that of, because their storage is away or cannot be read. One that leads to
// another file is no name of f any more, and neither is one gone from storage that is present. In a
// library where every folder has one name, and the ledger holds no file of this name, it looks at
// nothing.
func (e *Engine) otherNames(ctx context.Context, c *coverage, f string) (same, unsure []string, err error) {
	if c == nil || c.storage == nil {
		return nil, nil, nil
	}
	names, all := c.storage.OtherNames(f)
	if !all {
		e.namesCut.Do(func() {
			e.Log.Warn("the folders of this library have more names, through links and bind mounts, than holdfast follows, so what "+
				"the ledger holds a file by may be missed where it is written under one of them (said once)", "file", f, "followed", len(names))
		})
	}
	walked := len(names)
	held, err := e.heldByName(ctx, f)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range held {
		if p != f && !slices.Contains(names, p) {
			names = append(names, p)
		}
	}
	if len(names) == 0 {
		return nil, nil, nil
	}
	fi, ferr := os.Stat(f)
	for i, name := range names {
		other, err := os.Stat(name)
		switch {
		case ferr == nil && err == nil:
			// A path from the ledger can also be a hard-linked copy, which is a file of its own.
			if os.SameFile(fi, other) && (i < walked || sameEntry(f, name)) {
				same = append(same, name)
			}
		case i >= walked && !e.inLibrary(name): // no name this library can give a file now
		case ferr == nil && notThere(err) && e.storageGuard().nameGone(name):
		default:
			unsure = append(unsure, name)
			continue
		}
		e.namesAway.Delete(filepath.Dir(name))
		e.namesAway.Delete(name)
	}
	return same, unsure, nil
}

// inLibrary reports whether path is under a configured root and beneath no excluded folder.
func (e *Engine) inLibrary(path string) bool {
	root, ok := e.Cfg.RootFor(path)
	for d := filepath.Dir(path); ok && d != root.Clean && d != filepath.Dir(d); d = filepath.Dir(d) {
		ok = !e.storageGuard().excluded(d)
	}
	return ok
}

// heldWithheld is what leaveForName says of a path an operator withheld.
const heldWithheld = "withheld by an operator"

// heldAsKey carries a *string a submission wants set to the other name whose row holds the file, which
// leaves no row under the file's own name to read that from.
type heldAsKey struct{}

// heldAsOf returns what a submission gave with heldAsKey, nil for a file nobody asked about.
func heldAsOf(ctx context.Context) *string {
	as, _ := ctx.Value(heldAsKey{}).(*string)
	return as
}

// leaveForName says that f is left for the next scan, because the ledger holds a file by name and
// nobody can say now whether that is f. A withheld path is a warning once, and so is the first of
// a folder; the rest are debug, since a whole library can be settled under a folder that is away. A
// submission asks about this one film, so it is told each time.
func (e *Engine) leaveForName(ctx context.Context, f, name, held string) {
	if h := e.heldPaths.Load(); h != nil {
		h.mu.Lock()
		h.waiting, h.name = h.waiting+1, name
		h.mu.Unlock()
	}
	say, once, others := e.Log.Debug, filepath.Dir(name), ""
	if held == heldWithheld {
		// A withholding is of a path and records no size or time to tell two files apart by.
		once, others = name, "; every other film with this file name waits too"
	}
	if _, said := e.namesAway.LoadOrStore(once, true); !said || heldAsOf(ctx) != nil {
		say = e.Log.Warn
	}
	say("skip (the ledger holds a file by a name that may be another name of this one, and that name cannot be looked at now: "+
		"left for the next scan"+others+")", "file", f, "name", name, "held", held,
		"next", "put the storage of that name back, or let holdfast read it; if it is gone for good, remove the empty folder it was "+
			"mounted at and restart holdfast, or stop withholding that path if it is withheld")
}

// withheldAs returns the first of names an operator withheld, "" where they withheld none.
func (e *Engine) withheldAs(ctx context.Context, names []string) (string, error) {
	for _, name := range names {
		withheld, err := e.Store.PathIsExcluded(ctx, name)
		if err != nil {
			return "", err
		}
		if withheld {
			return name, nil
		}
	}
	return "", nil
}

// refusedAs returns the other name whose row would refuse this job's claim, "" where none does.
func (e *Engine) refusedAs(ctx context.Context, others []string, key string, in store.DecisionInputs) (string, error) {
	for _, name := range others {
		refused, err := e.Store.RefusesClaim(ctx, name, key, e.Cfg.MaxFailures, in, mutableGuardSkips...)
		if err != nil {
			return "", err
		}
		if refused {
			return name, nil
		}
	}
	return "", nil
}
