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
		// Named as a working file is, so a scan passes over it and a sweep removes one a killed run left.
		f, err := os.CreateTemp(dir, "holdfast-link-test-*."+TempMarker+".tmp")
		if err != nil {
			return nil
		}
		link := f.Name() + ".link"
		defer func() { _ = errors.Join(os.Remove(link), os.Remove(f.Name())) }()
		if err := errors.Join(f.Close(), os.Link(f.Name(), link)); err != nil {
			return nil
		}
		same := sameRegularFile
		if e.sameLink != nil {
			same = e.sameLink
		}
		one = same(f.Name(), link)
		if one == false && (isGone(f.Name()) || isGone(link)) {
			return nil
		}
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
