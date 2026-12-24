//go:build linux

package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// A download can give its file the whole size before it has any of it, and stop there.
func TestReleaseCopy_AFileWithLittleInItIsNoCopy(t *testing.T) {
	const size = 4 << 20
	some := bytes.Repeat([]byte("x"), size/8)
	reserve := func(f *os.File) error { return syscall.Fallocate(int(f.Fd()), 0, 0, size) }
	for name, fill := range map[string]func(f *os.File) error{
		"a hole":                    func(f *os.File) error { return f.Truncate(size) },
		"a start and a hole":        func(f *os.File) error { _, err := f.Write(some); return errors.Join(err, f.Truncate(size)) },
		"reserved space":            reserve,
		"a piece in reserved space": func(f *os.File) error { _, err := f.WriteAt(some, size/2); return errors.Join(reserve(f), err) },
	} {
		t.Run(name, func(t *testing.T) {
			fx := newRetainFixture(t, windowOnly)
			r := fx.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			f, err := os.Create(r.SwappedPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(fill(f), f.Close()); err != nil {
				t.Fatal(err)
			}
			written(t, r.SwappedPath, time.Unix(1_700_000_000, 0))
			fx.u.ReleaseExpired(context.Background())
			if got, _ := fx.record(t, r); got.Kept() != store.KeptCopyDamaged || !exists(r.RetainedPath) {
				t.Errorf("record %+v, original there %v; want it kept", got, exists(r.RetainedPath))
			}
			if !strings.Contains(fx.logs.String(), "were never written") {
				t.Errorf("the warning does not say what is wrong with the file:\n%s", fx.logs)
			}
		})
	}
}

// An original that is itself sparse makes no whole file look empty.
func TestReleaseCopy_ASparseOriginalIsStillReleased(t *testing.T) {
	f := newRetainFixture(t, windowOnly)
	r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
	if err := os.Truncate(r.RetainedPath, 4<<20); err != nil {
		t.Fatal(err)
	}
	put(t, r.SwappedPath, 4*newBytes)
	f.u.ReleaseExpired(context.Background())
	if exists(r.RetainedPath) {
		t.Errorf("a whole new version did not release it:\n%s", f.logs)
	}
}

// Either answer is enough: some storage counts reserved space as the file's, and some cannot say
// where its data is.
func TestReleaseCopy_EitherAnswerShowsAnEmptyFile(t *testing.T) {
	const size = 1 << 20
	path := filepath.Join(t.TempDir(), "film.mkv")
	original := sized{size: size, held: size}
	for _, tc := range []struct {
		name  string
		data  int // the start of the file, then a hole
		held  int64
		empty bool
	}{
		{"both say it is whole", size, size, false},
		{"it holds little for it", size, 0, true},
		{"little of it is data", 0, size, true},
	} {
		if err := errors.Join(os.WriteFile(path, bytes.Repeat([]byte("x"), tc.data), 0o600), os.Truncate(path, size)); err != nil {
			t.Fatal(err)
		}
		if empty, err := hollow(path, sized{size: size, held: tc.held}, original); err != nil || empty != tc.empty {
			t.Errorf("%s: empty = %v, %v; want %v", tc.name, empty, err, tc.empty)
		}
	}
	if _, err := hollow(path+".gone", original, original); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file that cannot be opened = %v, want that said", err)
	}
}
