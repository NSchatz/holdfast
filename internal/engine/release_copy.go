package engine

// An original is released only while its copy is there (docs/undo.md#the-copy-is-looked-at-first).
//
// The swap never removed an original before its replacement had passed every gate. A release comes
// hours or weeks later, and by then the replacement can have been lost, cut short or deleted, which
// makes the retained original the last copy. So the copy is looked at before a release claims the
// record, and once more right before the file is removed. One that is gone or damaged keeps the
// original past its window, and the record says why (store.KeptReason) until the copy is back, the
// original is restored, or somebody removes it.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// copyState is what a look at the file a swap put in place says about releasing its original.
type copyState int

const (
	copyThere       copyState = iota // the file, or another version of it, is there
	copyMissing                      // it is not, on storage that is
	copyDamaged                      // what is there is no version anybody would keep
	copyStorageAway                  // it is not there, and neither is its storage
	copyUnread                       // nobody can say
	copyTooNew                       // another file is there, and may still be being written
)

// settledAfter is how long a file that is not the copy itself must have gone unwritten before
// anything is concluded from it. A download or a file copy in progress can be past nine tenths of
// the old size, or have all of its size from the first byte, and still fail.
const settledAfter = time.Hour

// lookForCopy looks for the file r's swap put in place. original is r's retained original, which is
// never taken for the copy. why is what was found, for the log.
//
// The very file is known by its fingerprint. Sonarr and Radarr rename files within their folder, so
// one that is not at its path is looked for beside it. Any other file at the path was put there by
// somebody. Nothing is concluded from it while it is new (settledAfter), by a clock that may be off
// either way; then it is taken for a newer version unless it is damaged (tooSmall, hollow).
func (u *UndoWindow) lookForCopy(r store.Retained, original os.FileInfo) (state copyState, why string) {
	state, why = copyMissing, "nothing is at the copy's path"
	switch fi, err := os.Stat(r.SwappedPath); {
	case err != nil && !notThere(err):
		return copyUnread, err.Error()
	case err != nil:
		if !nothingAt(r.SwappedPath) {
			why = "what is at the copy's path is a link that leads nowhere"
		}
	case !fi.Mode().IsRegular():
		why = "what is at the copy's path is not a file"
	case os.SameFile(fi, original) && isSymlink(r.SwappedPath):
		why = "what is at the copy's path is a link to the retained original"
	case isTheCopy(fi, r):
		return copyThere, ""
	case u.clock().Sub(fi.ModTime()).Abs() < settledAfter:
		return copyTooNew, "the file at the copy's path was written less than an hour ago"
	case tooSmall(fi.Size(), r.SwappedFingerprint):
		state, why = copyDamaged, "the file at the copy's path has "+strconv.FormatInt(fi.Size(), 10)+" bytes; its size and time were "+r.SwappedFingerprint
	default:
		empty, err := hollow(r.SwappedPath, fi, original)
		if err != nil {
			return copyUnread, err.Error()
		}
		if !empty {
			return copyThere, ""
		}
		state, why = copyDamaged, "most of the "+strconv.FormatInt(fi.Size(), 10)+" bytes of the file at the copy's path were never written"
	}
	dir := filepath.Dir(r.SwappedPath)
	entries, err := os.ReadDir(dir)
	if err != nil && !notThere(err) {
		return copyUnread, err.Error()
	}
	for _, e := range entries {
		// A new name keeps the extension. A file deleted while a program has it open loses it: NFS, SMB
		// and libfuse call it something like .nfs0001, and it goes for good when that program closes it.
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != filepath.Ext(r.SwappedPath) {
			continue
		}
		if fi, err := e.Info(); err == nil && isTheCopy(fi, r) && !os.SameFile(fi, original) {
			return copyThere, ""
		}
	}
	// The retained original was read a moment ago, from an area in this very folder, so an empty
	// folder is no sign of storage that is away. Another mount over it is.
	if u.storage != nil && state == copyMissing {
		if at, why := u.storage.check(dir); why != "" && why != storageUncovered {
			u.storage.report(u.Log, at, why)
			return copyStorageAway, why
		}
	}
	return state, why
}

func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// isTheCopy reports whether fi is the very file r's swap left, under whatever name.
func isTheCopy(fi os.FileInfo, r store.Retained) bool {
	return fi.Size() > 0 && probe.AttributesOf(fi).String() == r.SwappedFingerprint
}

