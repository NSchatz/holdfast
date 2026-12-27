package startup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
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
	// Mounts is every mount this walk accepted that was not what is recorded of its path, and
	// every library root in Renamed.
	Mounts []string
	// OtherMounts is every mount this walk read under another name, which it did not take.
	OtherMounts []string
	// Renamed is every directory this walk took that was read under another name before, which
	// is gone. What the start said of it, that it was read elsewhere, no longer holds.
	Renamed []string
	// Storage is the storage this walk was held to, with what it added.
	Storage *Storage
}

// Rewalk walks the library roots again while the run goes on, to find the folders made since.
//
// It decides nothing itself. A directory that is still exactly what was recorded for it is
// taken, and Admit answers for every other one, so a walk takes no directory that a file in it
// would be refused for, and asks what the start asks. The one exception is a library root that
// was read under another name: Admit knows no other, and a walk takes the root by its own once
// that name is gone and the root is the very directory recorded under it.
//
// It ADDS a directory Admit accepts to the record, with the mount it is where it is one, so
// that storage first seen by a walk is held to from then on as the start's is. A directory
// deleted and made again on the same device has its number brought up to date.
//
// It never RENAMES a directory. One that several names lead to is read by the name it was read
// by before for as long as that name leads to it, whatever has appeared earlier in the walk's
// order, also where it was made again in between: ledger rows, undo records and withheld paths
// go by that name. A name that no longer leads there gives way only where it is GONE, and a name
// on storage that is away is not: until that is back the directory is left out. gone answers
// that. It is asked about a directory, whether what is missing from it was deleted and is not
// away, and is handed the look that finds it missing.
//
// It never REPLACES what is recorded of a root, of a mount, or of a directory that is on other
// storage now: those stay refused until the recorded storage is back. It forgets nothing, so
// a mount that goes away is not taken for a plain folder. And it remembers no failure of its
// own, so a folder that could not be read this time is asked about again the next.
//
// s is not changed. A cancelled walk returns the context's error and nothing else.
func (s *Storage) Rewalk(ctx context.Context, gone func(dir string, missing func() bool) bool) (Walk, error) {
	if s.check.Fresh == nil {
		return Walk{}, ErrNoFreshView
	}
	c := s.check
	c.Platform = c.Fresh()
	w := &rewalk{ctx: ctx, r: newCheckRun(c), now: s, gone: gone, goneAt: map[string]bool{}, broken: map[string]bool{},
		out: Walk{Coverage: []string{}, Entries: map[string][]Entry{}}}
	if mounts, err := c.Platform.Mounts(); err == nil {
		w.mounts = mounts
	}
	real := map[string]string{}
	roots := slices.DeleteFunc(slices.Clone(w.r.roots), func(root string) bool {
		return !w.r.classifies(root) // a run narrowed to other roots asks this one nothing
	})
	for _, root := range roots {
		if to, err := w.r.resolvedForm(root); err == nil {
			real[root] = to
			w.roots = append(w.roots, to)
		}
	}
	var elsewhere []string // the roots that were read under another path
	for _, root := range roots {
		if _, covered := s.covered[root]; !covered {
			elsewhere = append(elsewhere, root)
			continue
		}
		if _, done := w.out.Entries[root]; done {
			continue // beneath another root
		}
		if err := w.enter(root, real[root], false); err != nil {
			return Walk{}, err
		}
	}
	for _, root := range elsewhere {
		if !w.readElsewhere(root, real[root]) {
			continue
		}
		if err := w.enter(root, real[root], false); err != nil {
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
	// mounts is the mount table as the walk began, nil where it cannot be read, and roots where
	// the library roots are.
	mounts map[string]string
	roots  []string
	// gone is Rewalk's, and goneAt what it answered of each path that is missing.
	gone   func(dir string, missing func() bool) bool
	goneAt map[string]bool
	// broken is what has been said of links that could not be followed, by cause.
	broken map[string]bool
	// copied is whether now is this walk's own to write to.
	copied bool
}

// enter takes one directory and everything beneath it, or leaves it out. real is where dir is,
// links resolved, and "" where that is not known.
func (w *rewalk) enter(dir, real string, isLink bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	// The one listing answers both questions for a directory nothing happened to.
	want, known := w.now.owned(dir)
	var admitted *checkRun
	var target string // where an admitted dir leads
	renamed := false
	for range 3 {
		if !known {
			var refused *Refusal
			if admitted, want, refused = w.now.admit(dir); refused != nil {
				if !refused.gone || w.r.isConfiguredRoot(dir) {
					w.leaveOut(refused)
				}
				w.otherMount(refused, isLink)
				return nil
			}
			var err error
			if target, err = admitted.resolvedForm(dir); err != nil {
				continue
			}
			if renamed, refused = w.keepsItsName(admitted, dir, target, want.Region); refused != nil {
				w.leaveOut(refused)
				w.otherMount(refused, isLink)
				return nil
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
			if renamed {
				w.out.Renamed = append(w.out.Renamed, dir)
			}
			return w.descend(dir, real, entries)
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
func (w *rewalk) descend(dir, real string, entries []Entry) error {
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
		_, was := w.now.covered[child]
		at, refused, held := w.untouched(child, real, e)
		if refused != nil {
			// What a new link leads to is not known, and may as well be a file.
			e.ResolvesToDir = e.IsDir || was
			switch {
			case excluded:
			case e.ResolvesToDir:
				w.leaveOut(refused)
			case !w.r.resolvedWithinRoots(refused.Path):
				w.leaveOutLinks(refused.Path, "it is beneath no configured library root, and not storage this run accepts")
			}
			continue
		}
		if e.IsLink || excluded {
			info, err := w.r.c.Platform.Inspect(child)
			if err != nil {
				switch {
				case excluded:
				case was || e.IsDir:
					w.leaveOut(uninspectable(child, err))
				case !errors.Is(err, fs.ErrNotExist):
					w.leaveOutLinks(held, "what they lead to could not be inspected: "+causeOf(err))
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
			if e.IsLink {
				at = "" // a link's end is resolved once it is known to answer
				if to, err := w.r.c.Platform.Resolve(child); err == nil {
					at = cleanPath(to)
				}
			}
		}
		e.ResolvesToDir = true
		if err := w.enter(child, at, e.IsLink); err != nil {
			return err
		}
	}
	return nil
}

// untouched decides about an entry from the mount table alone where that is enough: a mount that
// a start would refuse for its type is refused without a look at it, because one that has stopped
// answering would hold the walk up, and the shutdown with it. at is where a folder is, links
// resolved, and held the mount that holds what a link leads to.
func (w *rewalk) untouched(child, real string, e *Entry) (at string, refused *Refusal, held string) {
	if w.mounts == nil || real == "" {
		return "", nil, "/"
	}
	at = filepath.Join(real, e.Name)
	if !e.IsLink {
		if typ, mounted := w.mounts[at]; mounted && !w.passes(at, typ) {
			refused = w.refusedByType(child, at, typ)
		}
		return at, refused, at
	}
	point, end := w.follow(at)
	if typ := w.mounts[point]; !w.passes(point, typ) {
		if refused = w.refusedByType(child, end, typ); refused != nil && !w.known(child) {
			refused.Path = point
		}
	}
	return "", refused, point
}

func (w *rewalk) known(dir string) bool { _, ok := w.now.covered[dir]; return ok }

// otherMount reports a folder refused as a second name where it is a mount. A link to one is none.
func (w *rewalk) otherMount(refused *Refusal, isLink bool) {
	if refused.readAs != "" && !isLink && w.r.mountedAt(refused.Path) {
		w.out.OtherMounts = append(w.out.OtherMounts, refused.Path)
	}
}

// follow follows a link with looks at links alone, and stops before a mount that does not pass.
// It returns the mount it ended on and the path it got to, the rest of it unresolved.
func (w *rewalk) follow(link string) (point, end string) {
	cur, rest := filepath.Dir(link), []string{filepath.Base(link)}
	for hops := 0; len(rest) > 0; {
		name := rest[0]
		rest = rest[1:]
		next := filepath.Join(cur, name) // "", "." and ".." included
		if typ, mounted := w.mounts[next]; mounted {
			if !w.passes(next, typ) {
				return next, filepath.Join(append([]string{next}, rest...)...)
			}
			cur = next
			continue
		}
		to, err := w.r.c.Platform.Readlink(next)
		if hops++; err != nil || hops > 1000 {
			break // the look that follows says what is wrong with it
		}
		if to == "" {
			cur = next
			continue
		}
		if filepath.IsAbs(to) {
			cur = "/"
		}
		rest = append(strings.Split(to, "/"), rest...)
	}
	for point = cur; point != filepath.Dir(point); point = filepath.Dir(point) {
		if _, mounted := w.mounts[point]; mounted {
			break
		}
	}
	return point, cur
}

// passes reports whether a mount may be looked at: one of local type, one already
// accepted, and one that holds a library root. An idle automount is none of these: opening it
// mounts what it stands for, and that can be a share that does not answer.
func (w *rewalk) passes(point, typ string) bool {
	if classify(typ, nil).Class.IsLocal() || w.now.wasMount(point) {
		return true
	}
	return slices.ContainsFunc(w.roots, func(root string) bool { return withinResolved(root, point) })
}

// refusedByType weighs a mount that does not pass against the declarations, as Admit does. It
// returns nil where one covers it.
func (w *rewalk) refusedByType(dir, target, typ string) *Refusal {
	r := newCheckRun(w.r.c)
	cl := classify(typ, nil)
	r.addRecord(Record{Kind: KindMount, Path: dir, Resolved: target, Class: cl.Class, Type: cl.Type, Reason: cl.Reason})
	return w.now.undeclared(r)
}

// leaveOutLinks reports links that could not be followed once for the mount they lead into and
// the reason, and not once for each: a folder of links to films is as long as a library.
func (w *rewalk) leaveOutLinks(point, why string) {
	if !w.broken[point+"\x00"+why] {
		w.broken[point+"\x00"+why] = true
		w.leaveOut(&Refusal{Path: point, Links: true, Detail: why,
			Next: "repair or mount that storage, or remove the links; they are tried again on the next pass"})
	}
}

// causeOf is the reason in err without the path it is about.
func causeOf(err error) string {
	var at *fs.PathError
	if errors.As(err, &at) {
		return at.Err.Error()
	}
	return err.Error()
}

// keepsItsName refuses dir, which leads to target, where that storage is read by another name:
// one that leads there still, or that is missing because the storage it was on is away. renamed
// is whether there was such a name and it is gone.
func (w *rewalk) keepsItsName(r *checkRun, dir, target string, reg Region) (renamed bool, refused *Refusal) {
	names := []string{w.now.nameOf(target)} // also where target was made again and has another number
	if !w.known(names[0]) {
		names = nil
	}
	if by, met := w.now.entered[reg]; met {
		names = append(names, by.path)
	}
	for _, name := range names {
		switch {
		case name == dir:
		case stillExposes(r, name, reg):
			return false, readUnderName(dir, name)
		case !w.isGone(r, name, reg):
			return false, &Refusal{Path: dir, SinceStart: true, Detail: "it was read under " + name + ", and the storage that name was on is not as it was",
				Next: "put that storage back; if the name is gone for good, restart holdfast, which reads the folder " +
					"under this one and judges its files as new"}
		default:
			renamed = true
		}
	}
	return renamed, nil
}

// isGone reports whether a name that no longer leads to reg was deleted, or changed, on storage
// that is all there. A deleted link is asked about where it was, and a deleted folder as itself,
// since it may have been a mount that took its mountpoint along.
func (w *rewalk) isGone(r *checkRun, name string, reg Region) bool {
	missing := name
	for d := name; d != filepath.Dir(d) && !w.r.isConfiguredRoot(d); d = filepath.Dir(d) {
		if _, err := r.c.Platform.Inspect(d); errors.Is(err, fs.ErrNotExist) {
			missing = d
		}
	}
	if gone, asked := w.goneAt[missing]; asked {
		return gone
	}
	ask := name
	if up := filepath.Dir(missing); !w.r.isConfiguredRoot(missing) && slices.Contains(slices.Collect(maps.Values(w.now.linked)), missing) {
		_, entries, err := r.c.Platform.ReadDir(up)
		if err == nil && !slices.ContainsFunc(entries, func(e Entry) bool { return e.Name == filepath.Base(missing) }) {
			ask = up
		}
	}
	gone := w.gone(ask, func() bool { return !stillExposes(r, name, reg) })
	w.goneAt[missing] = gone
	return gone
}

// leaveOutRoot leaves out a root that nothing reads, which is news to the start's report.
func (w *rewalk) leaveOutRoot(r *Refusal) {
	r.SinceStart = true
	w.leaveOut(r)
}

// readElsewhere decides about a library root that is read under another path, a link in another
// root for one. It reports whether that name is gone and the root is now to be read by its own,
// and says why where nothing reads it. The start has reported one that it is read elsewhere.
func (w *rewalk) readElsewhere(root, real string) bool {
	live, err := w.r.c.Platform.Inspect(root)
	if err != nil {
		w.leaveOutRoot(uninspectable(root, err))
		return false
	}
	name := w.now.nameOf(real)
	was, known := w.now.covered[name]
	if !known {
		if by, met := w.now.entered[live.Region]; !met || !stillExposes(w.r, by.path, live.Region) {
			w.leaveOutRoot(w.now.refuseRoot(w.r, root))
		} else {
			w.alsoNamed(root, by.path)
		}
		return false
	}
	if stillExposes(w.r, name, live.Region) {
		w.alsoNamed(root, name)
		if _, read := w.out.Entries[name]; !read {
			w.leaveOutRoot(&Refusal{Path: root, Detail: "it is read under " + name + ", which is left out itself",
				Next: "what is said of that path"})
		}
		return false
	}
	if live != was {
		w.leaveOutRoot(changed(root, was))
		return false
	}
	if _, refused := w.keepsItsName(w.r, root, real, live.Region); refused != nil {
		w.leaveOutRoot(refused)
		return false
	}
	w.add(w.r, root, real, live, false)
	w.out.Mounts, w.out.Renamed = append(w.out.Mounts, root), append(w.out.Renamed, root)
	return true
}

func readUnderName(dir, name string) *Refusal {
	return &Refusal{Path: dir, readAs: name, Detail: "it exposes storage that is read under " + name,
		Next: "nothing: its files are read once, from there"}
}

func (w *rewalk) leaveOut(r *Refusal) {
	w.out.LeftOut = append(w.out.LeftOut, r)
	w.alsoNamed(r.Path, r.readAs)
}

// alsoNamed records that dir is another name of the folder read as name, as the start does of a
// path it declines. A name that leads to another folder now is given up. One that nothing is at
// stays: its storage can be away, and what the ledger holds a file by there counts until it is back.
func (w *rewalk) alsoNamed(dir, name string) {
	if dir == name || !w.known(name) || slices.Contains(w.now.names[dir], name) {
		return
	}
	names, reg := w.own().names, w.now.covered[name].Region
	together := []string{dir, name}
	for _, other := range slices.Concat(names[dir], names[name]) {
		if at, err := w.r.c.Platform.Inspect(other); err != nil || at.Region == reg {
			together = append(together, other)
		}
	}
	for _, other := range together {
		nameApart(names, other)
	}
	for _, other := range together {
		nameTogether(names, dir, other)
	}
}

// own returns the record to write to, copied first so that s stays as its readers know it.
func (w *rewalk) own() *Storage {
	if !w.copied {
		next := *w.now
		next.covered, next.linked, next.entered = maps.Clone(next.covered), maps.Clone(next.linked), maps.Clone(next.entered)
		next.mounts, next.filled, next.skipped = maps.Clone(next.mounts), maps.Clone(next.filled), maps.Clone(next.skipped)
		next.named, next.names = maps.Clone(next.named), maps.Clone(next.names)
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
		w.alsoNamed(target, dir)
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
