package config

import (
	"strings"
	"testing"
)

// matchesOnly is a configuration over /srv/media whose one encode profile carries match.
func matchesOnly(match string) *Config {
	return &Config{LibraryRoots: []string{"/srv/media"}, EncodeProfiles: []EncodeProfile{{Name: "p", Match: match}}}
}

// TestUnreachableMatches_NamesAMatchNoFileCanHave holds `validate` to saying what a match that
// selects nothing leaves unsaid. Every pattern named here is checked against the matcher
// itself: no path under the root has it, and the spelling the report gives instead has one.
func TestUnreachableMatches_NamesAMatchNoFileCanHave(t *testing.T) {
	paths := []string{
		"/srv/media/film.mkv", "/srv/media/4K/film.mkv", "/srv/media/a/4K/film.mkv",
		"/srv/media/a/b/4K/c/film.mkv", "/srv/media/films/film.mkv",
	}
	for _, tc := range []struct{ match, instead string }{
		{"4K/**", "**/4K/**"},
		{"./4K/**", "**/4K/**"},
		{"4K/", "**/4K/**"},
		{"./*.mkv", "**/*.mkv"},
		{"./", "**/**"},
		{"*/4K/**", "**/*/4K/**"}, // it can only be /4K
		{"/srv/elsewhere/**", ""},
		{"/srv/media-2/**", ""},
		{"/srv/media", ""}, // the root itself, and no file in it
		{"/srv", ""},
	} {
		t.Run(tc.match, func(t *testing.T) {
			c := matchesOnly(tc.match)
			if err := c.Validate(); err != nil {
				t.Fatalf("Validate() = %v: a match that selects nothing is reported, never refused", err)
			}
			got := c.UnreachableMatches()
			if len(got) != 1 || got[0].Key != "encode_profiles[0] (p) match" || got[0].Pattern != tc.match ||
				len(got[0].Roots) != 1 || got[0].Roots[0] != "/srv/media" {
				t.Fatalf("UnreachableMatches() = %+v, want this one named with its root", got)
			}
			for _, p := range paths {
				if selects(tc.match, p) {
					t.Errorf("match %q selects %s, so it is not one that selects nothing", tc.match, p)
				}
			}
			if tc.instead == "" {
				if strings.Contains(got[0].Hint, "write") {
					t.Errorf("a match that begins with / has no other spelling, yet the hint gives one: %s", got[0].Hint)
				}
				return
			}
			if !strings.Contains(got[0].Hint, `write "`+tc.instead+`"`) {
				t.Errorf("the hint does not give %q: %s", tc.instead, got[0].Hint)
			}
			if len(matchesOnly(tc.instead).UnreachableMatches()) != 0 {
				t.Errorf("the spelling given instead, %q, selects nothing either", tc.instead)
			}
		})
	}

	// And one a file can have is never named: a report about a working profile teaches an
	// operator to ignore it.
	for _, match := range []string{"", "*.mkv", "film.mkv", "**/4K/**", "**/4K/", "**/*.mkv", "**", "/**",
		"/srv/media/**", "/srv/media/", "/srv/**", "/srv/*/films/*.mkv", "/srv/media/films/*.mkv", "/*/media/4K/**",
		"/srv/**/4K/**", "./**/4K/**"} {
		if got := matchesOnly(match).UnreachableMatches(); len(got) != 0 {
			t.Errorf("match %q is named as selecting nothing: %+v", match, got)
		}
	}

	// One root is enough, and a library at the top of the filesystem is a root like another.
	c := matchesOnly("/srv/tv/**")
	c.LibraryRoots = []string{"/srv/media", "/srv/tv"}
	if got := c.UnreachableMatches(); len(got) != 0 {
		t.Errorf("a match for the second root is named: %+v", got)
	}
	if !matchCanReach("/films/**", "/") || matchCanReach("films/**", "/") {
		t.Error("a library root of / is read wrongly")
	}
}

