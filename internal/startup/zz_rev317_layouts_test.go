package startup

import (
	"fmt"
	"slices"
	"testing"
)

func TestRev317Layouts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(f *fakeFS, c *Check)
		ask   []string
	}{
		{"two links of different depth", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/m/n/f.mkv")
			f.symlink("/srv/media/a1", "/srv/media/m/n")
			f.symlink("/srv/media/z2", "/srv/media/m")
		}, []string{"/srv/media/m/n/f.mkv", "/srv/media/a1/f.mkv", "/srv/media/z2/n/f.mkv"}},
		{"a link inside a linked folder", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/films/f.mkv")
			f.symlink("/srv/media/tv/more", "/srv/media/films")
			f.symlink("/srv/media/a", "/srv/media/tv")
		}, []string{"/srv/media/films/f.mkv", "/srv/media/a/more/f.mkv", "/srv/media/tv/more/f.mkv"}},
		{"a root that is a link", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/data/tv/f.mkv")
			f.symlink("/srv/lib", "/srv/data")
			f.symlink("/srv/data/x", "/srv/data/tv")
			c.Roots = []string{"/srv/lib"}
		}, []string{"/srv/lib/tv/f.mkv", "/srv/lib/x/f.mkv", "/srv/data/tv/f.mkv"}},
		{"a root that is a link into another root, first", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/lib", "/srv/media/tv")
			c.Roots = []string{"/srv/lib", "/srv/media"}
		}, []string{"/srv/lib/f.mkv", "/srv/media/tv/f.mkv"}},
		{"a root that is a link into another root, second", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/lib", "/srv/media/tv")
			c.Roots = []string{"/srv/media", "/srv/lib"}
		}, []string{"/srv/lib/f.mkv", "/srv/media/tv/f.mkv"}},
		{"nested roots, the inner first", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/media/tv/x", "/srv/media/tv")
			c.Roots = []string{"/srv/media/tv", "/srv/media"}
		}, []string{"/srv/media/tv/f.mkv", "/srv/media/tv/x/f.mkv"}},
		{"a bind mount of the root inside itself", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.bind("/srv/media/loop", "/srv/media")
		}, []string{"/srv/media/tv/f.mkv", "/srv/media/loop/tv/f.mkv", "/srv/media/loop/loop/tv/f.mkv"}},
		{"a bind mount of the root inside itself, met first", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/sub/f.mkv")
			f.bind("/srv/media/tv/a", "/srv/media/tv")
			f.symlink("/srv/media/l", "/srv/media/tv/sub")
		}, []string{"/srv/media/tv/sub/f.mkv", "/srv/media/tv/a/sub/f.mkv", "/srv/media/l/f.mkv"}},
		{"links that loop through two folders", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/z/b/f.mkv")
			f.symlink("/srv/media/a", "/srv/media/z/b")
			f.symlink("/srv/media/z/b/up", "/srv/media/z")
		}, []string{"/srv/media/a/f.mkv", "/srv/media/z/b/f.mkv", "/srv/media/a/up/b/f.mkv"}},
		{"links that loop through two folders, without the short one", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/z/b/f.mkv")
			f.mkfile("/srv/media/z/g.mkv")
			f.symlink("/srv/media/z/b/up", "/srv/media/z")
			f.symlink("/srv/media/z/c", "/srv/media/z/b")
		}, []string{"/srv/media/z/b/f.mkv", "/srv/media/z/c/f.mkv", "/srv/media/z/b/up/b/f.mkv", "/srv/media/z/g.mkv"}},
		{"two folders that link to each other", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/x/f.mkv")
			f.mkfile("/srv/media/y/g.mkv")
			f.symlink("/srv/media/x/y", "/srv/media/y")
			f.symlink("/srv/media/y/x", "/srv/media/x")
		}, []string{"/srv/media/x/f.mkv", "/srv/media/y/g.mkv"}},
		{"a link out of the library and back in", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/media/out", "/srv/ext")
			f.symlink("/srv/ext/back", "/srv/media/tv")
		}, []string{"/srv/media/tv/f.mkv", "/srv/media/out/back/f.mkv"}},
		{"an excluded folder with a link to it", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/media/a", "/srv/media/tv")
			c.Excluded = func(d string) bool { return d == "/srv/media/tv" }
		}, []string{"/srv/media/a/f.mkv", "/srv/media/tv/f.mkv"}},
		{"an excluded link to a folder", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/media/zz", "/srv/media/tv")
			c.Excluded = func(d string) bool { return d == "/srv/media/zz" }
		}, []string{"/srv/media/tv/f.mkv", "/srv/media/zz/f.mkv"}},
		{"an excluded bind mount of a folder", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.bind("/srv/media/zz", "/srv/media/tv")
			c.Excluded = func(d string) bool { return d == "/srv/media/zz" }
		}, []string{"/srv/media/tv/f.mkv", "/srv/media/zz/f.mkv"}},
		{"names that differ only in case", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/media/TV", "/srv/media/tv")
		}, []string{"/srv/media/tv/f.mkv", "/srv/media/TV/f.mkv", "/srv/media/tv/F.mkv"}},
		{"one filesystem mounted twice", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/films/f.mkv")
			f.remount("/srv/media/tv", "/srv/media/films", "dev99")
		}, []string{"/srv/media/films/f.mkv", "/srv/media/tv/f.mkv"}},
		{"a folder met by a mount within a mount", func(f *fakeFS, c *Check) {
			f.mount("/srv/media/disk", "ext4")
			f.mkfile("/srv/media/disk/films/f.mkv")
			f.bind("/srv/media/a", "/srv/media/disk/films")
			f.bind("/srv/media/zz", "/srv/media/disk")
		}, []string{"/srv/media/a/f.mkv", "/srv/media/disk/films/f.mkv", "/srv/media/zz/films/f.mkv"}},
		{"a file of a folder made since the walk", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			f.symlink("/srv/media/a", "/srv/media/tv")
		}, []string{"/srv/media/a/New/Season 1/x.mkv"}},
		{"forty links to one folder", func(f *fakeFS, c *Check) {
			f.mkfile("/srv/media/tv/f.mkv")
			for i := range 40 {
				f.symlink(fmt.Sprintf("/srv/media/l%02d", i), "/srv/media/tv")
			}
		}, []string{"/srv/media/tv/f.mkv"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFS()
			c := storageCheck(f)
			tc.build(f, &c)
			res := Run(c)
			if !res.Start {
				t.Fatalf("did not start: %+v", res.Causes)
			}
			t.Logf("covered %v", res.Coverage)
			t.Logf("mounts  %v", res.Mounts)
			t.Logf("not     %v", res.Uncovered)
			for _, p := range tc.ask {
				got, all := res.Storage.OtherNames(p)
				slices.Sort(got)
				if len(got) > 12 {
					t.Logf("%s: %d names, all = %v; the first %q", p, len(got), all, got[:8])
					continue
				}
				t.Logf("%s: all = %v %q", p, all, got)
			}
		})
	}
}
