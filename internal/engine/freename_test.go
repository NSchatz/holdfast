package engine

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// refuses is a call that a file system answers with err, having done nothing.
func refuses(err error) func(from, to string) error {
	return func(from, to string) error { return &os.LinkError{Op: "test", Old: from, New: to, Err: err} }
}

// Whichever way a file system has, a file gets a name that is free and never one that is not.
func TestMoveToFreeName(t *testing.T) {
	for way, by := range map[string]struct{ noReplace, link func(from, to string) error }{
		"in one step":                        {renameNoReplace, refuses(syscall.EIO)},
		"by a link, EINVAL":                  {refuses(syscall.EINVAL), os.Link},
		"by a link, ENOSYS":                  {refuses(syscall.ENOSYS), os.Link},
		"by a link, EOPNOTSUPP":              {refuses(syscall.EOPNOTSUPP), os.Link},
		"after a look, links are EPERM":      {refuses(syscall.EINVAL), refuses(syscall.EPERM)},
		"after a look, links are EOPNOTSUPP": {refuses(syscall.EINVAL), refuses(syscall.EOPNOTSUPP)},
	} {
		for there, make := range map[string]func(to string) error{
			"nothing":                   func(string) error { return nil },
			"a file":                    func(to string) error { return os.WriteFile(to, []byte("another film"), 0o600) },
			"a folder":                  func(to string) error { return os.Mkdir(to, 0o700) },
			"a link that leads nowhere": func(to string) error { return os.Symlink("nowhere", to) },
		} {
			t.Run(way+", at the name is "+there, func(t *testing.T) {
				dir := t.TempDir()
				from, to := filepath.Join(dir, "old"), filepath.Join(dir, "new")
				if err := errors.Join(os.WriteFile(from, []byte("film"), 0o600), make(to)); err != nil {
					t.Fatal(err)
				}
				was, _ := os.Lstat(to)
				err := moveToFreeNameBy(by.noReplace, by.link, from, to)
				is, lerr := os.Lstat(to)
				if lerr != nil {
					t.Fatal(lerr)
				}
				if there == "nothing" {
					if b, _ := os.ReadFile(to); err != nil || string(b) != "film" || exists(from) {
						t.Errorf("err %v, %q at the new name, the old one there %v; want it moved", err, b, exists(from))
					}
					return
				}
				if !errors.Is(err, errNameTaken) || !os.SameFile(was, is) || !exists(from) {
					t.Errorf("err %v, the same thing at the name %v, the file still there %v; want nothing touched",
						err, os.SameFile(was, is), exists(from))
				}
			})
		}
	}
}

// A failure of any other kind is not taken for a name that is free, nor for one that is not.
func TestMoveToFreeName_AnotherFailureIsPassedOn(t *testing.T) {
	for name, tc := range map[string]struct {
		noReplace, link func(from, to string) error
		at              string
		want            error
	}{
		"the rename":                       {refuses(syscall.EIO), os.Link, "new", syscall.EIO},
		"the rename, not permitted":        {refuses(syscall.EPERM), os.Link, "new", syscall.EPERM},
		"the link":                         {refuses(syscall.EINVAL), refuses(syscall.EIO), "new", syscall.EIO},
		"the look":                         {refuses(syscall.EINVAL), refuses(syscall.EPERM), filepath.Join("loop", "new"), syscall.ELOOP},
		"the rename of a file that is not": {renameNoReplace, os.Link, "new", syscall.ENOENT},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			from, to := filepath.Join(dir, "old"), filepath.Join(dir, tc.at)
			if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
				t.Fatal(err)
			}
			if tc.want != syscall.ENOENT {
				put(t, from, 1)
			}
			err := moveToFreeNameBy(tc.noReplace, tc.link, from, to)
			if !errors.Is(err, tc.want) || errors.Is(err, errNameTaken) || exists(from) != (tc.want != syscall.ENOENT) || exists(to) {
				t.Errorf("err %v, the file still there %v, something at the name %v; want %v and nothing moved", err, exists(from), exists(to), tc.want)
			}
		})
	}
}
