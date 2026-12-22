package engine

import (
	"context"
	"os"
	"path/filepath"

	"github.com/NSchatz/holdfast/internal/startup"
)

// The storage check a file meets after the start (docs/filesystem.md#after-the-start).
//
// The start refuses a run over storage it cannot vouch for, and it sees only what is mounted
// then. A submission, a webhook, a recovered lease or a covered directory that has become a
// mount point can each name a file on storage mounted later, and a swap there has none of the
// guarantees the start checked for. So ProcessFile, the one door to a swap, asks again:
// before a file's job starts, and once more just before it links and renames. The questions
// are the start's own (startup.Storage.Admit).

// admit decides whether the storage f's directory is on NOW may be acted on, and returns
// what that directory is. An engine whose coverage carries no storage was given no startup
// check to hold a file to, and admits everything.
func (c *coverage) admit(f string) (startup.Info, *startup.Refusal) {
	if c == nil || c.storage == nil {
		return startup.Info{}, nil
	}
	return c.storage.Admit(filepath.Dir(f))
}

// stillAdmits is admit for a file already admitted, whose directory must also be the one it
// was then: storage the checks accept can still have replaced the storage the source was
// read from.
func (c *coverage) stillAdmits(f string, then startup.Info) *startup.Refusal {
	now, refused := c.admit(f)
	if refused == nil && now != then {
		refused = &startup.Refusal{Path: filepath.Dir(f),
			Detail: "it is not the directory this job read its source from: other storage or another directory took its place",
			Next:   "nothing, if the change was meant: the file is checked again when it is next offered"}
	}
	return refused
}

// reportStorageRefused says why a file was refused for its storage, what was being attempted
// and what would allow it. A directory's first refusal is a warning; the same refusal of the
// next file under it is info, or one mount over a large folder would warn once per file, on
// every pass.
func (e *Engine) reportStorageRefused(f, attempted string, r *startup.Refusal) {
	say := e.Log.Info
	if was, seen := e.storageRefusals.Swap(r.Path, r.Detail); !seen || was != r.Detail {
		say = e.Log.Warn
	}
	args := []any{"file", f, "attempted", attempted, "path", r.Path, "why", r.Detail}
	if r.Declaration != "" {
		args = append(args, "declaration", r.Declaration)
	}
	say("skip (this file's storage is not storage the startup check accepted, so it is left untouched)",
		append(args, "next", r.Next)...)
}

// storageAccepted forgets what was said about a directory above f that is admitted itself
// now, so the same trouble another day is a warning again. A file admitted beneath one that
// is still refused ends nothing.
func (e *Engine) storageAccepted(c *coverage, f string) {
	if c == nil || c.storage == nil {
		return
	}
	for dir := filepath.Dir(f); ; dir = filepath.Dir(dir) {
		if _, said := e.storageRefusals.Load(dir); said {
			if _, refused := c.storage.Admit(dir); refused == nil {
				e.storageRefusals.Delete(dir)
			}
		}
		if dir == filepath.Dir(dir) {
			return
		}
	}
}

// workingFile is what tells a job's own working file from another at the same path, which is
// what a mount over the directory puts there: the file itself where its creation was seen,
// and otherwise the directory it was made in. at is that directory held open, which reaches
// it still when something else has taken its path.
type workingFile struct {
	dir, file os.FileInfo
	at        *os.Root
}

// in says which directory the file is about to be made in.
func (w *workingFile) in(dir string) {
	w.leave()
	w.dir, _ = os.Stat(dir)
	w.at, _ = os.OpenRoot(dir)
}

// leave lets go of the directory.
func (w *workingFile) leave() {
	if w.at != nil {
		_ = w.at.Close()
		w.at = nil
	}
}

// remove deletes the file at path only where it is this job's. hidden reports that this
// job did make a file and it is out of reach, under whatever took its directory's place.
func (w workingFile) remove(path string) (hidden bool) {
	dir, _ := os.Stat(filepath.Dir(path))
	sameDir := os.SameFile(w.dir, dir)
	mine := sameDir
	if w.file != nil {
		now, _ := os.Lstat(path)
		mine = os.SameFile(w.file, now)
	}
	if mine {
		_ = os.Remove(path)
	}
	if mine || sameDir || w.at == nil {
		return false
	}
	_, err := w.at.Lstat(filepath.Base(path))
	return err == nil
}

// storageRefusedKey carries a *bool a caller of ProcessFile wants set when the file is
// refused at the door for its storage, which leaves no row to read that from.
type storageRefusedKey struct{}

func noteStorageRefused(ctx context.Context) {
	if refused, _ := ctx.Value(storageRefusedKey{}).(*bool); refused != nil {
		*refused = true
	}
}
