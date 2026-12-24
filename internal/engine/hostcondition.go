package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// A CONDITION OF THE HOST is not the film's failure: a folder holdfast may not write to, a
// read-only mount, a name the file system does not take, a full disk. Counted toward max_failures
// it gave the film up for good, and nothing happened once the condition was put right. So it is a
// skip under a mutable guard, which the next scan asks again (docs/docker.md#volumes-and-permissions).
//
// Asked again on EVERY scan, it has to be found out before the encode: that is cannotPlace. What
// comes up only while a job runs is met as an error (hostCondition), and becomes the same skip
// only where the next scan would now refuse the film before it encodes. Where it would not - a
// refusal only the write itself meets, a disk that has room again - another encode would be spent
// on every scan without end, so that stays a failure, which max_failures ends.

// cannotPlace is why this job's result could not be put in the place of f, with the guard f is
// skipped under, or "". It only asks. Making a file in the folder would also find a server that
// refuses what its mount allows (SMB), and is not done: it moves the folder's modification time on
// every scan, which makes a media server scan it again, a killed run would leave the file there, and
// it says nothing about the film that has to give way.
//
// scratch is the directory the encode is written in, "" where that is the folder itself.
func (e *Engine) cannotPlace(ctx context.Context, film filmKey, outExt, scratch string) (guard string, why error) {
	f, dir := film.path, filepath.Dir(film.path)
	if why = e.linkRule.refusesReplacing(f); why == nil && scratch != "" {
		why = e.linkRule.refusesWriting(scratch)
	}
	if why != nil {
		return SkipNoPermission, why
	}
	working := tempPath(dir, strings.TrimSuffix(filepath.Base(f), filepath.Ext(f)), outExt, 0)
	if _, err := os.Lstat(working); errors.Is(err, syscall.ENAMETOOLONG) {
		return SkipNameTooLong, err
	}
	if scratch != "" {
		e.didNotFit.Do(func() { e.readDidNotFit(ctx) })
	}
	if need, short := e.ranOutOfRoom.Load(film); short {
		if err := e.shortOfRoom(dir, need.(int64)); err != nil {
			return SkipNoRoom, err
		}
		e.ranOutOfRoom.Delete(film)
	}
	return "", nil
}

// filmKey is one file at one path, as a ledger row is keyed, under the settings it was judged by.
type filmKey struct {
	path, fingerprint string
	by                store.Decision
}

// readDidNotFit fills ranOutOfRoom from the rows an earlier process left. Without it every
// `holdfast run` would pay for the encode again that did not fit the last time.
func (e *Engine) readDidNotFit(ctx context.Context) {
	if err := e.Store.EachTerminal(ctx, func(j store.Job) error {
		if o := j.Outcome; j.Status == store.Skipped && o.Reason == SkipNoRoom && o.OutputBytes != nil {
			e.ranOutOfRoom.LoadOrStore(filmKey{j.Path, j.Fingerprint, o.Decision}, *o.OutputBytes)
		}
		return nil
	}); err != nil {
		e.Log.Warn("the ledger could not say which finished encodes did not fit beside their source, so each of those "+
			"files is encoded once more", "dependency", "store", "err", err)
	}
}

// hostCondition is the guard a film is skipped under where err, which ended its job, is the host's
// doing, and why, or "". The job's own files are gone by now. at is the directory the step that failed
// wrote in, and need the room it wanted there. An encode that was finished in a scratch directory and
// did not fit beside its film is remembered, since nothing else asks for that room before the next
// encode: scratchRoomFor asks for the room the encode itself is written in.
func (e *Engine) hostCondition(ctx context.Context, err error, film filmKey, outExt, scratch, at string, need int64) (guard string, why error) {
	switch hostErrno(err) {
	case 0:
		return "", nil
	case syscall.ENOSPC, syscall.EDQUOT:
		if why := e.shortOfRoom(at, need); why != nil {
			if scratch != "" && at == filepath.Dir(film.path) {
				e.ranOutOfRoom.Store(film, need)
			}
			return SkipNoRoom, why
		}
	}
	return e.cannotPlace(ctx, film, outExt, scratch)
}

// shortOfRoom is why need bytes and the margin do not fit in the free space at dir, or nil. It counts
// no other job and never waits (reserveRoom does). Free space nobody can read is no answer.
func (e *Engine) shortOfRoom(dir string, need int64) error {
	avail, err := e.free(dir)
	if margin := e.roomMargin(); err == nil && (avail < margin || avail-margin < uint64(max(need, 0))) {
		return fmt.Errorf("not enough room in %s: %d byte(s) available, this film needs %d and job_min_free_gb leaves %d byte(s) free",
			dir, avail, need, margin)
	}
	return nil
}

// hostErrno is the condition of the host err names, or 0 where it names none. It is read off the
// error value, and off ffmpeg's exit status, which is the low byte of the negative errno; only the
// statuses that can mean nothing else are read (255 is also what a signal ends it with). No text is
// read: a message quotes the film's own path.
func hostErrno(err error) syscall.Errno {
	if ended := (*exec.ExitError)(nil); errors.As(err, &ended) {
		return map[int]syscall.Errno{228: syscall.ENOSPC, 243: syscall.EACCES, 226: syscall.EROFS, 220: syscall.ENAMETOOLONG}[ended.ExitCode()]
	}
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT, syscall.EACCES, syscall.EPERM, syscall.EROFS, syscall.ENAMETOOLONG} {
		if errors.Is(err, errno) {
			return errno
		}
	}
	return 0
}

// mayNotRead is the system's refusal to let this process open f, or nil.
func mayNotRead(f string) error {
	file, err := os.Open(f)
	if err == nil {
		_ = file.Close()
	}
	if errors.Is(err, os.ErrPermission) {
		return err
	}
	return nil
}

// saysNothing reports whether the scalar probe behind props failed for something other than f: this
// process may not read f, or ffprobe did not end the way it does when it refuses a file.
func saysNothing(f string, props *probe.VideoProps) bool {
	failed := props.Unanswered()
	return failed != nil && (!failed.AboutTheFile() || mayNotRead(f) != nil)
}

// sayHostCondition says why f is skipped for its host, and what to do. The first film a pass skips
// for one guard under one library root is a warning and the others are info: one wrong user id is the
// same for every film there. ended is the error that ended a job, nil where none had begun.
func (e *Engine) sayHostCondition(f, root, guard string, why, ended error) {
	say := e.Log.Info
	if _, said := e.conditionsSaid.LoadOrStore(guard+root, true); !said {
		say = e.Log.Warn
	}
	what, next := "holdfast may not read this file, or not put a new one in its place", "run holdfast as the user and group that own "+
		"the library, or give it access to what is named here (docs/docker.md)"
	switch guard {
	case SkipNoRoom:
		what, next = "not enough room beside the source", "free space there"
	case SkipNameTooLong:
		what, next = "the file system does not take the name of the working file beside this one", "shorten the file's name"
	}
	args := []any{"file", f, "reason", guard, "err", why}
	if ended != nil {
		args = append(args, "ended_by", ended)
	}
	say("skip ("+what+", source untouched; checked again on the next scan)", append(args, "next", next+"; nothing has to be requeued")...)
}
