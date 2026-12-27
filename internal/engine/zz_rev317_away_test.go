package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/startup"
)

// oneFilesystem is the host, where every tmpfs under a root reads as one filesystem: what statfs says of
// a share that is mounted twice (one f_fsid) while stat says two devices.
type oneFilesystem struct{ startup.Platform }

func (p oneFilesystem) Inspect(path string) (startup.Info, error) {
	info, err := p.Platform.Inspect(path)
	if fs := new(syscall.Statfs_t); err == nil && syscall.Statfs(path, fs) == nil && fs.Type == 0x01021994 {
		info.Region.FS = "fsid:7:7"
	}
	return info, err
}
func (p oneFilesystem) ReadDir(path string) (startup.Info, []startup.Entry, error) {
	info, ents, err := p.Platform.ReadDir(path)
	if err == nil {
		info, err = p.Inspect(path)
	}
	return info, ents, err
}

// A share mounted twice: the walk knows both mounts for one storage by f_fsid and inode, declines the second
// and keeps its name. The engine then compares st_dev and inode, and takes the name for another file.
func TestRev317OneFilesystemMountedTwice(t *testing.T) {
	r := newUndoRig(t, nil, "films", "tv")
	for _, d := range []string{"films", "tv"} {
		dir := filepath.Join(r.root, d)
		if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
			t.Skipf("no mounts here, run with -exec 'unshare -Urm': %v", err)
		}
		t.Cleanup(func() { _ = syscall.Unmount(dir, syscall.MNT_DETACH) })
	}
	real := r.rec.source(t, filepath.Join(r.root, "films", "film.mkv"))
	other := filepath.Join(r.root, "tv", "film.mkv")
	body, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(real)
	if err := errors.Join(os.WriteFile(other, body, 0o644), os.Chtimes(other, fi.ModTime(), fi.ModTime())); err != nil {
		t.Fatal(err)
	}
	fo, _ := os.Stat(other)
	a, b := fi.Sys().(*syscall.Stat_t), fo.Sys().(*syscall.Stat_t)
	if a.Ino != b.Ino || a.Dev == b.Dev {
		t.Skipf("the fixture needs one inode on two devices: %d/%d %d/%d", a.Dev, a.Ino, b.Dev, b.Ino)
	}
	if _, err := r.ts.ExcludePath(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	p := oneFilesystem{realMounts()}
	r.restart(t, nil)
	r.eng = New(r.eng.Cfg, r.eng.Probe, r.rec, r.ts, discardLogger())
	r.logs = captureLogs(r.eng)
	startOver(t, r.eng, r.root, p)
	r.eng.storage.host = func() startup.Platform { return p }
	names, _ := r.eng.coverage.Load().storage.OtherNames(real)
	if len(names) != 1 || names[0] != other {
		t.Fatalf("the walk knows the film as %v too, want %s", names, other)
	}
	r.process(t, real)
	if encoded(r.rec, real) {
		t.Error("a film the operator withheld under its other mount was encoded")
	}
}

