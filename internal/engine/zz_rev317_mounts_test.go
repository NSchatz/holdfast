package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/NSchatz/holdfast/internal/startup"
)

// Real mounts: run with -exec 'unshare -Urm'. Every filesystem type reads as ext4, which is local.
func realMounts() startup.Platform {
	return startup.System(func(string) (string, error) { return "ext4", nil }, nil)
}

func bind(t *testing.T, from, to string) (leave func(withMountpoint bool)) {
	t.Helper()
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount(from, to, "", syscall.MS_BIND, ""); err != nil {
		t.Skipf("no mounts here, run with -exec 'unshare -Urm': %v", err)
	}
	on := true
	t.Cleanup(func() {
		if on {
			_ = syscall.Unmount(to, syscall.MNT_DETACH)
		}
	})
	return func(withMountpoint bool) {
		t.Helper()
		if err := syscall.Unmount(to, 0); err != nil {
			t.Fatal(err)
		}
		on = false
		if withMountpoint {
			mustRemove(t, to)
		}
	}
}

// startReal is r.restart over the host's own mount table.
func (r *undoRig) startReal(t *testing.T) {
	t.Helper()
	r.restart(t, nil)
	// a second engine on the same ledger, whose walk reads the real mounts
	r.eng = New(r.eng.Cfg, r.eng.Probe, r.rec, r.ts, discardLogger())
	r.logs = captureLogs(r.eng)
	startOver(t, r.eng, r.root, realMounts())
	r.eng.storage.host = realMounts
}

// films is walked first; tv/all is a second mount of it. With a link m to tv, the walk covers tv as m,
// so it meets the mount as m/all.
func TestRev317RealMountThatLeftUnderAnotherSpelling(t *testing.T) {
	for _, tc := range []struct{ name, link, held string }{
		{"control: no link", "", "tv/all"},
		{"the walk met the mount through a link", "m", "tv/all"},
		{"the held path goes through a link the walk declined", "zz", "zz/all"},
	} {
		for _, kind := range []string{"withheld", "parked"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				r := newUndoRig(t, nil, "films", "tv")
				real := r.rec.source(t, filepath.Join(r.root, "films", "film.mkv"))
				mustWrite(t, filepath.Join(r.root, "tv", "notes.txt"))
				leave := bind(t, filepath.Join(r.root, "films"), filepath.Join(r.root, "tv", "all"))
				if tc.link != "" {
					if err := os.Symlink("tv", filepath.Join(r.root, tc.link)); err != nil {
						t.Fatal(err)
					}
				}
				held := filepath.Join(r.root, filepath.FromSlash(tc.held), "film.mkv")
				if kind == "parked" {
					r.park(t, held, r.eng.Cfg.MaxFailures)
				} else if _, err := r.ts.ExcludePath(context.Background(), held); err != nil {
					t.Fatal(err)
				}
				r.startReal(t)
				t.Logf("mounts the walk met: %v", r.eng.storageGuard().mounted)
				r.process(t, real)
				if encoded(r.rec, real) {
					t.Fatal("the fixture's film is not held while the mount is there")
				}
				r.forget()
				leave(true)
				r.process(t, real)
				if encoded(r.rec, real) {
					t.Errorf("a %s film was encoded because the mount of its other name is away:\n%s", kind, r.logs)
				}
			})
		}
	}
}

// The same without a mount of our own: tv/drive is storage holding a link to films.
func TestRev317MountThatLeftUnderAnotherSpelling(t *testing.T) {
	for _, link := range []string{"", "m"} {
		t.Run("link "+link, func(t *testing.T) {
			r := newUndoRig(t, nil, "films", "tv/drive")
			drive := filepath.Join(r.root, "tv", "drive")
			if err := errors.Join(os.Symlink(filepath.Join(r.root, "films"), filepath.Join(drive, "films")),
				os.WriteFile(filepath.Join(r.root, "tv", "notes.txt"), []byte("notes"), 0o600)); err != nil {
				t.Fatal(err)
			}
			r.p.mount(drive, "")
			if link != "" {
				if err := os.Symlink(filepath.Join(r.root, "tv"), filepath.Join(r.root, link)); err != nil {
					t.Fatal(err)
				}
				r.p.mount(filepath.Join(r.root, link, "drive"), "") // the same mount, as the walk meets it
			}
			real := r.rec.source(t, filepath.Join(r.root, "films", "film.mkv"))
			held := filepath.Join(drive, "films", "film.mkv")
			if _, err := r.ts.ExcludePath(context.Background(), held); err != nil {
				t.Fatal(err)
			}
			r.restart(t, nil)
			r.eng.storage.host = func() startup.Platform { return opened{r.p} }
			r.process(t, real)
			if encoded(r.rec, real) {
				t.Fatal("the fixture's film is not held while the mount is there")
			}
			if err := os.Rename(drive, filepath.Join(t.TempDir(), "drive")); err != nil {
				t.Fatal(err)
			}
			r.p.unmount(drive)
			r.p.unmount(filepath.Join(r.root, link, "drive"))
			r.process(t, real)
			if encoded(r.rec, real) {
				t.Errorf("a withheld film was encoded because the mount of its other name is away")
			}
		})
	}
}
