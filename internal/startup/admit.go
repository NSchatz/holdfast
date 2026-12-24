package startup

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// Refusal is why a directory may not be acted on now, although the run started.
type Refusal struct {
	// Path is the directory whose storage was refused: the one asked about, or one above it.
	Path string
	// Detail is what was found there.
	Detail string
	// Declaration is the exact allow_non_local entry that would allow the storage, empty
	// where no declaration could.
	Declaration string
	// Next is what an operator does about it.
	Next string
}

func (r *Refusal) Error() string { return r.Path + ": " + r.Detail }

// nextRestart is the remedy where the storage itself may be fine and what is out of date is
// the walk: a start checks everything afresh.
//
// It says what a restart accepts, because one made while other storage is there is what loses the
// ledger rows and undo records of the files on the first. An empty mountpoint loses none.
const nextRestart = "put the storage back as it was; if the change is meant, restart holdfast, which " +
	"accepts what is mounted then and takes files missing from it as deleted"

// Admit decides whether dir may be acted on now, and returns what dir is now when it may.
//
// It answers the question the start answered, for a path the start could not see: storage
// mounted since, or a directory made since. The nearest directory above dir that is still
// exactly what the walk listed is the anchor; every directory below it, down to dir, then
// meets the walk's own checks (meet, applyDeclarations). So a covered directory whose storage
// is unchanged costs one look, and a plain new folder beneath one is admitted.
//
// Every call looks at the host afresh (Check.Fresh): a Platform caches the mount table, and
// one kept from the start could never see a later mount.
func (s *Storage) Admit(dir string) (Info, *Refusal) {
	dir = cleanPath(dir)
	if s.check.Fresh == nil {
		return Info{}, &Refusal{Path: dir, Detail: "this check was given no way to look at the host again",
			Next: "report this: it is a defect in holdfast, and nothing is acted on until it is fixed"}
	}
	c := s.check
	c.Platform = c.Fresh()
	r := newCheckRun(c)

	var below []string
	at, parent := dir, Info{}
	for {
		if was, covered := s.covered[at]; covered {
			if live, err := r.c.Platform.Inspect(at); err == nil && live == was {
				parent = live
				break
			}
		}
		if r.isConfiguredRoot(at) {
			return Info{}, s.refuseRoot(r, at)
		}
		up := filepath.Dir(at)
		if up == at {
			return Info{}, &Refusal{Path: dir, Detail: "it is beneath no configured library root",
				Next: "add the library root that holds it to library_roots"}
		}
		below = append(below, at)
		at = up
	}
	for i := len(below) - 1; i >= 0; i-- {
		live, refused := s.admitChild(r, below[i], parent)
		if refused != nil {
			return Info{}, refused
		}
		parent = live
	}
	return parent, nil
}

// refuseRoot is the refusal for a library root that is not what the walk listed. There is
// nothing above a root to anchor on, so it is refused whatever is there now; its storage is
// classified to say which declaration a restart would need.
func (s *Storage) refuseRoot(r *checkRun, root string) *Refusal {
	live, err := r.c.Platform.Inspect(root)
	if err != nil {
		return uninspectable(root, err)
	}
	was, covered := s.covered[root]
	if !covered {
		// A root the start declined is one another path already led to, and a restart would
		// decline it again. The remedy is the path the walk went by.
		if prev, entered := s.entered[live.Region]; entered && stillExposes(r, prev.path, live.Region) {
			if prev.pruned {
				return &Refusal{Path: root, Detail: prev.describeExcluded("this library root"),
					Next: "nothing, if that is meant: its files stay out for as long as the exclude_paths pattern does"}
			}
			return &Refusal{Path: root,
				Detail: "this library root exposes storage the startup check walked under " + prev.path,
				Next:   "submit the file by its path under " + prev.path}
		}
		return &Refusal{Path: root, Detail: "the startup check read nothing beneath this library root", Next: nextRestart}
	}
	r.classifyPath(KindLibraryRoot, root)
	if refused := s.undeclared(r); refused != nil {
		return refused
	}
	return changed(root, was, live)
}