// tooSmall reports whether a file of size bytes, at the path of a copy that had fingerprint, is
// more likely damage than a newer version: it is empty, or has less than nine tenths of the copy's
// bytes. Edited tags, a remux or a dropped subtitle track stay above that, and an upgrade is larger.
// A deliberately smaller version falls below it and keeps an original nobody needs, which costs
// space and one warning. The other mistake costs the film. A fingerprint with no size in it has
// nothing to compare with, and that is no proof of a copy either.
func tooSmall(size int64, fingerprint string) bool {
	text, _, _ := strings.Cut(fingerprint, ":")
	was, err := strconv.ParseInt(text, 10, 64)
	return err != nil || was <= 0 || size <= 0 || float64(size) < 0.9*float64(was)
}

// hollow reports whether most of the file at path was never written. A download can give its file the
// whole size first, as a hole or as space reserved for it, and stop before it has filled it.
//
// Storage that compresses, or counts in its own way, shows less than the size for a file that is
// whole. The original is one, so half of what the storage shows for that is the line.
func hollow(path string, fi, original os.FileInfo) (bool, error) {
	if thin(fi, original) {
		return true, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	data, err := filled(f.Seek, fi.Size())
	return data < onDisk(original)/2, err
}

// thin reports whether the storage has given a file less than half of what it gave the original,
// each for its size. Reserved space counts as given.
func thin(fi, original os.FileInfo) bool { return onDisk(fi) < onDisk(original)/2 }

// onDisk is how much of a file's size its storage has given it, from 0 to 1.
func onDisk(fi os.FileInfo) float64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 1
	}
	return min(1, float64(st.Blocks)*512/float64(fi.Size()))
}

// filled is how much of a file of size bytes holds data, from 0 to 1, by what its storage answers to
// seek. Holes do not, nor does space that is only reserved. Storage that cannot tell one from the
// other has all of it written.
func filled(seek func(offset int64, whence int) (int64, error), size int64) (float64, error) {
	data := int64(0)
	for at := int64(0); at < size; {
		from, err := seek(at, unix.SEEK_DATA)
		if errors.Is(err, syscall.ENXIO) { // nothing from here to the end
			break
		}
		to := from
		if err == nil {
			to, err = seek(from, unix.SEEK_HOLE)
		}
		switch {
		case notOffered(err), err == nil && to <= at:
			return 1, nil
		case err != nil:
			return 0, err
		}
		data += to - from
		at = to
	}
	return float64(data) / float64(size), nil
}

// keepWithoutCopy marks r as kept because its copy is missing or damaged, and warns, once for as
// long as that is so. r is the record as this sweep last wrote or read it.
func (u *UndoWindow) keepWithoutCopy(ctx context.Context, r *store.Retained, state copyState, why string) releaseKind {
	reason, next := store.KeptCopyMissing, ""
	if state == copyDamaged {
		reason = store.KeptCopyDamaged
	}
	if at := InTheWay(*r); at != "" {
		next = "move what is at " + at + " out of the way, and then "
	}
	if r.Kept() == reason {
		return releasedKept
	}
	var ok bool
	var err error
	afterSwap(ctx, func(ctx context.Context) { ok, err = u.Store.SetRetentionExpiry(ctx, *r, reason.Expiry()) })
	switch {
	case err != nil:
		u.Log.Warn("undo window: the copy holdfast swapped in is missing or damaged, so its original is kept, but the ledger could not "+
			"record that (will retry next pass)", "path", r.SourcePath, "retained", r.RetainedPath, "copy", r.SwappedPath, "err", err)
		return releasedFailed
	case !ok:
		return releasedElsewhere
	}
	r.ExpiresAt = reason.Expiry()
	u.Log.Warn("undo window: the copy holdfast swapped in is missing or damaged, so its original may be the last one and is kept past "+
		"its window", "path", r.SourcePath, "retained", r.RetainedPath, "copy", r.SwappedPath, "reason", string(reason), "found", why,
		"next", next+"put the original back with `holdfast restore "+r.SourcePath+"`; if the film was meant to go, or the file there is the one "+
			"you want, delete the retained original by hand, and the film's folder too if nothing else is left in it")
	return releasedKept
}

