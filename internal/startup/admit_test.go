package startup

import (
	"io/fs"
	"strings"
	"testing"
)

// admitFixture is one start over /srv/media, whose layout a case then changes.
//
//	/srv/media/tv/show     plain folders
//	/srv/media/nas         an NFS mount with a declaration, holding films/
//	/srv/media/a-link      a link to /srv/media/real, so the walk covers it as a-link
//	/srv/media/skip        excluded
//	/srv/media/b-link      a link to /srv/media/hidden, which is excluded under that name
//	/srv/media/bound       a bind mount of /srv/spare, on the same filesystem
//	/srv/media/store       a declared NFS mount the walk covers as c-link, a link to it
//	/srv/media/d-link      a link to /srv/media/zfs/films, on another declared mount
//	/srv/media/u-copy      a bind mount of /srv/media/tv, accepted and not walked again
//	/srv/media/unlisted    a folder the walk could not list
func admitFixture(t *testing.T) (*fakeFS, *Storage) {
	t.Helper()
	f := newFS()
	f.mkdir("/srv/media/tv/show")
	f.mount("/srv/media/nas", "nfs4")
	f.mkdir("/srv/media/nas/films")
	f.mkdir("/srv/media/real/sub")
	f.symlink("/srv/media/a-link", "/srv/media/real")
	f.mkdir("/srv/media/skip")
	f.mkdir("/srv/media/hidden")
	f.symlink("/srv/media/b-link", "/srv/media/hidden")
	f.mkdir("/srv/spare")
	f.bind("/srv/media/bound", "/srv/spare")
	f.mount("/srv/media/store", "nfs4")
	f.mkdir("/srv/media/store/films")
	f.symlink("/srv/media/c-link", "/srv/media/store")
	f.mount("/srv/media/zfs", "nfs4")
	f.mkdir("/srv/media/zfs/films")
	f.symlink("/srv/media/d-link", "/srv/media/zfs/films")
	f.bind("/srv/media/u-copy", "/srv/media/tv")
	f.mkdir("/srv/media/unlisted").failRead("/srv/media/unlisted", fs.ErrPermission)
	f.mkdir("/outside/films")
	res := Run(Check{
		Roots:    []string{"/srv/media"},
		StateDir: "/var/lib/holdfast",
		Declarations: []string{"/srv/media/nas", "/srv/media/later", "/srv/media/store", "/srv/media/zfs",
			"/srv/media/d-link"},
		IsMediaFile: mediaByExt,
		Excluded:    func(dir string) bool { return dir == "/srv/media/skip" || dir == "/srv/media/hidden" },
		Platform:    f,
		Fresh:       func() Platform { return f },
	})
	if !res.Start {
		t.Fatalf("the fixture did not start: %+v", res.Causes)
	}
	for _, dir := range []string{"/srv/media/a-link/sub", "/srv/media/c-link/films", "/srv/media/d-link"} {
		if _, ok := res.Storage.Directory(dir); !ok {
			t.Fatalf("the fixture needs %s covered under the link's name: %v", dir, res.Coverage)
		}
	}
	return f, res.Storage
}

// remake deletes a directory and makes it again: the same filesystem, another inode.
func (f *fakeFS) remake(path string) {
	delete(f.nodes, path)
	f.mkdir(path)
}

