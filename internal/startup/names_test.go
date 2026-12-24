package startup

import (
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"slices"
	"testing"
)

func TestOtherNames_AreEveryPathTheWalkMetAFolderBy(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/tv/Show/a.mkv")
	f.mkfile("/srv/media/films/b.mkv")
	f.symlink("/srv/media/a", "/srv/media/tv")
	f.symlink("/srv/media/zz", "/srv/media/tv")
	f.bind("/srv/media/bound", "/srv/media/tv/Show")
	c := storageCheck(f)
	res := Run(c)
	if !res.Start {
		t.Fatalf("the fixture did not start: %+v", res.Causes)
	}
	show := []string{"/srv/media/a/Show/a.mkv", "/srv/media/bound/a.mkv", "/srv/media/tv/Show/a.mkv", "/srv/media/zz/Show/a.mkv"}
	for path, all := range map[string][]string{
		show[0]: show, show[1]: show, show[2]: show, show[3]: show,
		// A folder made since the walk is found through the one above it.
		"/srv/media/tv/New/c.mkv": {"/srv/media/a/New/c.mkv", "/srv/media/tv/New/c.mkv", "/srv/media/zz/New/c.mkv"},
		"/srv/media/films/b.mkv":  {"/srv/media/films/b.mkv"},
		"/srv/media/tvs/b.mkv":    {"/srv/media/tvs/b.mkv"},
	} {
		got, whole := res.Storage.OtherNames(path)
		if !whole {
			t.Errorf("%s: names were cut off", path)
		}
		got = append(got, path)
		slices.Sort(got)
		if !reflect.DeepEqual(got, all) {
			t.Errorf("%s is known as\n%v, want\n%v", path, got, all)
		}
	}
}

// Links that lead back up, or into one another, could make names without end.
func TestOtherNames_EndsWhereLinksLoop(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/tv/a.mkv")
	f.mkfile("/srv/media/x/b.mkv")
	f.symlink("/srv/media/tv/up", "/srv/media/tv")
	f.symlink("/srv/media/tv/x", "/srv/media/x")
	f.symlink("/srv/media/x/tv", "/srv/media/tv")
	res := Run(storageCheck(f))
	if got, all := res.Storage.OtherNames("/srv/media/tv/up/a.mkv"); !all || !slices.Contains(got, "/srv/media/tv/a.mkv") || len(got) != 3 {
		t.Errorf("%d names, all = %v; want the three the walk met, the plain one among them: %v", len(got), all, got)
	}
}

// Storage kept out by an exclude pattern, or that could not be listed, is processed under no name.
func TestOtherNames_NoneForAFolderTheWalkDidNotCover(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/a/film.mkv")
	f.bind("/srv/media/b", "/srv/media/a")
	c := storageCheck(f)
	c.Excluded = func(dir string) bool { return dir == "/srv/media/a" }
	if got, _ := Run(c).Storage.OtherNames("/srv/media/b/film.mkv"); len(got) != 0 {
		t.Errorf("an excluded folder has the names %v", got)
	}
	// Met second, that folder is covered by its other name, and still not processed under this one.
	c.Excluded = func(dir string) bool { return dir == "/srv/media/b" }
	if got, _ := Run(c).Storage.OtherNames("/srv/media/a/film.mkv"); len(got) != 0 {
		t.Errorf("a film is also known by a name in an excluded folder: %v", got)
	}
	// Nor is what is beneath one: the walk sees that only through a link that leads there.
	f.symlink("/srv/media/link", "/srv/media/z/show")
	f.mkfile("/srv/media/z/show/film.mkv")
	c.Excluded = func(dir string) bool { return dir == "/srv/media/z" }
	if got, _ := Run(c).Storage.OtherNames("/srv/media/link/film.mkv"); len(got) != 0 {
		t.Errorf("a film is also known by a name beneath an excluded folder: %v", got)
	}

	f = newFS()
	f.mkfile("/srv/media/a/film.mkv").failRead("/srv/media/a", errors.New("input/output error"))
	f.bind("/srv/media/b", "/srv/media/a")
	if got, _ := Run(storageCheck(f)).Storage.OtherNames("/srv/media/b/film.mkv"); len(got) != 0 {
		t.Errorf("a folder that could not be listed has the names %v", got)
	}
}

// A link shows a folder whose own parent the walk could not list, so it never met that folder.
func TestOtherNames_IncludeTheFolderALinkLeadsTo(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/closed/show/a.mkv").failRead("/srv/media/closed", fs.ErrPermission)
	f.symlink("/srv/media/link", "/srv/media/closed/show")
	s := Run(storageCheck(f)).Storage
	if got, _ := s.OtherNames("/srv/media/closed/show/a.mkv"); !slices.Equal(got, []string{"/srv/media/link/a.mkv"}) {
		t.Errorf("the film is also known as %v, want the link it was walked under", got)
	}
}

// One name can begin with another, which is no folder of it.
func TestOtherNames_OneNameBeginsWithTheOther(t *testing.T) {
	const real, link = "/srv/media/tv/a.mkv", "/srv/media/tv-link/a.mkv"
	f := newFS().mkfile(real).symlink("/srv/media/tv-link", "/srv/media/tv")
	s := Run(storageCheck(f)).Storage
	for path, want := range map[string]string{real: link, link: real} {
		if got, _ := s.OtherNames(path); !slices.Equal(got, []string{want}) {
			t.Errorf("%s is also known as %v, want %s", path, got, want)
		}
	}
}

// 32 paths are followed, as docs/filesystem.md says, the one asked about among them. Past that the
// answer says that it is not whole.
func TestOtherNames_SayWhenThereAreTooManyToFollow(t *testing.T) {
	for links, whole := range map[int]bool{31: true, 32: false} {
		f := newFS().mkfile("/srv/media/tv/a.mkv")
		for i := range links {
			f.symlink(fmt.Sprintf("/srv/media/link%02d", i), "/srv/media/tv")
		}
		got, all := Run(storageCheck(f)).Storage.OtherNames("/srv/media/tv/a.mkv")
		if len(got) != links || all != whole {
			t.Errorf("%d links: %d other names, whole = %v, want %v", links, len(got), all, whole)
		}
	}
}

// A configured root can show storage that was already walked under another path.
func TestOtherNames_IncludeARootWalkedUnderAnotherPath(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/tv/a.mkv")
	f.bind("/srv/other", "/srv/media/tv")
	c := storageCheck(f)
	c.Roots = []string{"/srv/media", "/srv/other"}
	s := Run(c).Storage
	for path, want := range map[string]string{"/srv/other/a.mkv": "/srv/media/tv/a.mkv", "/srv/media/tv/a.mkv": "/srv/other/a.mkv"} {
		if got, _ := s.OtherNames(path); !slices.Equal(got, []string{want}) {
			t.Errorf("%s is also known as %v, want %s", path, got, want)
		}
	}
}

// So can an automount that was idle until the walk opened it.
func TestOtherNames_IncludeAnAutomountOfAWalkedFolder(t *testing.T) {
	const at = "/srv/media/z-auto"
	f := newFS().mkfile("/srv/media/films/a.mkv")
	f.idleAutomount(at, func() { delete(f.nodes, at); f.bind(at, "/srv/media/films") })
	if got, _ := startOf(f, nil, "/srv/media").Storage.OtherNames(at + "/a.mkv"); !slices.Equal(got, []string{"/srv/media/films/a.mkv"}) {
		t.Errorf("the automount's film is also known as %v, want the name it was walked under", got)
	}
}
