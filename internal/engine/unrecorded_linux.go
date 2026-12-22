//go:build linux

package engine

import (
	"os"
	"syscall"
	"time"
)

// inodeChanged is when the file's inode last changed, which a new or removed name for it does
// and a write to it does. ok is false where the stat record does not say.
func inodeChanged(fi os.FileInfo) (at time.Time, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(st.Ctim.Unix()), true
}
