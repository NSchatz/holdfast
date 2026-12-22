package engine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/health"
)

// TestHealthSources_OffersExactlyWhatAScanOffers: the health sweep's enumeration is the
// scan's, under both enumeration branches - the path filters apply, and with no filter
// every source is offered - and it stops when its consumer does. A sweep that read a set
// of its own would report on files the pipeline never sees and miss ones it does.
func TestHealthSources_OffersExactlyWhatAScanOffers(t *testing.T) {
	root, coverage := pathFilterFixture(t)
	for _, tc := range []struct {
		name    string
		exclude []string
	}{
		{"no filter", nil},
		{"an exclude pattern", []string{"movies/4k/**"}},
	} {
		for _, branch := range []struct {
			name     string
			coverage []string
		}{
			{"walking the library roots directly", nil},
			{"bounded by the startup walk", coverage},
		} {
			t.Run(tc.name+", "+branch.name, func(t *testing.T) {
				e := pathFilterEngine(t, root, branch.coverage, tc.exclude, nil)
				want := offeredRel(t, e, root)
				var got []string
				e.HealthSources(func() bool { return false }, func(p string) bool {
					rel, err := filepath.Rel(root, p)
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, filepath.ToSlash(rel))
					return true
				})
				sort.Strings(got)
				if !equalStrings(got, want) || len(want) == 0 {
					t.Fatalf("the sweep was offered %v, a scan %v", got, want)
				}
				if tc.exclude != nil && len(got) != len(everyFileInTheFixture)-1 {
					t.Fatalf("the exclude pattern kept %d file(s) out, want 1: %v", len(everyFileInTheFixture)-len(got), got)
				}

				var once []string
				e.HealthSources(func() bool { return false }, func(p string) bool {
					once = append(once, p)
					return false
				})
				if len(once) != 1 {
					t.Errorf("a consumer that refused the first file was offered %d", len(once))
				}
				var none []string
				e.HealthSources(func() bool { return true }, func(p string) bool {
					none = append(none, p)
					return true
				})
				if len(none) != 0 {
					t.Errorf("a stopped sweep was offered %v", none)
				}
			})
		}
	}
}

// sweep reads the library once and returns what it was offered, by name, and where storage was
// away. on is called with each file as it is offered.
func (f *storageFixture) sweep(on func(path string)) (offered, away []string) {
	offered, missed := f.sweepAll(on)
	return offered, missed.Away
}

func (f *storageFixture) sweepAll(on func(path string)) (offered []string, missed health.Missed) {
	missed = f.eng.HealthSources(func() bool { return false }, func(p string) bool {
		offered = append(offered, filepath.Base(p))
		if on != nil {
			on(p)
		}
		return true
	})
	return offered, missed
}

// healthLibrary is a library with one source in each of an ordinary folder, a nested mount, a
// folder on that mount and a second ordinary folder, which a sweep reads in that order.
func healthLibrary(t *testing.T) *storageFixture {
	return newStorageFixture(t, 1, func(f *storageFixture, _ *config.Config) {
		for _, p := range []string{"films/a.mkv", "nas/b.mkv", "nas/show/c.mkv", "tv/d.mkv"} {
			mustWrite(t, filepath.Join(f.root, p))
		}
	})
}