// unmatchedKeys is what a watch names, as "key pattern" lines.
func unmatchedKeys(w *PatternWatch) string {
	var out []string
	for _, u := range w.Unmatched() {
		out = append(out, u.Key+" "+u.Pattern)
	}
	return strings.Join(out, "\n")
}

// TestPatternWatch_NamesThePatternsNothingMatched is the whole report over one small library:
// a pattern is dropped by the first folder or source it matches, under a root it applies to,
// and what is left is named in the order the configuration carries it.
func TestPatternWatch_NamesThePatternsNothingMatched(t *testing.T) {
	media := Root{Path: "/srv/media", Clean: "/srv/media", Filters: PathFilters{
		Exclude: []string{"**/Extras", "**/extras", "Samples/", "**/*.sample.mkv", "/srv/media/import", "/srv/tv/old"},
		Include: []string{"Films", "Shows"},
	}}
	tv := Root{Path: "/srv/tv", Clean: "/srv/tv", Filters: PathFilters{Exclude: []string{"**/Extras", "old"}}}
	c := &Config{Roots: []Root{media, tv}, EncodeProfiles: []EncodeProfile{
		{Name: "folder", Match: "**/4K"},    // matches the folder, which is no file
		{Name: "out", Match: "**/Extras/*"}, // matches only what a filter keeps out
		{Name: "used", Match: "**/4K/"},
		{Name: "relative", Match: "4K/**"},
		{Name: "all"},
	}}
	w := c.WatchPatterns()
	if got := len(w.Unmatched()); got != 14 { // 6 + 2 + 1 the first root does not have + 5
		t.Fatalf("a watch told of nothing names %d patterns, want all 14 of them", got)
	}

	for _, dir := range []string{"/srv/media", "/srv/media/Films", "/srv/media/Films/Extras", "/srv/media/Films/4K",
		"/srv/tv", "/srv/tv/old", "/srv/elsewhere/Samples"} {
		w.Folder(dir)
	}
	for _, file := range []string{"/srv/media/Films/a.sample.mkv", "/srv/media/Films/4K/b.mkv",
		"/srv/media/Films/Extras/c.mkv", "/srv/tv/d.mkv"} {
		w.Source(file)
	}
	want := strings.Join([]string{
		"exclude_paths **/extras",
		"exclude_paths Samples/",
		"exclude_paths /srv/media/import",
		"exclude_paths /srv/tv/old", // it names a folder of the other root, whose filters are its own
		"include_paths Shows",
		"encode_profiles[0] (folder) match **/4K",
		"encode_profiles[1] (out) match **/Extras/*",
		"encode_profiles[3] (relative) match 4K/**",
	}, "\n")
	if got := unmatchedKeys(w); got != want {
		t.Errorf("the watch names\n%s\nwant\n%s", got, want)
	}

	// A pattern that finds its folder after all is dropped too, whichever way it is anchored.
	w.Folder("/srv/media/Samples")
	w.Folder("/srv/media/import")
	w.Folder("/srv/media/Shows")
	if got := unmatchedKeys(w); strings.Contains(got, "Samples") || strings.Contains(got, "import") || strings.Contains(got, "Shows") {
		t.Errorf("a pattern is still named after its folder was met:\n%s", got)
	}
}

// TestPatternWatch_AnInheritedPatternNeedsOneRoot holds a top-level pattern to one report for
// all the roots that inherit it: it is working if it matched under any of them.
func TestPatternWatch_AnInheritedPatternNeedsOneRoot(t *testing.T) {
	c := &Config{LibraryRoots: []string{"/srv/media", "/srv/tv"}, ExcludePaths: []string{"**/Extras", "**/Trailers"}}
	w := c.WatchPatterns()
	w.Folder("/srv/tv/a/Extras")
	got := w.Unmatched()
	if len(got) != 1 || got[0].Pattern != "**/Trailers" {
		t.Fatalf("Unmatched() = %+v, want **/Trailers alone, once", got)
	}
	if strings.Join(got[0].Roots, " ") != "/srv/media /srv/tv" {
		t.Errorf("it is named for %v, want both roots", got[0].Roots)
	}
}

