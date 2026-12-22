package startup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
)

// ErrNoFreshView reports a check that was given no way to look at the host again (Check.Fresh).
var ErrNoFreshView = errors.New("this check was given no way to look at the host again")

// Walk is what a walk made after the start covered.
type Walk struct {
	// Coverage and Entries are Result's, in the same order and under the same rules.
	Coverage []string
	Entries  map[string][]Entry
	// LeftOut is every directory the walk met and did not take, with why, except the ones an
	// exclude pattern reaches. Nothing beneath one was looked at.
	LeftOut []*Refusal
	// Mounts is every mount this walk accepted that was not what is recorded of its path.
	Mounts []string
	// Storage is the storage this walk was held to, with what it added.
	Storage *Storage
}

// Rewalk walks the library roots again while the run goes on, to find the folders made since.
//
// It decides nothing itself. A directory that is still exactly what was recorded for it is
// taken, and Admit answers for every other one, so a walk takes no directory that a file in it
// would be refused for, and asks what the start asks.
//
// It ADDS a directory Admit accepts to the record, with the mount it is where it is one, so
// that storage first seen by a walk is held to from then on as the start's is. A directory
// deleted and made again on the same device has its number brought up to date.
//
// It never RENAMES a directory. One that several names lead to is read by the name it was read
// by before for as long as that name leads to it, whatever has appeared earlier in the walk's
// order, also where it was made again in between: ledger rows, undo records and withheld paths
// go by that name.
//
// It never REPLACES what is recorded of a root, of a mount, or of a directory that is on other
// storage now: those stay refused until the recorded storage is back. It forgets nothing, so
// a mount that goes away is not taken for a plain folder. And it remembers no failure of its
// own, so a folder that could not be read this time is asked about again the next.
//
// s is not changed. A cancelled walk returns the context's error and nothing else.
func (s *Storage) Rewalk(ctx context.Context) (Walk, error) {
	if s.check.Fresh == nil {
		return Walk{}, ErrNoFreshView
	}
	c := s.check
	c.Platform = c.Fresh()
	w := &rewalk{ctx: ctx, r: newCheckRun(c), now: s,
		out: Walk{Coverage: []string{}, Entries: map[string][]Entry{}}}
	for _, root := range w.r.roots {
		// One the start did not cover it has already reported: another path led to it.
		if _, covered := s.covered[root]; !covered {
			continue
		}
		if _, done := w.out.Entries[root]; done {
			continue // beneath another root
		}
		if err := w.enter(root, false); err != nil {
			return Walk{}, err
		}
	}
	w.out.Storage = w.now
	return w.out, nil
}

type rewalk struct {
	ctx context.Context
	r   *checkRun // the view of the host and the configured roots; it records nothing
	now *Storage  // what is recorded so far: the caller's own until something is added
	out Walk
	// copied is whether now is this walk's own to write to.
	copied bool
}

// enter takes one directory and everything beneath it, or leaves it out.
func (w *rewalk) enter(dir string, isLink bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	// The one listing answers both questions for a directory nothing happened to.
	want, known := w.now.owned(dir)
	var admitted *checkRun
	var target string // where an admitted dir leads
	for range 3 {
		if !known {
			var refused *Refusal
			if admitted, want, refused = w.now.admit(dir); refused != nil {
				if !refused.gone || w.r.isConfiguredRoot(dir) {
					w.leaveOut(refused)
				}
				return nil
			}
			var err error
			if target, err = admitted.resolvedForm(dir); err != nil {
				continue
			}
			// Admit takes a folder by its own name and by a link's. A walk takes it by the one it
			// is read by, also where it was made again and has another number.
			if name := w.now.nameOf(target); name != dir {
				if _, covered := w.now.covered[name]; covered && stillExposes(admitted, name, want.Region) {
					w.leaveOut(readUnderName(dir, name))
					return nil
				}
			}
			if isLink && admitted.excluded(target) {
				w.leaveOut(&Refusal{Path: dir, Detail: "it leads to " + target + ", which an exclude_paths pattern excludes",
					Next: "nothing, if that is meant: its files stay out for as long as the pattern does"})
				return nil
			}
		}
		at, entries, err := w.r.c.Platform.ReadDir(dir)
		if err == nil && at == want {
			if admitted != nil {
				w.add(admitted, dir, target, want, isLink)
			}
			return w.descend(dir, entries)
		}
		if known || err == nil {
			// Not what was recorded, or opening it reached something else, as an idle
			// automount does. Admit says what that is.
			known = false
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			w.leaveOut(&Refusal{Path: dir, Detail: fmt.Sprintf("it could not be listed: %v", err),
				Next: "let holdfast list it; it is looked at again on the next pass"})
		}
		return nil
	}
	w.leaveOut(&Refusal{Path: dir, Detail: "it changed while it was being looked at",
		Next: "nothing: it is looked at again on the next pass"})
	return nil
}

