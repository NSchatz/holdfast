package engine

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// linkRule asks what Linux asks before it lets a process hard-link a file (fs.protected_hardlinks):
// that the process owns the file, may read and write it, or has CAP_FOWNER. A refusal at the swap
// costs a full encode on every scan, so it is found out before.
//
// The rule is asked, and no link of the film is tried. While a trial link exists the film has two
// names: another process would skip it as hardlinked, and a run killed right then would leave it
// so. And a plan or a dry run, which write nothing, could not ask.
//
// Where the host does not say, nothing is refused here, and the swap decides.
type linkRule struct {
	// Test seams. Production leaves both empty: /proc, and the user this process runs as.
	proc string
	uid  func() int
}

// linkRefusedError is a file this process may read and not link.
type linkRefusedError struct {
	path string
	uid  uint32
}

func (e *linkRefusedError) Error() string {
	return fmt.Sprintf("%s belongs to %s and holdfast, which runs as %s, may not write to it, so the system allows no hard link to it",
		e.path, userName(e.uid), userName(uint32(os.Geteuid())))
}

func userName(uid uint32) string {
	id := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(id); err == nil {
		return u.Username + " (uid " + id + ")"
	}
	return "uid " + id
}

// refuses is why the system will not let this process link src, or nil.
func (r linkRule) refuses(src string) error {
	if on, err := r.read("sys/fs/protected_hardlinks"); err != nil || strings.TrimSpace(on) == "0" {
		return nil
	}
	fi, err := os.Stat(src)
	if err != nil {
		return nil
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	uid := os.Geteuid
	if r.uid != nil {
		uid = r.uid
	}
	const readAndWrite = 0x4 | 0x2 // R_OK | W_OK
	if int(st.Uid) == uid() || !errors.Is(syscall.Access(src, readAndWrite), syscall.EACCES) || r.mayActAsOwner(st.Uid) {
		return nil
	}
	return &linkRefusedError{path: src, uid: st.Uid}
}

func (r linkRule) read(name string) (string, error) {
	proc := r.proc
	if proc == "" {
		proc = "/proc"
	}
	b, err := os.ReadFile(filepath.Join(proc, name))
	return string(b), err
}

// mayActAsOwner reports whether CAP_FOWNER lets this process link a file of owner. In a user
// namespace it does so only for an owner that has a number there. What cannot be read is a yes.
func (r linkRule) mayActAsOwner(owner uint32) bool {
	const capFowner = 3
	status, err := r.read("self/status")
	if err != nil {
		return true
	}
	_, after, found := strings.Cut(status, "CapEff:")
	line, _, _ := strings.Cut(after, "\n")
	caps, err := strconv.ParseUint(strings.TrimSpace(line), 16, 64)
	if !found || err != nil {
		return true
	}
	if caps&(1<<capFowner) == 0 {
		return false
	}
	table, err := r.read("self/uid_map")
	if err != nil {
		return true
	}
	for l := range strings.Lines(table) {
		var inside, outside, count uint64
		if _, err := fmt.Sscan(l, &inside, &outside, &count); err != nil {
			return true
		}
		if o := uint64(owner); o >= inside && o < inside+count {
			return true
		}
	}
	return false
}
