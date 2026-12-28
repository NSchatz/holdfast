//go:build linux

package engine

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace renames oldpath to newpath in one step that never replaces a file: where
// something is at newpath it does nothing and says EEXIST. errNoReplaceUnsupported is a kernel or
// a filesystem without that step, and then nothing was renamed either.
func renameNoReplace(oldpath, newpath string) error {
	for {
		switch err := unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, unix.RENAME_NOREPLACE); err {
		case nil:
			return nil
		case unix.EINTR: // asked again, as os.Rename does
		case unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP:
			return errNoReplaceUnsupported
		default:
			return &os.LinkError{Op: "renameat2", Old: oldpath, New: newpath, Err: err}
		}
	}
}
