//go:build linux

package engine

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace is a rename that fails with EEXIST where anything is at to.
func renameNoReplace(from, to string) error {
	for {
		err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
		if err == nil {
			return nil
		}
		if err != unix.EINTR { // os.Rename asks again too
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
		}
	}
}