// A sweep is told where storage was away while it listed: that is what keeps it from
// replacing the last full results. What is there is offered all the same.
func TestStorage_AHealthSweepIsToldWhereStorageWasAway(t *testing.T) {
	library := healthLibrary
	all := []string{"a.mkv", "b.mkv", "c.mkv", "d.mkv"}
	check := func(t *testing.T, when string, offered, away, wantOffered, wantAway []string) {
		t.Helper()
		if !slices.Equal(offered, wantOffered) || !slices.Equal(away, wantAway) {
			t.Errorf("%s: offered %v with %v away, want %v with %v", when, offered, away, wantOffered, wantAway)
		}
	}

	t.Run("a mount goes away and comes back", func(t *testing.T) {
		f := library(t)
		offered, away := f.sweep(nil)
		check(t, "before", offered, away, all, nil)
		mount := f.unmount(t, f.nas)
		offered, away = f.sweep(nil)
		check(t, "while it is away", offered, away, []string{"a.mkv", "d.mkv"}, []string{f.nas})
		mount()
		offered, away = f.sweep(nil)
		check(t, "after", offered, away, all, nil)
	})
	t.Run("away only while its own folders are listed", func(t *testing.T) {
		f := library(t)
		var mount func()
		offered, away := f.sweep(func(p string) {
			switch filepath.Base(p) {
			case "a.mkv":
				mount = f.unmount(t, f.nas)
			case "d.mkv":
				mount()
			}
		})
		check(t, "one sweep", offered, away, []string{"a.mkv", "d.mkv"}, []string{f.nas})
	})
	t.Run("away for one folder whose listing fails", func(t *testing.T) {
		f := library(t)
		var mount func()
		offered, away := f.sweep(func(p string) {
			switch filepath.Base(p) {
			case "b.mkv":
				mount = f.unmount(t, f.nas)
			case "d.mkv":
				mount()
			}
		})
		check(t, "one sweep", offered, away, []string{"a.mkv", "b.mkv", "d.mkv"}, []string{f.nas})
	})
	t.Run("a mount that has left the coverage", func(t *testing.T) {
		f := library(t)
		f.unmount(t, f.nas)
		f.eng.SetCoverage([]string{f.root, f.dir, filepath.Join(f.root, "tv")}, nil)
		offered, away := f.sweep(nil)
		check(t, "while it is away", offered, away, []string{"a.mkv", "d.mkv"}, []string{f.nas})
	})
	t.Run("back after another library was in its place", func(t *testing.T) {
		f := library(t)
		mount := f.unmount(t, f.nas)
		stray := filepath.Join(f.nas, "another-library.dat")
		mustWrite(t, stray)
		f.sweep(nil)
		mustRemove(t, stray)
		mount()
		offered, away := f.sweep(nil)
		check(t, "after", offered, away, all, []string{f.nas})
	})
	t.Run("an ordinary folder deleted", func(t *testing.T) {
		f := library(t)
		if err := os.RemoveAll(f.dir); err != nil {
			t.Fatal(err)
		}
		offered, away := f.sweep(nil)
		check(t, "after", offered, away, []string{"b.mkv", "c.mkv", "d.mkv"}, nil)
	})
	t.Run("a root that is missing, with no startup walk", func(t *testing.T) {
		root, _ := pathFilterFixture(t)
		e := pathFilterEngine(t, root, nil, nil, nil)
		none := func(string) bool { return true }
		if away := e.HealthSources(func() bool { return false }, none).Away; away != nil {
			t.Fatalf("%v away before anything moved", away)
		}
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		if away := e.HealthSources(func() bool { return false }, none).Away; !slices.Equal(away, []string{root}) {
			t.Errorf("%v away, want %s", away, root)
		}
	})
}

// A folder the run does not read is not storage that is away: a sweep that waited for one
// would never finish.
func TestStorage_AFolderARunDoesNotReadIsNotAwayForTheHealthSweep(t *testing.T) {
	f := newStorageFixture(t, 1, func(_ *storageFixture, c *config.Config) { c.ExcludePaths = []string{"films/**"} })
	if _, why := f.eng.storage.check(f.dir); why != storageUncovered {
		t.Fatalf("the guard says %q of an excluded folder, want %q: this case is about nothing", why, storageUncovered)
	}
	if at, why := f.eng.StorageAway(f.dir); at != "" || why != "" {
		t.Errorf("an excluded folder is away at %q: %s", at, why)
	}
}

