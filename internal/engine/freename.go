package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// errNameTaken is a file that was not moved because something is at the name it was to get.
var errNameTaken = errors.New("something is there already")

// moveToFreeName renames from to to where nothing is at to, and returns errNameTaken where anything
// is, a link that leads nowhere included. os.Rename would replace it.
//
// Linux does it in one step where the file system can. Where it cannot (NFS is one) the file gets its
// second name first, which is never made over anything, and then loses the old one. Storage that has
// no hard links leaves a look right before the rename: what arrives in the instant between is lost.
//
// Any other error says as little as one of os.Rename: over a network the file can have moved.
func moveToFreeName(from, to string) error {
	return moveToFreeNameBy(renameNoReplace, os.Link, from, to)
}

// moveToFreeNameBy is moveToFreeName by the two ways given, which a test can take away.
func moveToFreeNameBy(noReplace, link func(from, to string) error, from, to string) error {
	taken := fmt.Errorf("%w: %s", errNameTaken, to)
	err := noReplace(from, to)
	if notOffered(err) {
		if err = link(from, to); err == nil {
			return os.Remove(from)
		}
		if notOffered(err) || errors.Is(err, syscall.EPERM) { // EPERM is link(2)'s word for it
			switch _, err := os.Lstat(to); {
			case err == nil:
				return taken
			case notThere(err):
				return os.Rename(from, to)
			default:
				return err
			}
		}
	}
	if errors.Is(err, fs.ErrExist) {
		return taken
	}
	return err
}

// notOffered reports whether err says that the file system has no such call, so nothing was done.
func notOffered(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP)
}
