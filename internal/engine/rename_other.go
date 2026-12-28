//go:build !linux

package engine

// renameNoReplace: this build knows no such step off Linux.
func renameNoReplace(string, string) error { return errNoReplaceUnsupported }
