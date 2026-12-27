package engine

import (
	"context"
	"errors"

	"github.com/NSchatz/holdfast/internal/startup"
)

// Folders made after the start (docs/filesystem.md#folders-made-after-the-start).
//
// Every pass but the first walks the library roots again and publishes what it covered, so a
// pass finds a folder made since the last one, and the storage check at the door
// (storagedoor.go) and every other reader of the coverage go by the same record. What may be
// covered is decided in startup.Storage.Rewalk, by the questions the door asks.
//
// The missing-storage guard (storage.go) forgets nothing that a walk no longer covers: a root or
// a mount that is away stays known as away. It is told of each mount a walk accepts, which is
// held to from then on as the start's are, of each mount a walk reads under another name, and of
// each folder a walk left out for being on other storage, since it learns of those from the folders
// a pass reads.

// lookAgain brings the coverage up to date and returns the listings of the pass that asked.
// The walk's listings are the pass's own, so each covered folder is listed once for both.
//
// The first pass after the start takes the startup walk's and walks nothing. Where there is no
// storage to hold a walk to, the coverage stays as it is. An interrupted walk publishes
// nothing and returns the context's error.
func (e *Engine) lookAgain(ctx context.Context) (*listings, error) {
	if l := e.carried.Swap(nil); l != nil {
		return l, nil
	}
	// One at a time: each walk adds to the record the last one left.
	e.rewalking.Lock()
	defer e.rewalking.Unlock()
	was := e.coverage.Load()
	if was == nil || was.storage == nil {
		return newListings(nil), nil
	}
	walk, err := was.storage.Rewalk(ctx, func(dir string, missing func() bool) bool {
		return e.storageGuard().confirmGone(e.Log, dir, missing)
	})
	switch {
	case errors.Is(err, startup.ErrNoFreshView):
		return newListings(nil), nil
	case err != nil:
		return nil, err
	}
	for _, r := range walk.LeftOut {
		if _, recorded := was.storage.Directory(r.Path); recorded && r.OtherStorage {
			e.storageGuard().otherSeen(e.Log, r.Path)
		}
	}
	for _, dir := range walk.Mounts {
		if live, covered := walk.Storage.Directory(dir); covered {
			e.storageGuard().accepted(dir, live, len(walk.Entries[dir]) > 0)
		}
	}
	e.storageGuard().nowRead(walk.Renamed)
	e.storageGuard().otherMounts(walk.OtherMounts)
	e.reportLeftOut(walk)
	e.reportFolders(was.dirs, walk.Coverage)
	e.coverage.Store(&coverage{dirs: walk.Coverage, storage: walk.Storage})
	return newListings(walk.Entries), nil
}

// reportLeftOut says which folders a walk left out, once each until the reason changes, and
// says when one is read again. The rest of the library carries on either way.
func (e *Engine) reportLeftOut(walk startup.Walk) {
	now := make(map[string]string, len(walk.LeftOut))
	for _, r := range walk.LeftOut {
		if r.Links {
			key := "links into " + r.Path + ": " + r.Detail
			now[key] = r.Detail
			if _, said := e.leftOut[key]; !said {
				e.Log.Warn("links in the library could not be followed, and a folder one of them leads to is left out of the scan",
					"leading_into", r.Path, "why", r.Detail, "next", r.Next)
			}
			continue
		}
		now[r.Path] = r.Detail
		if why, said := e.leftOut[r.Path]; said && why == r.Detail {
			continue
		}
		say := e.Log.Warn
		atDoor, said := e.storageRefusals.Load(r.Path)
		switch {
		case r.Declaration == "" && !r.SinceStart && e.storage.leftOutAtStart(r.Path):
			// The start said so. Storage that needs a declaration is new since: a start
			// that met it would have refused.
			e.Log.Debug("a library folder the start left out is still left out", "path", r.Path, "why", r.Detail)
			continue
		case said && atDoor == r.Detail, r.Declaration == "" && e.storage.warnedThisPass(r.Path):
			say = e.Log.Info // it has had its warning
		}
		e.storageRefusals.Store(r.Path, r.Detail) // so a file submitted there is not a second warning
		args := []any{"path", r.Path, "why", r.Detail}
		if r.Declaration != "" {
			args = append(args, "declaration", r.Declaration)
		}
		say("a library folder is left out of the scan, with everything beneath it; the rest of the library carries on",
			append(args, "next", r.Next)...)
	}
	for path, why := range e.leftOut {
		if _, still := now[path]; still {
			continue
		}
		e.storageRefusals.CompareAndDelete(path, why)
		if _, read := walk.Entries[path]; read {
			e.Log.Info("a library folder that was left out is read again", "path", path, "was", why)
		}
	}
	e.leftOut = now
}

// reportFolders says how the folders a pass reads changed since the last one.
func (e *Engine) reportFolders(was, now []string) {
	added, firstAdded := missingFrom(was, now)
	removed, firstRemoved := missingFrom(now, was)
	if added == 0 && removed == 0 {
		return
	}
	args := []any{"added", added, "no_longer_read", removed, "directories_covered", len(now)}
	if added > 0 {
		args = append(args, "first_added", firstAdded)
	}
	if removed > 0 {
		args = append(args, "first_no_longer_read", firstRemoved)
	}
	e.Log.Info("the library's folders have changed since the last pass", args...)
}

// missingFrom counts the directories of dirs that are not in from, and names the first. The
// retention areas holdfast makes for itself are no library folders.
func missingFrom(from, dirs []string) (n int, first string) {
	in := make(map[string]bool, len(from))
	for _, d := range from {
		in[d] = true
	}
	for _, d := range dirs {
		if in[d] || IsRetentionDir(d) {
			continue
		}
		if n++; n == 1 {
			first = d
		}
	}
	return n, first
}