// admitChild applies the walk's checks to one directory whose parent was just admitted.
func (s *Storage) admitChild(r *checkRun, child string, parent Info) (Info, *Refusal) {
	live, err := r.c.Platform.Inspect(child)
	if err != nil {
		return live, uninspectable(child, err)
	}
	target, err := r.resolvedForm(child)
	if err != nil {
		return live, uninspectable(child, err)
	}
	if !r.resolvedWithinRoots(target) {
		return live, &Refusal{Path: child,
			Detail: fmt.Sprintf("it resolves to %s, which is beneath no configured library root", target),
			Next:   "add the library root that holds the target to library_roots"}
	}

	// The very directory the start covered, under this name or the name of a link to it, which
	// may be gone since. It is one directory with one real path, which the start checked, so it
	// is admitted. A bind mount of it is not: that is a second real path to the same files, and
	// the region rule in meet declines it.
	was, covered := s.recorded(child, target)
	if covered && live == was && child == target && !r.excluded(child) {
		return live, nil
	}

	next := "submit the file under the path a scan reaches it by, or restart holdfast if the layout has changed"
	if prev, entered := s.entered[live.Region]; entered && stillExposes(r, prev.path, live.Region) {
		// One the start could not list is declined too: a scan takes nothing from it either.
		if prev.err != nil {
			next = "let holdfast list " + prev.path + ", then restart it"
		}
		r.entered[live.Region] = prev
	}

	why := ""
	descend := r.meet(child, live, parent)
	if !descend {
		why = r.res.Notices[len(r.res.Notices)-1].Detail
	}
	if refused := s.undeclared(r); refused != nil {
		return live, refused
	}
	if !descend {
		return live, &Refusal{Path: child, Detail: why, Next: next}
	}
	// A directory the walk covered that is not what it was. One deleted and made again is a
	// plain new folder. One on other storage, one that is a mount point now, and one that was
	// a mount point then - so this may be the bare directory beneath it - are not.
	if covered && (live.DevID != was.DevID || r.isMountPoint(child, live, parent)) || s.wasMount(target) {
		return live, changed(child, was, live)
	}
	return live, nil
}

// recorded returns what the walk recorded of a directory, under the name asked about, under
// its resolved path, or under the name of a link the walk reached it through.
func (s *Storage) recorded(child, target string) (Info, bool) {
	for _, name := range []string{child, target} {
		if was, ok := s.covered[name]; ok {
			return was, true
		}
	}
	for at, below := target, ""; ; {
		if link, ok := s.linked[at]; ok {
			if was, ok := s.covered[filepath.Join(link, below)]; ok {
				return was, true
			}
		}
		up := filepath.Dir(at)
		if up == at {
			return Info{}, false
		}
		at, below = up, filepath.Join(filepath.Base(at), below)
	}
}

// stillExposes reports whether the path the walk entered a region by still leads to it. A
// filesystem gives a deleted directory's number to the next one made, so a number the walk
// recorded may now name a new folder. A path that cannot be looked at still counts.
func stillExposes(r *checkRun, path string, reg Region) bool {
	info, err := r.c.Platform.Inspect(path)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return info.Region == reg
}

// undeclared turns the first ground the checks established against the paths met so far into
// a refusal, weighing the declarations exactly as the start does.
func (s *Storage) undeclared(r *checkRun) *Refusal {
	r.applyDeclarations(s.declarations)
	if len(r.res.Causes) == 0 {
		return nil
	}
	c := r.res.Causes[0]
	if c.Declaration == "" {
		return &Refusal{Path: c.Path, Detail: c.Detail, Next: c.Remedy}
	}
	return &Refusal{Path: c.Path,
		Detail:      "it is on storage classified " + c.Detail + ", and no " + ConfigKey + " entry covers it",
		Declaration: c.Declaration,
		Next:        "unmount it, or add the declaration to " + ConfigKey + " and restart holdfast"}
}

// wasMount reports whether a filesystem was mounted at this resolved path at the start.
func (s *Storage) wasMount(target string) bool { return s.mounts[target] }

func changed(path string, was, live Info) *Refusal {
	then := "a mount point"
	if was != (Info{}) {
		then = was.describe()
	}
	return &Refusal{Path: path,
		Detail: fmt.Sprintf("it is no longer the storage the startup check accepted (it was %s, and is %s)",
			then, live.describe()),
		Next: nextRestart}
}

func (i Info) describe() string {
	return fmt.Sprintf("directory %s of filesystem %s on device %s", i.Region.Node, i.Region.FS, i.DevID)
}

func uninspectable(path string, err error) *Refusal {
	if errors.Is(err, fs.ErrPermission) {
		c := deniedCause(path)
		return &Refusal{Path: path, Detail: c.Detail, Next: c.Remedy}
	}
	return &Refusal{Path: path, Detail: fmt.Sprintf("it could not be inspected: %v", err),
		Next: "repair the storage; the file is checked again when it is next offered"}
}
