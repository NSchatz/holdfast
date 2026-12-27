package startup

import (
	"path/filepath"
	"slices"
	"strings"
)

// A folder can have several names: a link inside the library, or a bind mount. The walk covers it
// under one of them and declines the others. What the ledger says about a file may be written down
// under any, so the walk keeps them all.

// maxOtherNames bounds the names OtherNames looks through. Links that lead into one another make
// names without end.
const maxOtherNames = 32

// alsoNamed notes that the walk declined child because it had covered that folder as another path.
func (r *checkRun) alsoNamed(child string, reg Region) {
	if prev, ok := r.entered[reg]; ok && prev.err == nil && !prev.pruned && prev.path != child {
		nameTogether(r.names, prev.path, child)
	}
}

// nameTogether records that a and b are one folder. It makes a new list and changes none, because a
// published record can hold the old one.
func nameTogether(names map[string][]string, a, b string) {
	group := slices.Concat([]string{a, b}, names[a], names[b])
	slices.Sort(group)
	group = slices.Compact(group)
	for _, name := range group {
		names[name] = group
	}
}

// nameApart takes name from the folder it was a name of.
func nameApart(names map[string][]string, name string) {
	rest := slices.DeleteFunc(slices.Clone(names[name]), func(other string) bool { return other == name })
	delete(names, name)
	for _, other := range rest {
		names[other] = rest
	}
	if len(rest) == 1 {
		delete(names, rest[0])
	}
}

// OtherNames returns the other paths the walk could have reached path by, beneath any folder it met
// under more than one name. There are none where no folder above path has another name, which is the
// ordinary library. The layout may have changed since the walk: the caller checks that a name still
// leads to the same file. all is false where there were too many names to follow each of them.
func (s *Storage) OtherNames(path string) (names []string, all bool) {
	if len(s.names) == 0 {
		return nil, true
	}
	path = cleanPath(path)
	found := []string{path}
	i := 0
	for ; i < len(found) && len(found) <= maxOtherNames; i++ {
		for dir := filepath.Dir(found[i]); ; dir = filepath.Dir(dir) {
			for _, other := range s.names[dir] {
				if other == dir || strings.HasPrefix(other, dir+string(filepath.Separator)) {
					continue // itself, or a link back up from inside it, which adds no new name
				}
				if name := filepath.Join(other, strings.TrimPrefix(found[i], dir)); !slices.Contains(found, name) {
					found = append(found, name)
				}
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	return found[1:], i == len(found)
}
