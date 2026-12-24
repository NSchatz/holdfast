//go:build !linux

package engine

import "syscall"

// renameNoReplace is not offered here (see freename_linux.go).
func renameNoReplace(string, string) error { return syscall.ENOSYS }
