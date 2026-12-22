package startup

import "slices"

// Storage is what one startup check established about the storage it covered: what every
// covered directory was when the walk listed it, and the checked paths it accepted. It is
// immutable, so any number of goroutines may read one.
type Storage struct {
	covered  map[string]Info
	accepted []Record
	// linked is every link the walk covered a directory through, by where it led: a folder
	// covered only under a link's name is found by its own name through it.
	linked map[string]string
	// entered is every region the walk met: covered, unlistable or pruned.
	entered map[Region]regionEntry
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
	s := &Storage{covered: r.covered, linked: r.linked, entered: r.entered, check: r.c, declarations: declarations}
	for _, rec := range r.res.Records {
		if rec.Kind != KindScratchDir && !rec.Missing && !rec.Denied && (rec.Class.IsLocal() || rec.Covered) {
			s.accepted = append(s.accepted, rec)
		}
	}
	return s
}
