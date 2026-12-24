package engine

import (
	"errors"
	"os"
	"syscall"
)

// errLinksDiffer is a filesystem that gives the names of one file different file numbers. The undo
// window tells its own link to an original from another file by that number, so it can promise
// nothing there.
var errLinksDiffer = errors.New("a hard link on this file system shows another inode number than the file it was made from, " +
	"so the undo window could not tell its link to the original from another file")

// linkTestSuffix ends the test file's name after TempMarker.
const linkTestSuffix = ".link-test.tmp"

// linksShowOneFile makes a small file and a hard link to it in dir, once for each filesystem, and
// returns errLinksDiffer where the two show different file numbers. Some SMB and FUSE mounts do that.
// Found out only at the swap, it would cost a full encode of every file. Where the test cannot be
// made it says nothing, and the swap decides.
func (e *Engine) linksShowOneFile(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	one, tested := e.linksTested.Load(st.Dev)
	if !tested {
		// With TempMarker in its name a scan passes over it, and a sweep looks at one a killed run
		// left. It is not the name of a working file (IsTempConstructionName), so the sweep removes
		// it and does not keep it as what may be the only copy of a film.
		f, err := os.CreateTemp(dir, "holdfast-link-test-*."+TempMarker+linkTestSuffix)
		if err != nil {
			return nil
		}
		link := f.Name() + ".link"
		defer func() { _ = errors.Join(os.Remove(link), os.Remove(f.Name())) }()
		if err := errors.Join(f.Close(), os.Link(f.Name(), link)); err != nil {
			return nil
		}
		look := os.Lstat
		if e.lookAtLink != nil {
			look = e.lookAtLink
		}
		// Only two names that were both seen are an answer, and an answer holds until a restart.
		a, aerr := look(f.Name())
		b, berr := look(link)
		if aerr != nil || berr != nil {
			return nil
		}
		one = os.SameFile(a, b)
		if _, said := e.linksTested.LoadOrStore(st.Dev, one); !said && one == false {
			e.Log.Warn("no file on this file system is swapped while the undo window is on: a hard link there shows another inode "+
				"number than the file it was made from, so holdfast could not tell its link to an original from another file",
				"folder", dir,
				"next", "mount it so that hard links share one inode number (for SMB, the serverino option) and restart holdfast, "+
					"or set undo_window_hours: 0")
		}
	}
	if one == false {
		return errLinksDiffer
	}
	return nil
}
