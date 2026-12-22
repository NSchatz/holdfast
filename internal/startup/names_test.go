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
		got := append(res.Storage.OtherNames(path), path)
		slices.Sort(got)
		if !reflect.DeepEqual(got, all) {
			t.Errorf("%s is known as\n%v, want\n%v", path, got, all)
		}
	}
}

// Links that lead back up, or into one another, make names without end.
func TestOtherNames_EndsWhereLinksLoop(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/tv/a.mkv")
	f.mkfile("/srv/media/x/b.mkv")
	f.symlink("/srv/media/tv/up", "/srv/media/tv")
	f.symlink("/srv/media/tv/x", "/srv/media/x")
	f.symlink("/srv/media/x/tv", "/srv/media/tv")
	res := Run(storageCheck(f))
	if got := res.Storage.OtherNames("/srv/media/tv/up/a.mkv"); !slices.Contains(got, "/srv/media/tv/a.mkv") || len(got) > 2*maxOtherNames {
		t.Errorf("%d names, want a bounded number with the plain one among them: %v", len(got), got)
	}
}

// Storage kept out by an exclude pattern, or that could not be listed, is processed under no name.
func TestOtherNames_NoneForAFolderTheWalkDidNotCover(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/a/film.mkv")
	f.bind("/srv/media/b", "/srv/media/a")
	c := storageCheck(f)
	c.Excluded = func(dir string) bool { return dir == "/srv/media/a" }
	if got := Run(c).Storage.OtherNames("/srv/media/b/film.mkv"); got != nil {
		t.Errorf("an excluded folder has the names %v", got)
	}
}