// TestPatternWatch_APatternNamingTheRootMatchesIt keeps the root a folder like another: the
// filters weigh a pattern against it, so the watch does.
func TestPatternWatch_APatternNamingTheRootMatchesIt(t *testing.T) {
	c := &Config{LibraryRoots: []string{"/srv/media"}, ExcludePaths: []string{"/srv/media/", "./"}}
	w := c.WatchPatterns()
	w.Folder("/srv/media")
	if got := w.Unmatched(); len(got) != 0 {
		t.Errorf("a pattern naming the root is named as matching nothing: %+v", got)
	}
}

// TestPatternWatch_SaysWhereOnlyTheCaseDiffers is the usual reason, said: the first folder or
// file the pattern would have matched if upper and lower case were one. Where nothing is
// close, or the reason is known already, it is not guessed at.
func TestPatternWatch_SaysWhereOnlyTheCaseDiffers(t *testing.T) {
	c := &Config{LibraryRoots: []string{"/srv/media"},
		ExcludePaths:   []string{"**/extras", "/srv/media/FILMS", "**/Trailers"},
		EncodeProfiles: []EncodeProfile{{Name: "4k", Match: "**/4k/**"}, {Name: "relative", Match: "4K/**"}}}
	w := c.WatchPatterns()
	for _, dir := range []string{"/srv/media", "/srv/media/Films", "/srv/media/Films/Extras", "/srv/media/Shows/Extras"} {
		w.Folder(dir)
	}
	w.Source("/srv/media/Films/4K/b.mkv")
	hints := map[string]string{}
	for _, u := range w.Unmatched() {
		hints[u.Pattern] = u.Hint
	}
	for pattern, want := range map[string]string{
		"**/extras":        `"Films/Extras" differs from it only in upper and lower case, which count`,
		"/srv/media/FILMS": `"/srv/media/Films" differs from it only in upper and lower case, which count`,
		"**/4k/**":         `"/srv/media/Films/4K/b.mkv" differs from it only in upper and lower case, which count`,
		"**/Trailers":      "",
	} {
		if got, named := hints[pattern]; !named || got != want {
			t.Errorf("the hint for %q is %q (named %v), want %q", pattern, got, named, want)
		}
	}
	if !strings.Contains(hints["4K/**"], `write "**/4K/**"`) {
		t.Errorf("a match that can select nothing lost its spelling: %q", hints["4K/**"])
	}
}

// TestPatternWatch_SaysWhereAMatchNamesOnlyTheFolder is the other usual reason: `**/4K` covers
// the folder as an exclude_paths pattern and selects no file as a match. A match that does
// select what is in the folder gets no such hint where the folder is empty.
func TestPatternWatch_SaysWhereAMatchNamesOnlyTheFolder(t *testing.T) {
	for _, tc := range []struct{ match, instead string }{
		{"**/4K", "**/4K/**"},
		{"4K", "**/4K/**"},
		{"/srv/media//Films/4K", "/srv/media/Films/4K/**"},
		{"**/4K/", ""},
		{"**/4K/**", ""},
		{"**/*", ""},
		{"*", ""},
		{"", ""},
		{"**/HD", ""},
	} {
		w := matchesOnly(tc.match).WatchPatterns()
		w.Folder("/srv/media/Films/4K")
		w.Folder("/srv/media/Films/4K/4K")
		got := w.Unmatched()
		if len(got) != 1 {
			t.Fatalf("match %q was dropped by a folder, which is no file", tc.match)
		}
		want := ""
		if tc.instead != "" {
			want = `it names the folder "/srv/media/Films/4K", and a match selects files; write "` +
				tc.instead + `" for what is in it`
			w = matchesOnly(tc.instead).WatchPatterns()
			w.Source("/srv/media/Films/4K/film.mkv")
			if left := w.Unmatched(); len(left) != 0 {
				t.Errorf("the spelling given instead, %q, does not select what is in the folder", tc.instead)
			}
		}
		if got[0].Hint != want {
			t.Errorf("the hint for match %q is %q, want %q", tc.match, got[0].Hint, want)
		}
	}
}
