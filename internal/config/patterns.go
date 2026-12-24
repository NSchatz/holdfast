package config

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Which configured patterns name nothing.
//
// A pattern that matches nothing is silent by nature: an exclude_paths entry that names no
// folder leaves the folder it was written for to be replaced, and an encode profile whose
// match selects no file leaves the settings it carries unused. Two readers answer for it,
// and neither refuses anything, because a pattern may name a folder that does not exist yet:
//
//   - UnreachableMatches reads the configuration alone, so `validate` can say it. It covers
//     the encode profiles; UnreachablePatterns is the same question for the path filters.
//   - PatternWatch is told of a library that was listed, so `plan` and the start of a run
//     can name every pattern that matched none of it.

// UnmatchedPattern is one configured pattern that matches nothing.
type UnmatchedPattern struct {
	// Key says where it is written: exclude_paths, include_paths, or the encode profile.
	Key string `json:"key"`
	// Pattern is the pattern itself, as configured.
	Pattern string `json:"pattern"`
	// Roots are the library roots it applies to, cleaned, in configuration order.
	Roots []string `json:"library_roots"`
	// Hint is what is known of the reason, empty where nothing is.
	Hint string `json:"hint,omitempty"`
}

// UnreachableMatches reports every encode profile whose match can select no file under any
// library root, decided from the configuration alone. The usual one is a match without its
// leading `**/`: `4K/**` reads like a path filter, which is weighed below the root, and a
// match is weighed against the file's whole path.
func (c *Config) UnreachableMatches() []UnmatchedPattern {
	roots := c.RootProfiles()
	var out []UnmatchedPattern
	for i := range c.EncodeProfiles {
		match := c.EncodeProfiles[i].Match
		if slices.ContainsFunc(roots, func(r Root) bool { return matchCanReach(match, r.Clean) }) {
			continue
		}
		u := c.profilePattern(i, roots)
		u.Hint = "a match with a / in it is weighed against a file's whole path, from its leading /, " +
			"and no path under a library root can match this one"
		if !strings.HasPrefix(match, "/") {
			u.Hint += fmt.Sprintf("; write %q to select it wherever it lies",
				"**/"+strings.TrimPrefix(matchSpelling(match), "./"))
		}
		out = append(out, u)
	}
	return out
}

// profilePattern is encode profile i's match as a report names it. A match belongs to no
// root, so it applies to all of them.
func (c *Config) profilePattern(i int, roots []Root) UnmatchedPattern {
	p := c.EncodeProfiles[i]
	u := UnmatchedPattern{Key: fmt.Sprintf("encode_profiles[%d] (%s) match", i, p.Name), Pattern: p.Match}
	for _, r := range roots {
		u.Roots = append(u.Roots, r.Clean)
	}
	return u
}

// matchCanReach reports whether an encode profile's match could select any path beneath
// rootClean: whether some leading part of it matches the whole of the root's path and leaves
// something for the file beneath, a `**` being able to cover both.
func matchCanReach(match, rootClean string) bool {
	if !strings.Contains(match, "/") {
		return true // the file's own name, or every file
	}
	pat := strings.Split(matchSpelling(match), "/")
	root := strings.Split(strings.TrimSuffix(filepath.ToSlash(rootClean), "/"), "/")
	for i := 1; i <= len(pat); i++ {
		if ok, err := matchSegments(pat[:i], root); err == nil && ok && (i < len(pat) || pat[i-1] == "**") {
			return true
		}
	}
	return false
}

// PatternWatch finds the configured patterns that match nothing in a library that was listed.
// It is told of every folder and every source in it, and weighs each pattern the way a scan
// does until the pattern has matched once.
//
// A filter's pattern is weighed against folders and files alike, each against its own path
// only: every folder a path lies in is told of too. An encode profile's match is weighed
// against the sources the filters leave, since those are the files it can decide.
type PatternWatch struct {
	roots []Root
	open  []*watchedPattern
}

// watchedPattern is one pattern nothing has matched yet.
type watchedPattern struct {
	UnmatchedPattern
	profile bool
}