// descend takes what a directory listed.
func (w *rewalk) descend(dir string, entries []Entry) error {
	if w.r.isConfiguredRoot(dir) {
		// A root that lists nothing and did before is what an unmounted library looks like where
		// nothing else tells the two apart.
		if len(entries) == 0 && w.now.filled[dir] {
			w.leaveOut(&Refusal{Path: dir, Detail: "it is empty and was not before",
				Next: "mount the library; if it was emptied on purpose, it is read again once it holds something"})
			return nil
		}
		if len(entries) > 0 && !w.now.filled[dir] {
			w.own().filled[dir] = true
		}
	}
	w.out.Coverage = append(w.out.Coverage, dir)
	w.out.Entries[dir] = entries
	for i := range entries {
		e := &entries[i]
		if !e.IsDir && !e.IsLink {
			continue
		}
		child := filepath.Join(dir, e.Name)
		// An excluded folder is looked at once, when it is new, and never again: a mount there
		// that has stopped answering is none of a pass's business.
		if w.now.skipped[child] {
			e.ResolvesToDir = true
			continue
		}
		excluded := w.r.excluded(child)
		if e.IsLink || excluded {
			info, err := w.r.c.Platform.Inspect(child)
			if err != nil {
				_, was := w.now.covered[child]
				if !excluded && (was || !errors.Is(err, fs.ErrNotExist)) {
					w.leaveOut(uninspectable(child, err))
				}
				continue
			}
			if !info.IsDir {
				continue
			}
			if excluded {
				e.ResolvesToDir = true
				w.prune(child, info)
				continue
			}
		}
		e.ResolvesToDir = true
		if err := w.enter(child, e.IsLink); err != nil {
			return err
		}
	}
	return nil
}

func readUnderName(dir, name string) *Refusal {
	return &Refusal{Path: dir, Detail: "it exposes storage that is read under " + name,
		Next: "nothing: its files are read once, from there"}
}

func (w *rewalk) leaveOut(r *Refusal) { w.out.LeftOut = append(w.out.LeftOut, r) }

// own returns the record to write to, copied first so that s stays as its readers know it.
func (w *rewalk) own() *Storage {
	if !w.copied {
		next := *w.now
		next.covered, next.linked, next.entered = maps.Clone(next.covered), maps.Clone(next.linked), maps.Clone(next.entered)
		next.mounts, next.filled, next.skipped = maps.Clone(next.mounts), maps.Clone(next.filled), maps.Clone(next.skipped)
		next.named = maps.Clone(next.named)
		next.accepted = next.Accepted()
		w.now, w.copied = &next, true
	}
	return w.now
}

// add records a directory Admit accepted, which leads to target, and the mounts r accepted on
// the way to it.
func (w *rewalk) add(r *checkRun, dir, target string, live Info, isLink bool) {
	s := w.own()
	s.covered[dir] = live
	s.entered[live.Region] = regionEntry{path: dir, info: live}
	if s.nameOf(target) != dir {
		s.named[target] = dir
	}
	if isLink {
		s.linked[target] = dir
	}
	s.accept(r)
	if slices.Contains(r.res.Mounts, dir) {
		w.out.Mounts = append(w.out.Mounts, dir)
	}
}

// prune records an excluded directory's storage, so that the same storage under a name no
// pattern reaches is declined (checkRun.prune).
func (w *rewalk) prune(dir string, info Info) {
	w.own().skipped[dir] = true
	if prev, ok := w.now.entered[info.Region]; ok && (prev.path == dir || stillExposes(w.r, prev.path, info.Region)) {
		return
	}
	w.own().entered[info.Region] = regionEntry{path: dir, pruned: true}
}

// owned returns what is recorded of dir, and whether its storage is read under dir itself
// (readUnder), which is when one look at it settles that nothing happened to it.
func (s *Storage) owned(dir string) (Info, bool) {
	was, covered := s.covered[dir]
	return was, covered && s.entered[was.Region].path == dir
}
