package config

import (
	"path/filepath"
	"testing"
)

// The spellings of a folder an operator writes and a cleaned path never carries. Each one
// used to match nothing while `validate` listed it as in force.

// spelledFolders is one folder under /srv/media, written every way an operator writes it.
var spelledFolders = []string{
	"Home Videos",
	"Home Videos/",
	"./Home Videos",
	"./Home Videos/",
	"././Home Videos//",
	".//Home Videos",
	"/srv/media/Home Videos/",
	"/srv/media//Home Videos",
	"**/Home Videos/",
	"./**/Home Videos",
}

// TestPathFilters_AFolderIsProtectedHoweverItIsSpelled holds exclude_paths to the folder a
// pattern names: every spelling keeps out what is in it, at any depth, has the walk leave it
// unlisted, and reaches nothing beside it.
func TestPathFilters_AFolderIsProtectedHoweverItIsSpelled(t *testing.T) {
	for _, pattern := range spelledFolders {
		t.Run(pattern, func(t *testing.T) {
			c := Config{LibraryRoots: []string{"/srv/media"}, ExcludePaths: []string{pattern}}
			if err := c.Validate(); err != nil {
				t.Fatalf("Validate() = %v, want this spelling accepted", err)
			}
			root := c.RootProfiles()[0]
			for _, inside := range []string{"/srv/media/Home Videos/a.mkv", "/srv/media/Home Videos/trip/b.mkv"} {
				if root.Offers(inside) {
					t.Errorf("exclude_paths %q leaves %s to be replaced", pattern, inside)
				}
			}
			if !root.ExcludesDirectory("/srv/media/Home Videos") {
				t.Errorf("exclude_paths %q does not reach the folder it names", pattern)
			}
			for _, beside := range []string{"/srv/media/Home Videos 2/a.mkv", "/srv/media/a.mkv"} {
				if !root.Offers(beside) {
					t.Errorf("exclude_paths %q keeps out %s, which is not in the folder", pattern, beside)
				}
			}
		})
	}
}

// TestPathFilters_AnIncludedFolderIsOfferedHoweverItIsSpelled is the same reading on the
// other key: include_paths offers what is in the folder and nothing else.
func TestPathFilters_AnIncludedFolderIsOfferedHoweverItIsSpelled(t *testing.T) {
	for _, pattern := range spelledFolders {
		t.Run(pattern, func(t *testing.T) {
			c := Config{LibraryRoots: []string{"/srv/media"}, IncludePaths: []string{pattern}}
			root := c.RootProfiles()[0]
			for _, inside := range []string{"/srv/media/Home Videos/a.mkv", "/srv/media/Home Videos/trip/b.mkv"} {
				if !root.Offers(inside) {
					t.Errorf("include_paths %q does not offer %s", pattern, inside)
				}
			}
			for _, beside := range []string{"/srv/media/Home Videos 2/a.mkv", "/srv/media/a.mkv"} {
				if root.Offers(beside) {
					t.Errorf("include_paths %q offers %s, which is not in the folder", pattern, beside)
				}
			}
		})
	}
}

// TestFolderSpelling states the reading itself. A pattern that names no folder this way is
// returned as it was written: a wildcard, a class and an alternative keep their meaning.
func TestFolderSpelling(t *testing.T) {
	for _, tc := range []struct{ pattern, want string }{
		{"4K/", "4K"},
		{"4K//", "4K"},
		{"./4K", "4K"},
		{".//4K", "4K"}, // never the absolute /4K
		{"/srv//media/", "/srv/media"},
		{"./", "."}, // the root itself
		{".", "."},
		{"/", "/"},
		{"**/Extras", "**/Extras"},
		{"Extras/**", "Extras/**"},
		{".hidden/x", ".hidden/x"},
		{"../tv", "../tv"},
		{"{a,b}/[4k]?", "{a,b}/[4k]?"},
	} {
		if got := folderSpelling(tc.pattern); got != tc.want {
			t.Errorf("folderSpelling(%q) = %q, want %q", tc.pattern, got, tc.want)
		}
	}
}

// TestMatchSource_AFinalSlashSelectsWhatIsInTheFolder holds an encode profile's match to the
// same reading. A match selects FILES, so the folder it names is everything under it, and a
// queue priority written beside it follows.
func TestMatchSource_AFinalSlashSelectsWhatIsInTheFolder(t *testing.T) {
	for _, pattern := range []string{"**/4K/", "**/4K//", "/srv/media/4K/", "/srv//media/4K/", "./**/4K/"} {
		t.Run(pattern, func(t *testing.T) {
			priority := 7
			c := Config{LibraryRoots: []string{"/srv/media"},
				EncodeProfiles: []EncodeProfile{{Name: "careful", Match: pattern, Priority: &priority}}}
			if err := c.Validate(); err != nil {
				t.Fatalf("Validate() = %v, want this spelling accepted", err)
			}
			root := c.RootProfiles()[0]
			for path, want := range map[string]bool{
				"/srv/media/4K/film.mkv":     true,
				"/srv/media/4K/a/b/film.mkv": true,
				"/srv/media/HD/film.mkv":     false,
				"/srv/media/4K film.mkv":     false,
			} {
				if got := c.TranscodeIn(root.Profile, path).Profile == "careful"; got != want {
					t.Errorf("match %q decides %s = %v, want %v", pattern, path, got, want)
				}
				if got := c.PriorityOf(root, path, 0) == priority; got != want {
					t.Errorf("match %q gives %s its priority = %v, want %v", pattern, path, got, want)
				}
			}
		})
	}
	// "/" alone is every folder there is.
	if ok, err := MatchSource("/", filepath.Join("/srv", "x.mkv")); err != nil || !ok {
		t.Errorf(`MatchSource("/") = %v, %v, want every file`, ok, err)
	}
}
