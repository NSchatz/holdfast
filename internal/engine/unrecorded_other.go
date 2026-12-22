//go:build !linux

package engine

import (
	"os"
	"time"
)

// inodeChanged is not read on this platform, so no original is ever called settled here.
func inodeChanged(os.FileInfo) (at time.Time, ok bool) { return time.Time{}, false }