func TestAdmit(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *fakeFS)
		dir    string
		// refusedAt is the path the refusal names, "" where the directory is admitted.
		refusedAt   string
		why         string // part of the detail
		declaration string
	}{
		"a covered folder nothing happened to": {dir: "/srv/media/tv/show"},
		"a covered folder on declared storage": {dir: "/srv/media/nas/films"},
		"the root itself":                      {dir: "/srv/media"},
		"a plain new folder": {
			change: func(f *fakeFS) { f.mkdir("/srv/media/tv/new/season") }, dir: "/srv/media/tv/new/season"},
		"a plain new folder on declared storage": {
			change: func(f *fakeFS) { f.mkdir("/srv/media/nas/films/new") }, dir: "/srv/media/nas/films/new"},
		"a covered folder deleted and made again": {
			change: func(f *fakeFS) { f.remake("/srv/media/tv/show") }, dir: "/srv/media/tv/show"},
		"a new folder with a deleted folder's inode": {
			change: func(f *fakeFS) {
				ino := f.nodes["/srv/media/tv/show"].ino
				delete(f.nodes, "/srv/media/tv/show")
				f.mkdir("/srv/media/other")
				f.nodes["/srv/media/other"].ino = ino
			}, dir: "/srv/media/other"},

		"a late undeclared mount": {
			change: func(f *fakeFS) { f.mount("/srv/media/late", "nfs4") }, dir: "/srv/media/late",
			refusedAt: "/srv/media/late", why: "non-local (nfs4)", declaration: "/srv/media/late"},
		"a folder deep inside a late undeclared mount": {
			change: func(f *fakeFS) { f.mount("/srv/media/tv/late", "nfs4"); f.mkdir("/srv/media/tv/late/a/b") },
			dir:    "/srv/media/tv/late/a/b", refusedAt: "/srv/media/tv/late", why: "non-local", declaration: "/srv/media/tv/late"},
		"a late mount of a type nobody can name": {
			change: func(f *fakeFS) { f.mount("/srv/media/late", "fuse.mystery") }, dir: "/srv/media/late",
			refusedAt: "/srv/media/late", why: "undetermined", declaration: "/srv/media/late"},
		"a late local mount": {
			change: func(f *fakeFS) { f.mount("/srv/media/late", "ext4") }, dir: "/srv/media/late"},
		"a late mount a declaration already covers": {
			change: func(f *fakeFS) { f.mount("/srv/media/later", "nfs4") }, dir: "/srv/media/later"},
		"a second mount inside a late declared one": {
			change: func(f *fakeFS) { f.mount("/srv/media/later", "nfs4"); f.mount("/srv/media/later/in", "cifs") },
			dir:    "/srv/media/later/in", refusedAt: "/srv/media/later/in", why: "non-local (cifs)", declaration: "/srv/media/later/in"},
		"a late mount that may not be inspected": {
			change: func(f *fakeFS) { f.mount("/srv/media/late", "ext4").failType("/srv/media/late", fs.ErrPermission) },
			dir:    "/srv/media/late", refusedAt: "/srv/media/late", why: "could not inspect"},

		"a covered folder that became an undeclared mount": {
			change: func(f *fakeFS) { f.mount("/srv/media/tv", "nfs4"); f.remake("/srv/media/tv/show") },
			dir:    "/srv/media/tv/show", refusedAt: "/srv/media/tv", why: "non-local (nfs4)", declaration: "/srv/media/tv"},
		"a covered folder that became a local mount": {
			change: func(f *fakeFS) { f.mount("/srv/media/tv/show", "ext4") }, dir: "/srv/media/tv/show",
			refusedAt: "/srv/media/tv/show", why: "no longer the storage"},
		"a covered folder another folder was bound over": {
			change: func(f *fakeFS) { f.mkdir("/srv/other"); f.bind("/srv/media/tv/show", "/srv/other") },
			dir:    "/srv/media/tv/show", refusedAt: "/srv/media/tv/show", why: "no longer the storage"},
		"a declared mount that went away": {
			change: func(f *fakeFS) { delete(f.table, "/srv/media/nas"); f.remake("/srv/media/nas") },
			dir:    "/srv/media/nas", refusedAt: "/srv/media/nas", why: "no longer the storage"},
		"a bind mount that went away": {
			change: func(f *fakeFS) {
				delete(f.table, "/srv/media/bound")
				delete(f.binds, "/srv/media/bound")
				f.mkdir("/srv/media/bound")
			},
			dir: "/srv/media/bound", refusedAt: "/srv/media/bound", why: "no longer the storage"},
		"a mount the start did not walk that went away": {
			change: func(f *fakeFS) {
				delete(f.table, "/srv/media/u-copy")
				delete(f.binds, "/srv/media/u-copy")
				f.mkdir("/srv/media/u-copy")
			},
			dir: "/srv/media/u-copy", refusedAt: "/srv/media/u-copy", why: "it was a mount point"},
		"a root that became an undeclared mount": {
			change: func(f *fakeFS) { f.mount("/srv/media", "nfs4"); f.remake("/srv/media/tv") },
			dir:    "/srv/media/tv", refusedAt: "/srv/media", why: "non-local (nfs4)", declaration: "/srv/media"},
		"a root made again": {
			change: func(f *fakeFS) { f.remake("/srv/media") }, dir: "/srv/media",
			refusedAt: "/srv/media", why: "no longer the storage"},

		"a folder the walk covered under a link's name": {dir: "/srv/media/real"},
		"a folder inside it":                            {dir: "/srv/media/real/sub"},
		"a new folder inside it": {
			change: func(f *fakeFS) { f.mkdir("/srv/media/real/new") }, dir: "/srv/media/real/new"},
		"a late bind mount of a covered folder": {
			change: func(f *fakeFS) { f.bind("/srv/media/copy", "/srv/media/tv") }, dir: "/srv/media/copy",
			refusedAt: "/srv/media/copy", why: "already walked under /srv/media/tv"},
		"a late link to a covered folder": {
			change: func(f *fakeFS) { f.symlink("/srv/media/copy", "/srv/media/tv") }, dir: "/srv/media/copy",
			refusedAt: "/srv/media/copy", why: "already walked under /srv/media/tv"},
		"a covered folder replaced by a link out of the library": {
			change: func(f *fakeFS) {
				delete(f.nodes, "/srv/media/tv/show")
				f.symlink("/srv/media/tv/show", "/outside/films")
			},
			dir: "/srv/media/tv/show", refusedAt: "/srv/media/tv/show", why: "beneath no configured library root"},

		"a declared mount covered under a link's name that went away, by its own name": {
			change: func(f *fakeFS) {
				delete(f.table, "/srv/media/store")
				f.remake("/srv/media/store")
				f.remake("/srv/media/store/films")
			},
			dir: "/srv/media/store", refusedAt: "/srv/media/store", why: "no longer the storage"},
		"a declared mount covered under a link's name that went away, by the link's": {
			change: func(f *fakeFS) {
				delete(f.table, "/srv/media/store")
				f.remake("/srv/media/store")
				f.remake("/srv/media/store/films")
			},
			dir: "/srv/media/c-link", refusedAt: "/srv/media/c-link", why: "no longer the storage"},
		"a folder inside that mount, by its own name": {
			change: func(f *fakeFS) {
				delete(f.table, "/srv/media/store")
				f.remake("/srv/media/store")
				f.remake("/srv/media/store/films")
			},
			dir: "/srv/media/store/films", refusedAt: "/srv/media/store", why: "no longer the storage"},
		"a folder inside that mount, by the link's": {
			change: func(f *fakeFS) {
				delete(f.table, "/srv/media/store")
				f.remake("/srv/media/store")
				f.remake("/srv/media/store/films")
			},
			dir: "/srv/media/c-link/films", refusedAt: "/srv/media/c-link", why: "no longer the storage"},
		"a linked folder that became a local mount, by its own name": {
			change: func(f *fakeFS) { f.mount("/srv/media/real", "ext4") },
			dir:    "/srv/media/real", refusedAt: "/srv/media/real", why: "no longer the storage"},
		"a linked folder that became a local mount, by the link's": {
			change: func(f *fakeFS) { f.mount("/srv/media/real", "ext4") },
			dir:    "/srv/media/a-link", refusedAt: "/srv/media/a-link", why: "no longer the storage"},
		"a linked folder another folder was bound over, by its own name": {
			change: func(f *fakeFS) { f.mkdir("/srv/other"); f.bind("/srv/media/real", "/srv/other") },
			dir:    "/srv/media/real", refusedAt: "/srv/media/real", why: "no longer the storage"},
		"a linked folder another folder was bound over, by the link's": {
			change: func(f *fakeFS) { f.mkdir("/srv/other"); f.bind("/srv/media/real", "/srv/other") },
			dir:    "/srv/media/a-link", refusedAt: "/srv/media/a-link", why: "no longer the storage"},
		"a folder inside a linked folder that became a local mount": {
			change: func(f *fakeFS) { f.mount("/srv/media/real/sub", "ext4") },
			dir:    "/srv/media/real/sub", refusedAt: "/srv/media/real/sub", why: "no longer the storage"},
		"a link to other storage replaced by a plain folder": {
			change: func(f *fakeFS) { f.remake("/srv/media/d-link") },
			dir:    "/srv/media/d-link", refusedAt: "/srv/media/d-link", why: "no longer the storage"},
		"a mount whose link was removed": {
			change: func(f *fakeFS) { delete(f.nodes, "/srv/media/c-link") }, dir: "/srv/media/store"},
		"a folder in a mount whose link was removed": {
			change: func(f *fakeFS) { delete(f.nodes, "/srv/media/c-link") }, dir: "/srv/media/store/films"},
		"a plain folder on another mount, reached by a link and made again": {
			change: func(f *fakeFS) { f.remake("/srv/media/zfs/films") }, dir: "/srv/media/zfs/films"},
		"a folder the start could not list": {
			dir: "/srv/media/unlisted", refusedAt: "/srv/media/unlisted", why: "the listing failed"},

		"an excluded folder": {dir: "/srv/media/skip", refusedAt: "/srv/media/skip", why: "exclude_paths"},
		"a folder excluded under its own name and covered under a link's": {
			dir: "/srv/media/hidden", refusedAt: "/srv/media/hidden", why: "exclude_paths"},
		"a late bind mount of an excluded folder": {
			change: func(f *fakeFS) { f.bind("/srv/media/copy", "/srv/media/skip") }, dir: "/srv/media/copy",
			refusedAt: "/srv/media/copy", why: "excludes"},
		"a folder that is gone": {
			dir: "/srv/media/nowhere", refusedAt: "/srv/media/nowhere", why: "could not be inspected"},
		"a folder that may not be looked at": {
			change: func(f *fakeFS) { f.mkdir("/srv/media/shut").failStat("/srv/media/shut", fs.ErrPermission) },
			dir:    "/srv/media/shut", refusedAt: "/srv/media/shut", why: "could not inspect"},
		"a path beneath no root": {
			dir: "/outside/films", refusedAt: "/outside/films", why: "beneath no configured library root"},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := admitFixture(t)
			if tc.change != nil {
				tc.change(f)
			}
			got, refused := s.Admit(tc.dir)
			if tc.refusedAt == "" {
				if refused != nil {
					t.Fatalf("refused: %v", refused)
				}
				if want, err := f.Inspect(tc.dir); err != nil || got != want {
					t.Errorf("Admit returned %+v, want what the directory is: %+v (%v)", got, want, err)
				}
				return
			}
			if refused == nil {
				t.Fatal("admitted")
			}
			if refused.Path != tc.refusedAt || !strings.Contains(refused.Detail, tc.why) || refused.Declaration != tc.declaration {
				t.Errorf("refusal = %+v, want %s refused for %q with the declaration %q", refused, tc.refusedAt, tc.why, tc.declaration)
			}
			if refused.Next == "" {
				t.Error("the refusal does not say what to do next")
			}
		})
	}
}