// copyIsBack ends a keepWithoutCopy. The record is expired again, and the next pass decides on it
// as on any other.
func (u *UndoWindow) copyIsBack(ctx context.Context, r *store.Retained) releaseKind {
	switch ok, err := u.Store.SetRetentionExpiry(ctx, *r, u.clock().Unix()); {
	case err != nil:
		u.Log.Warn("undo window: the copy of a kept original is back, but the ledger could not record that (will retry next pass)",
			"path", r.SourcePath, "retained", r.RetainedPath, "err", err)
		return releasedFailed
	case ok:
		u.Log.Info("undo window: the copy of a kept original is there again, so the original is released on a later pass",
			"path", r.SourcePath, "retained", r.RetainedPath)
	}
	return releasedElsewhere
}

// promisedByAnother reports whether another live record of this pass's list names r's very file
// under another name of its folder, and may not lose it yet: its window is open, or its own copy is
// not there. The file is then that record's to release.
func (u *UndoWindow) promisedByAnother(r store.Retained, original os.FileInfo) bool {
	for _, o := range u.sameName[foldName(filepath.Base(r.RetainedPath))] {
		if o.SourcePath == r.SourcePath || !sameEntry(o.RetainedPath, r.RetainedPath) {
			continue
		}
		if o.ExpiresAt > u.clock().Unix() {
			return true
		}
		if state, _ := u.lookForCopy(o, original); state != copyThere {
			return true
		}
	}
	return false
}

// byRetainedName is rows by the name of the retained file (foldName).
func byRetainedName(rows []store.Retained) map[string][]store.Retained {
	m := make(map[string][]store.Retained, len(rows))
	for _, r := range rows {
		name := foldName(filepath.Base(r.RetainedPath))
		m[name] = append(m[name], r)
	}
	return m
}

// mayRelease looks at everything but the record itself that decides whether r's original may go,
// and settles the record where it may not. original is the retained file.
func (u *UndoWindow) mayRelease(ctx context.Context, r *store.Retained, original os.FileInfo) (kind releaseKind, ok bool) {
	switch state, why := u.lookForCopy(*r, original); state {
	case copyMissing, copyDamaged:
		return u.keepWithoutCopy(ctx, r, state, why), false
	case copyStorageAway:
		return releasedStorageAway, false
	case copyUnread:
		u.Log.Warn("could not look at the copy a retained original was swapped for, so the original is kept (will retry next pass)",
			"path", r.SourcePath, "copy", r.SwappedPath, "retained", r.RetainedPath, "err", why)
		return releasedFailed, false
	case copyTooNew:
		u.Log.Debug("undo window: the file at the path of the copy may still be being written, so the original is left for a later pass",
			"path", r.SourcePath, "copy", r.SwappedPath, "retained", r.RetainedPath)
		if r.Kept() != "" {
			return releasedKept, false
		}
		return releasedNotYet, false
	}
	if r.Kept() != "" {
		return u.copyIsBack(ctx, r), false
	}
	if u.promisedByAnother(*r, original) {
		return releasedNotYet, false
	}
	return 0, true
}

// HeldBack is what would keep a pass from releasing r now, were its window closed: what a look at its
// copy finds, or another record that needs the same file. "" is nothing. gone is that the original
// itself is not there, and such a pass drops the record instead, if the storage is there.
func (u *UndoWindow) HeldBack(r store.Retained) (why string, gone bool) {
	original, err := os.Stat(r.RetainedPath)
	if notThere(err) {
		return "the original is not there", true
	}
	if err != nil {
		return err.Error(), false
	}
	if state, why := u.lookForCopy(r, original); state != copyThere {
		return why, false
	}
	if u.promisedByAnother(r, original) {
		return "another record leads to the same file", false
	}
	return "", false
}

// InTheWay is the path of what a restore of r leaves alone, and refuses for, or "": what is at the
// path of the copy and is not the copy, or what is at the original's own path after a swap that
// changed the container left it free.
func InTheWay(r store.Retained) string {
	switch {
	case !swappedInPlace(r) && !nothingAt(r.SwappedPath):
		return r.SwappedPath
	case r.SourcePath != r.SwappedPath && !nothingAt(r.SourcePath):
		return r.SourcePath
	}
	return ""
}