// WatchPatterns starts a watch over every path pattern this configuration carries: the
// filters in force for each root, one written at the top level counted once for all the
// roots that inherit it, and every encode profile's match.
func (c *Config) WatchPatterns() *PatternWatch {
	w := &PatternWatch{roots: c.RootProfiles()}
	filters := map[string]*watchedPattern{}
	for _, r := range w.roots {
		for _, key := range filterKeys {
			for _, pattern := range r.Filters.Patterns(key) {
				id := key + "\x00" + pattern
				p, ok := filters[id]
				if !ok {
					p = &watchedPattern{UnmatchedPattern: UnmatchedPattern{Key: key, Pattern: pattern}}
					filters[id] = p
					w.open = append(w.open, p)
				}
				p.Roots = append(p.Roots, r.Clean)
			}
		}
	}
	unreachable := c.UnreachableMatches()
	for i := range c.EncodeProfiles {
		p := &watchedPattern{UnmatchedPattern: c.profilePattern(i, w.roots), profile: true}
		for _, u := range unreachable {
			if u.Key == p.Key {
				p.Hint = u.Hint
			}
		}
		w.open = append(w.open, p)
	}
	return w
}

// Folder tells the watch of one folder the library holds, whether or not it was listed.
func (w *PatternWatch) Folder(dir string) { w.see(dir, false) }

// Source tells the watch of one file a scan would take for a source.
func (w *PatternWatch) Source(file string) { w.see(file, true) }

// Unmatched is every pattern nothing the watch was told of has matched, in the order the
// configuration carries them.
func (w *PatternWatch) Unmatched() []UnmatchedPattern {
	out := make([]UnmatchedPattern, 0, len(w.open))
	for _, p := range w.open {
		out = append(out, p.UnmatchedPattern)
	}
	return out
}

// see weighs one path against every pattern still open, under the root a scan assigns it to.
func (w *PatternWatch) see(p string, source bool) {
	p = filepath.Clean(p)
	i := slices.IndexFunc(w.roots, func(r Root) bool { return r.Contains(p) })
	if i < 0 {
		return
	}
	root := w.roots[i]
	w.open = slices.DeleteFunc(w.open, func(o *watchedPattern) bool {
		if o.profile {
			if source {
				return o.weigh(p, selects) && root.Offers(p)
			}
			o.namesFolder(p)
			return false
		}
		if !slices.Contains(o.Roots, root.Clean) {
			return false
		}
		target := "."
		if strings.HasPrefix(o.Pattern, "/") {
			target = filepath.ToSlash(root.Clean)
		}
		if rel, ok := relUnder(root.Clean, p); ok {
			target = path.Join(target, rel)
		}
		return o.weigh(target, func(pattern, p string) bool { return matchPattern(folderSpelling(pattern), p) })
	})
}

// namesFolder keeps the first folder a match selects without selecting what is in it. A path
// filter written that way covers the folder, so it is an easy one to carry over.
func (o *watchedPattern) namesFolder(dir string) {
	if o.Hint != "" || !selects(o.Pattern, dir) || selects(o.Pattern, dir+"/file") {
		return
	}
	files := matchSpelling(o.Pattern) + "/**"
	if !strings.Contains(o.Pattern, "/") {
		files = "**/" + files
	}
	o.Hint = fmt.Sprintf("it names the folder %q, and a match selects files; write %q for what is in it", dir, files)
}

// selects is MatchSource with a match that cannot be parsed selecting nothing, as TranscodeIn
// reads it.
func selects(match, p string) bool {
	ok, err := MatchSource(match, p)
	return err == nil && ok
}

// weigh reports whether the pattern matches p, and keeps the first path it misses by nothing
// but upper and lower case: the usual reason a pattern matches nothing, and one an operator
// reading their own spelling back does not see.
func (o *watchedPattern) weigh(p string, matches func(pattern, p string) bool) bool {
	if matches(o.Pattern, p) {
		return true
	}
	if o.Hint == "" && matches(strings.ToLower(o.Pattern), strings.ToLower(p)) {
		o.Hint = fmt.Sprintf("%q differs from it only in upper and lower case, which count", p)
	}
	return false
}