// A declaration the refusal names is one a restart over the same layout accepts, and it is
// the whole of what was missing.
func TestAdmit_TheDeclarationItNamesIsTheOneAStartAccepts(t *testing.T) {
	f, s := admitFixture(t)
	f.mount("/srv/media/late", "nfs4")
	_, refused := s.Admit("/srv/media/late")
	if refused == nil {
		t.Fatal("admitted")
	}
	c := s.check
	if Run(c).Start {
		t.Fatal("a start without the declaration was not refused: Admit is stricter than the start it repeats")
	}
	c.Declarations = append(append([]string{}, c.Declarations...), refused.Declaration)
	res := Run(c)
	if !res.Start {
		t.Fatalf("a start with the declaration was refused: %+v", res.Causes)
	}
	if _, again := res.Storage.Admit("/srv/media/late"); again != nil {
		t.Fatalf("still refused after that start: %v", again)
	}
}

// Every question looks at the host afresh. A view kept from the start would answer from the
// mount table it cached then, which lists no later mount.
func TestAdmit_TakesAFreshViewEachTime(t *testing.T) {
	f := newFS()
	f.mkdir("/srv/media")
	views := 0
	c := storageCheck(f)
	c.Declarations = nil
	c.Fresh = func() Platform { views++; return f }
	s := Run(c).Storage
	if views != 0 {
		t.Fatalf("the start took %d views through Fresh, want none", views)
	}
	for want := 1; want <= 3; want++ {
		if _, refused := s.Admit("/srv/media"); refused != nil {
			t.Fatal(refused)
		}
		if views != want {
			t.Fatalf("%d views after %d questions", views, want)
		}
	}

	c.Fresh = nil
	if _, refused := Run(c).Storage.Admit("/srv/media"); refused == nil {
		t.Fatal("a check with no fresh view admitted a path")
	}
}

// A root the start declined is one another path already led to. A restart declines it again,
// so the refusal names the path to submit by, and that path is admitted.
func TestAdmit_ADeclinedRootNamesThePathItWasWalkedUnder(t *testing.T) {
	f := newFS()
	f.mkdir("/media/tv/show")
	f.bind("/tv", "/media/tv")
	s := Run(Check{Roots: []string{"/media", "/tv"}, StateDir: "/var/lib/holdfast", IsMediaFile: mediaByExt,
		Platform: f, Fresh: func() Platform { return f }}).Storage
	_, refused := s.Admit("/tv/show")
	if refused == nil {
		t.Fatal("admitted: the fixture needs the root declined")
	}
	if refused.Path != "/tv" || !strings.Contains(refused.Next, "under /media/tv") || strings.Contains(refused.Next, "restart") {
		t.Errorf("refusal = %+v, want /tv refused and the file sent to /media/tv, with no restart", refused)
	}
	if _, refused := s.Admit("/media/tv/show"); refused != nil {
		t.Errorf("the path it names is refused: %v", refused)
	}
}