// A folder that cannot be listed on storage that is there does not hold the sweep, and is not
// passed over in silence either: the sweep says it did not read it.
func TestStorage_AFolderThatCannotBeListedIsUnreadAndNotAway(t *testing.T) {
	failing := func(f *storageFixture, times int) {
		f.eng.readDirFn = func(dir string) ([]os.DirEntry, error) {
			if dir == f.dir && times != 0 {
				times--
				return nil, errors.New("input/output error")
			}
			return os.ReadDir(dir)
		}
	}
	t.Run("once", func(t *testing.T) {
		f := healthLibrary(t)
		failing(f, 1)
		offered, missed := f.sweepAll(nil)
		if len(offered) != 4 || len(missed.Unread.Dirs) != 0 || missed.Away != nil {
			t.Errorf("offered %v, missed %+v; want all 4, from a second try", offered, missed)
		}
	})
	t.Run("every time", func(t *testing.T) {
		f := healthLibrary(t)
		failing(f, -1)
		offered, missed := f.sweepAll(nil)
		if len(offered) != 3 || missed.Away != nil {
			t.Errorf("offered %v with %v away, want the 3 elsewhere and nothing away", offered, missed.Away)
		}
		if missed.Unread.Dirs[f.dir] != "input/output error" || len(missed.Unread.Dirs) != 1 {
			t.Errorf("unread %v, want %s and why", missed.Unread.Dirs, f.dir)
		}
	})
	t.Run("with no startup walk", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: a mode-000 directory still opens")
		}
		root, _ := pathFilterFixture(t)
		e, dir := pathFilterEngine(t, root, nil, nil, nil), filepath.Join(root, "movies")
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		missed := e.HealthSources(func() bool { return false }, func(string) bool { return true })
		if missed.Away != nil || missed.Unread.Dirs[dir] == "" {
			t.Errorf("missed %+v, want %s unread and nothing away", missed, dir)
		}
	})
	t.Run("nobody may read it or what is in it", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: a mode-000 directory still opens")
		}
		f := newStorageFixture(t, 1, func(f *storageFixture, _ *config.Config) {
			mustWrite(t, filepath.Join(f.dir, "sub", "deep", "a.mkv"))
		})
		if err := os.Chmod(f.dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.dir, 0o755) })
		_, missed := f.sweepAll(nil)
		if missed.Away != nil || missed.Unread.Dirs[f.dir] == "" {
			t.Errorf("missed %+v, want %s unread and nothing away: a sweep would wait for ever", missed, f.dir)
		}
	})
}

// Which folders with earlier results a sweep did not read, and which are no loss.
func TestStorage_AHealthSweepKnowsWhatItDidNotRead(t *testing.T) {
	f := healthLibrary(t)
	tv, deleted := filepath.Join(f.root, "tv"), filepath.Join(f.root, "deleted")
	f.eng.SetCoverage([]string{f.root, f.nas, tv}, nil)
	_, missed := f.sweepAll(nil)
	for dir, unread := range map[string]bool{tv: false, deleted: false, t.TempDir(): false, f.dir: true} {
		if why := missed.Unread.Why(dir); (why != "") != unread {
			t.Errorf("%s: unread because %q, want unread %v", dir, why, unread)
		}
	}

	t.Run("excluded", func(t *testing.T) {
		f := newStorageFixture(t, 1, func(_ *storageFixture, c *config.Config) { c.ExcludePaths = []string{"films/**"} })
		_, missed := f.sweepAll(nil)
		if why := missed.Unread.Why(f.dir); why != "" {
			t.Errorf("an excluded folder is unread: %s", why)
		}
	})
	t.Run("unreadable at the start", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: a mode-000 directory still opens")
		}
		var dir string
		f := newStorageFixture(t, 0, func(f *storageFixture, _ *config.Config) {
			dir = filepath.Join(f.root, "locked")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		})
		_, missed := f.sweepAll(nil)
		if why := missed.Unread.Why(dir); why == "" {
			t.Error("a folder that could not be read at the start, and cannot now, is taken as read")
		}
	})
}
