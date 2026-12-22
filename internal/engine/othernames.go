package engine

import (
	"context"
	"os"
	"path/filepath"

	"github.com/NSchatz/holdfast/internal/store"
)

// One film can reach the pipeline under several names: the scan uses the name the walk covered its
// folder by, and a submission the folder's real one. What the ledger holds a file by - a path an
// operator withheld, an original they restored, a failure that is parked - is written under one of
// them and counts under all.

// otherNames returns the other names of f: same are those that lead to that file now, and unsure
// those nobody can say that of, because their storage is away or cannot be read. One that leads to
// another file is no name of f any more, and neither is one gone from storage that is present. In a
// library where every folder has one name it reads nothing.
func (e *Engine) otherNames(c *coverage, f string) (same, unsure []string) {
	if c == nil || c.storage == nil {
		return nil, nil
	}
	names, all := c.storage.OtherNames(f)
	if !all {
		e.namesCut.Do(func() {
			e.Log.Warn("the folders of this library have more names, through links and bind mounts, than holdfast follows, so what "+
				"the ledger holds a file by may be missed where it is written under one of them (said once)", "file", f, "followed", len(names))
		})
	}
	if len(names) == 0 {
		return nil, nil
	}
	fi, ferr := os.Stat(f)
	for _, name := range names {
		other, err := os.Stat(name)
		switch {
		case ferr == nil && err == nil:
			if os.SameFile(fi, other) {
				same = append(same, name)
			}
		case ferr == nil && notThere(err) && e.storageGuard().nameGone(name):
		default:
			unsure = append(unsure, name)
			continue
		}
		e.namesAway.Delete(filepath.Dir(name))
	}
	return same, unsure
}

// leaveForName says that f is left for the next scan, because the ledger holds a file by name and
// nobody can say now whether that is f. A folder's first is a warning, and the rest are debug: a
// whole library can be settled under a folder that is away.
func (e *Engine) leaveForName(f, name, held string) {
	say := e.Log.Debug
	if _, said := e.namesAway.LoadOrStore(filepath.Dir(name), true); !said {
		say = e.Log.Warn
	}
	say("skip (the ledger holds this file by another name of its folder, and that name cannot be looked at now: left for the next scan)",
		"file", f, "name", name, "held", held,
		"next", "put the storage of that name back, or let holdfast read it; if the name is gone for good, restart holdfast")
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
