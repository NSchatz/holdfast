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
	_, st, ok := ownedBy(src)
	if !ok {
		return nil
	}
	const readAndWrite = 0x4 | 0x2 // R_OK | W_OK
	if int(st.Uid) == r.user() || !errors.Is(syscall.Access(src, readAndWrite), syscall.EACCES) || r.mayActAsOwner(st.Uid) {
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

// refusesReplacing is why the system will not let this process put a new file in the place of src,
// or nil. The folder has to take a new name and give up the old one, and a folder with the sticky
// bit gives up a name only to the owner of the file or of the folder.
func (r linkRule) refusesReplacing(src string) error {
	dir := filepath.Dir(src)
	if err := r.refusesWriting(dir); err != nil {
		return err
	}
	folder, folderOwner, ok := ownedBy(dir)
	if !ok || folder.Mode()&os.ModeSticky == 0 {
		return nil
	}
	film, filmOwner, ok := ownedBy(src)
	if me := r.user(); !ok || me == int(filmOwner.Uid) || me == int(folderOwner.Uid) || r.mayActAsOwner(filmOwner.Uid) {
		return nil
	}
	return fmt.Errorf("replace %s: %s is a sticky folder (%s), where only the owner of a file may replace it (the file belongs to %d:%d, "+
		"and holdfast runs as %d:%d)", film.Name(), dir, folder.Mode(), filmOwner.Uid, filmOwner.Gid, os.Geteuid(), os.Getegid())
}

// refusesWriting is why the system will not let this process make and remove files in dir, or nil.
//
// access(2) is asked, which is the system's own answer: it knows ACLs, a read-only mount and an
// immutable folder, and an NFS server is asked in turn. It leaves out the capabilities of a process
// that is not root, so those are looked up before its word is taken.
func (r linkRule) refusesWriting(dir string) error {
	err := writableDir(dir)
	fi, owner, ok := ownedBy(dir)
	switch {
	case !ok, errors.Is(err, syscall.EACCES) && r.holds(capDacOverride, owner.Uid):
		return nil
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EROFS):
		return fmt.Errorf("%w (the folder belongs to %d:%d with mode %s, and holdfast runs as %d:%d)",
			err, owner.Uid, owner.Gid, fi.Mode(), os.Geteuid(), os.Getegid())
	}
	return nil
}

func ownedBy(path string) (os.FileInfo, *syscall.Stat_t, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, nil, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi, st, ok
}

func (r linkRule) user() int {
	if r.uid != nil {
		return r.uid()
	}
	return os.Geteuid()
}

// The capabilities asked about here, by their number.
const (
	capDacOverride = 1
	capFowner      = 3
)

// mayActAsOwner reports whether CAP_FOWNER lets this process link or replace a file of owner.
func (r linkRule) mayActAsOwner(owner uint32) bool { return r.holds(capFowner, owner) }

// holds reports whether this process has a capability over the files of owner. In a user namespace
// it has it only for an owner that has a number there. What cannot be read is a yes.
func (r linkRule) holds(capability uint, owner uint32) bool {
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
	if caps&(1<<capability) == 0 {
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
