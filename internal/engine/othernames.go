package engine

import (
	"context"
	"slices"

	"github.com/NSchatz/holdfast/internal/store"
)

// One film can reach the pipeline under several names: the scan uses the name the walk covered its
// folder by, and a submission the folder's real one. What the ledger holds a file by - a path an
// operator withheld, an original they restored, a failure that is parked - is written under one of
// them and counts under all.

// otherNames returns the other names of f that lead to that same file now. In a library where every
// folder has one name it reads nothing.
func (c *coverage) otherNames(f string) []string {
	if c == nil || c.storage == nil {
		return nil
	}
	return slices.DeleteFunc(c.storage.OtherNames(f), func(name string) bool { return !sameFile(f, name) })
}

// withheldAs returns the name an operator withheld the file under, "" where they did not.
func (e *Engine) withheldAs(ctx context.Context, f string, others []string) (string, error) {
	for _, name := range append([]string{f}, others...) {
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
