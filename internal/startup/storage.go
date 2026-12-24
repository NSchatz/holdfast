package startup

import (
	"maps"
	"path/filepath"
	"slices"
)

// Storage is what one startup check established about the storage it covered: what every
// covered directory was when the walk listed it, and the checked paths it accepted. It is
// immutable, so any number of goroutines may read one: a later walk that finds more hands back
// another (Rewalk).
type Storage struct {
	covered  map[string]Info
	accepted []Record
	// mounts is the resolved path of every accepted record that is a mount point itself. A
	// record can also be a link to a plain folder on another mount, or the state directory.
	mounts map[string]bool
	// linked is every link the walk covered a directory through, by where it led: a folder
	// covered only under a link's name is found by its own name through it.
	linked map[string]string
	// named is the name a directory is read by, by its resolved path, wherever the two differ: a
	// link to it, or a library root that is one. What is beneath it is named through it. Unlike
	// linked it says how things are now and not every way that led there.
	named map[string]string
	// names is every folder the walk met under more than one path, with all of them (names.go).
	names map[string][]string
	// entered is every region the walk met: covered, unlistable or pruned.
	entered map[Region]regionEntry
	// filled is the library roots that have listed anything.
	filled map[string]bool
	// skipped is the excluded directories the walk met. A later walk does not look at them.
	skipped map[string]bool
	// check is the configuration the start was decided over, and declarations its
	// well-formed opt-ins. Admit asks the same questions of a later layout with both.
	check        Check
	declarations []string
}

// Directory returns what a covered directory was when the walk listed it, under the path the
// coverage names it by, and whether the walk covered it at all.
func (s *Storage) Directory(dir string) (Info, bool) {
	info, ok := s.covered[cleanPath(dir)]
	return info, ok
}

// Accepted returns the library roots, mounts and state directory the check accepted: each is
// on storage classified local, or on storage a declaration covers.
func (s *Storage) Accepted() []Record { return slices.Clone(s.accepted) }

// storage snapshots what this check established. The maps are handed over, not copied:
// it is the last thing the check does, and nothing writes them afterwards.
func (r *checkRun) storage(declarations []string) *Storage {
	s := &Storage{covered: r.covered, linked: r.linked, names: r.names, entered: r.entered, check: r.c, declarations: declarations,
		named: maps.Clone(r.linked), mounts: map[string]bool{}, filled: map[string]bool{}, skipped: map[string]bool{}}
	for _, n := range r.res.Notices {
		if n.Kind == NoticeExcluded {
			s.skipped[n.Path] = true
		}
	}
	for _, root := range r.roots {
		if target, err := r.resolvedForm(root); err == nil && s.nameOf(target) != root && r.covered[root] != (Info{}) {
			s.named[target] = root
		}
		if len(r.res.Entries[root]) > 0 {
			s.filled[root] = true
		}
	}
	s.accept(r)
	return s
}

// nameOf returns the name the directory at a resolved path is read by.
func (s *Storage) nameOf(target string) string {
	for at, below := target, ""; ; {
		if name, ok := s.named[at]; ok {
			return filepath.Join(name, below)
		}
		up := filepath.Dir(at)
		if up == at {
			return target
		}
		at, below = up, filepath.Join(filepath.Base(at), below)
	}
}

// accept records the checked paths r accepted.
func (s *Storage) accept(r *checkRun) {
	for _, rec := range r.res.Records {
		if rec.Kind != KindScratchDir && !rec.Missing && !rec.Denied && (rec.Class.IsLocal() || rec.Covered) {
			s.accepted = append(s.accepted, rec)
			if rec.Kind == KindMount && rec.Path == rec.Resolved || rec.Kind != KindLibraryRoot && r.mountedAt(rec.Resolved) {
				s.mounts[rec.Resolved] = true
			}
		}
	}
}

// mountedAt reports whether path, already resolved, is a mount point: a filesystem boundary,
// or an entry of the mount table.
func (r *checkRun) mountedAt(path string) bool {
	at, err := r.c.Platform.Inspect(path)
	above, uerr := r.c.Platform.Inspect(filepath.Dir(path))
	if err == nil && uerr == nil && at.DevID != above.DevID {
		return true
	}
	mounted, err := r.c.Platform.MountPoint(path)
	return err == nil && mounted
}