// What holds and what does not, over real mounts. want is what docs/filesystem.md says.
func TestRev317GoneOrAway(t *testing.T) {
	const name = "zz/all/film.mkv" // zz/all is a bind mount of films, met after films
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, r *undoRig, leave func(bool))
		late bool // lose happens before the start
		hold bool
	}{
		{"bare mountpoint", func(t *testing.T, r *undoRig, leave func(bool)) { leave(false) }, false, true},
		{"mountpoint gone", func(t *testing.T, r *undoRig, leave func(bool)) { leave(true) }, false, true},
		{"mountpoint and its folder gone", func(t *testing.T, r *undoRig, leave func(bool)) {
			leave(true)
			if err := os.RemoveAll(filepath.Join(r.root, "zz")); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		{"stray file in the mountpoint", func(t *testing.T, r *undoRig, leave func(bool)) {
			leave(false)
			mustWrite(t, filepath.Join(r.root, "zz", "all", "stray.txt"))
		}, false, true},
		{"another drive in its place", func(t *testing.T, r *undoRig, leave func(bool)) {
			leave(false)
			at := filepath.Join(r.root, "zz", "all")
			if err := syscall.Mount("tmpfs", at, "tmpfs", 0, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Unmount(at, syscall.MNT_DETACH) })
			mustWrite(t, filepath.Join(at, "other.mkv"))
		}, false, true},
		{"storage over the folder above", func(t *testing.T, r *undoRig, leave func(bool)) {
			at := filepath.Join(r.root, "zz")
			if err := syscall.Mount("tmpfs", at, "tmpfs", 0, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Unmount(at, syscall.MNT_DETACH) })
			mustWrite(t, filepath.Join(at, "other.txt"))
		}, false, true},
		{"start with a bare mountpoint", func(t *testing.T, r *undoRig, leave func(bool)) { leave(false) }, true, true},
		{"start with the mountpoint gone (documented)", func(t *testing.T, r *undoRig, leave func(bool)) { leave(true) }, true, false},
		{"start with a stray file (documented)", func(t *testing.T, r *undoRig, leave func(bool)) {
			leave(false)
			mustWrite(t, filepath.Join(r.root, "zz", "all", "stray.txt"))
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "films", "zz")
			real := r.rec.source(t, filepath.Join(r.root, "films", "film.mkv"))
			mustWrite(t, filepath.Join(r.root, "zz", "notes.txt"))
			leave := bind(t, filepath.Join(r.root, "films"), filepath.Join(r.root, "zz", "all"))
			if _, err := r.ts.ExcludePath(context.Background(), filepath.Join(r.root, name)); err != nil {
				t.Fatal(err)
			}
			if tc.late {
				tc.lose(t, r, leave)
			}
			r.startReal(t)
			if !tc.late {
				tc.lose(t, r, leave)
			}
			same, unsure, err := r.eng.otherNames(context.Background(), r.eng.coverage.Load(), real)
			if err != nil {
				t.Fatal(err)
			}
			if held := len(same)+len(unsure) > 0; held != tc.hold {
				t.Errorf("held = %v, want %v (same %v, unsure %v)", held, tc.hold, same, unsure)
			}
		})
	}
}

// Links that lead nowhere, or out of the library: how long a withheld path under one holds, and what is said.
func TestRev317WithheldUnderALinkThatLeadsNowhere(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(r *undoRig) string
	}{
		{"dangling", func(r *undoRig) string { return filepath.Join(r.root, "removed", "tv") }},
		{"out of the library, the film deleted there", func(*undoRig) string { return t2dir(t, "outside") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "films")
			real := r.rec.source(t, filepath.Join(r.root, "films", "S01E01.mkv"))
			if err := os.Symlink(tc.target(r), filepath.Join(r.root, "old")); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ts.ExcludePath(context.Background(), filepath.Join(r.root, "old", "S01E01.mkv")); err != nil {
				t.Fatal(err)
			}
			for range 2 { // two starts
				r.restart(t, nil)
				r.eng.storage.host = func() startup.Platform { return opened{r.p} }
				r.process(t, real)
				t.Logf("encoded = %v\n%s", encoded(r.rec, real), r.logs)
			}
		})
	}
}

func t2dir(t *testing.T, name string) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), name)
	if err := errors.Join(os.Mkdir(d, 0o755), os.WriteFile(filepath.Join(d, "other.txt"), []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	return d
}

// What one file costs where the ledger holds many paths with its file name.
func TestRev317CostOfManyHeldNamesakes(t *testing.T) {
	r := newUndoRig(t, nil, "films/a", "films/keep")
	f := filepath.Join(r.root, "films", "a", "S01E01.mkv")
	mustWrite(t, f)
	mustWrite(t, filepath.Join(r.root, "films", "keep", "x.txt"))
	for _, there := range []bool{true, false} {
		for i := range 2000 {
			dir := filepath.Join(r.root, "films", fmt.Sprintf("show %v %04d", there, i))
			if there {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(dir, "S01E01.mkv"))
			}
			if _, err := r.ts.ExcludePath(context.Background(), filepath.Join(dir, "S01E01.mkv")); err != nil {
				t.Fatal(err)
			}
		}
		r.restart(t, nil)
		r.eng.heldPaths.Store(&heldPaths{})
		if _, err := r.eng.heldByName(context.Background(), f); err != nil {
			t.Fatal(err)
		}
		var before, after syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &before)
		at := time.Now()
		same, unsure, err := r.eng.otherNames(context.Background(), r.eng.coverage.Load(), f)
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &after)
		cpu := time.Duration(after.Utime.Nano() + after.Stime.Nano() - before.Utime.Nano() - before.Stime.Nano())
		held, _ := r.eng.heldByName(context.Background(), f)
		t.Logf("%d withheld paths of this file name (the last 2000 there: %v): one file costs %v cpu, %v wall; same %d, unsure %d, %v",
			len(held), there, cpu, time.Since(at), len(same), len(unsure), err)
	}
	if strings.Contains(r.logs.String(), "ERROR") {
		t.Log(r.logs.String())
	}
}
