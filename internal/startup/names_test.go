package startup

import (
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
