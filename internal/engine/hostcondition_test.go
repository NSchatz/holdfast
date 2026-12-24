package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// hostRig is one film in a library folder, with the real encoder behind it.
type hostRig struct {
	eng           *Engine
	ts            *testStore
	rec           *realEncode
	logs          *lockedBuffer
	ffprobe       string
	root, scratch string
	src, sum      string
}

func newHostRig(t *testing.T, name string, mutate func(*config.Config, string)) *hostRig {
	t.Helper()
	ffmpeg, ffprobe := tools(t)
	root, scratch := scratchDirs(t)
	r := &hostRig{ffprobe: ffprobe, root: root, scratch: scratch, src: filepath.Join(root, name)}
	mkH264(t, ffmpeg, r.src, "8M")
	r.sum = sha256f(t, r.src)
	r.eng, r.ts = buildEngineAndStore(t, ffmpeg, ffprobe, root, nil, func(c *config.Config) {
		if mutate != nil {
			mutate(c, scratch)
		}
	})
	r.rec = &realEncode{enc: FFmpegEncoder{FFmpeg: ffmpeg, Cfg: r.eng.Cfg, Probe: r.eng.Probe}}
	r.eng.Enc = r.rec
	r.logs = captureLogs(r.eng)
	return r
}

func intoScratch(c *config.Config, scratch string) { c.ScratchDir = scratch }

func (r *hostRig) pass(t *testing.T) {
	t.Helper()
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
}

// restarted is the next process over the same ledger and the same host: what the last one only
// remembered is gone.
func (r *hostRig) restarted() {
	last := r.eng
	r.eng = New(last.Cfg, last.Probe, last.Enc, r.ts, last.Log)
	r.eng.freeBytes, r.eng.fsyncPath, r.eng.linkRule = last.freeBytes, last.fsyncPath, last.linkRule
}

// skipped asserts the film has the skip a condition of the host gets: the guard, no failure
// counted, and its bytes as they were.
func (r *hostRig) skipped(t *testing.T, guard string) {
	t.Helper()
	row, ok := ledgerRowFor(t, r.ts, r.src)
	if !ok || row.Status != store.Skipped || row.Outcome.Reason != guard || row.FailCount != 0 {
		t.Fatalf("row = %s %q with %d failure(s) (found %v), want skipped %q with none",
			row.Status, row.Outcome.Reason, row.FailCount, ok, guard)
	}
	if sha256f(t, r.src) != r.sum {
		t.Fatal("the film was changed")
	}
}

// swapped asserts one more pass takes the film, with nothing requeued.
func (r *hostRig) swapped(t *testing.T) {
	t.Helper()
	r.pass(t)
	if codecOf(t, r.ffprobe, r.src) != "hevc" || !ledgerHas(t, r.ts, store.Done, filepath.Base(r.src)) {
		row, _ := ledgerRowFor(t, r.ts, r.src)
		t.Fatalf("the first pass after the condition was cleared did not swap the film: %s %q", row.Status, row.Outcome.Reason)
	}
}

// A folder holdfast may not write to is found out before the encode, on every pass, and is never
// held against the film: the first pass after the permission is corrected takes it. Nothing is
// made in the folder to find out, so its modification time stays, which is what makes a media
// server scan it again.
//
// It was three failed attempts, each a complete encode with a scratch_dir, and then nothing at
// all until somebody ran `requeue --failed`.
func TestHostCondition_AFolderThatCannotBeWrittenCostsNoEncodeAndNoAttempt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config, string)
	}{{"beside the source", nil}, {"scratch_dir", intoScratch}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHostRig(t, "film.mkv", tc.mutate)
			unlock := locked(t, r.root)
			before, files := mustStat(t, r.root).ModTime(), listDir(t, r.root)
			for range r.eng.Cfg.MaxFailures + 1 {
				r.pass(t)
				r.skipped(t, SkipNoPermission)
			}
			if encoded(r.rec, r.src) {
				t.Error("an encode was paid for")
			}
			if after := mustStat(t, r.root).ModTime(); !after.Equal(before) || !equalStrings(listDir(t, r.root), files) {
				t.Errorf("the folder was touched: %v -> %v, %v -> %v", before, after, files, listDir(t, r.root))
			}
			unlock()
			r.swapped(t)
		})
	}
}

// A sticky folder gives up a film only to its owner or the folder's, so a film of somebody else's in
// one could never be swapped: rename(2) is refused after the whole encode.
func TestHostCondition_AnothersFilmInAStickyFolderCostsNoEncode(t *testing.T) {
	r := newHostRig(t, "film.mkv", nil)
	if err := os.Chmod(r.root, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	r.eng.linkRule = linkRule{proc: fakeProc(t, "1\n", noCaps, allUIDs), uid: somebodyElse}
	r.pass(t)
	r.skipped(t, SkipNoPermission)
	if encoded(r.rec, r.src) {
		t.Error("an encode was paid for")
	}
	if err := os.Chmod(r.root, 0o777); err != nil {
		t.Fatal(err)
	}
	r.swapped(t)
}

// The working file beside a film has a longer name than the film. Where the file system does not
// take it, that is found out before the encode, a scratch_dir's included.
func TestHostCondition_ANameTheFileSystemDoesNotTakeCostsNoEncode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config, string)
	}{{"beside the source", nil}, {"scratch_dir", intoScratch}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHostRig(t, strings.Repeat("n", 246)+".mkv", tc.mutate)
			files := listDir(t, r.root)
			for range 2 {
				r.pass(t)
				r.skipped(t, SkipNameTooLong)
			}
			if encoded(r.rec, r.src) || !equalStrings(listDir(t, r.root), files) {
				t.Errorf("an encode was paid for, or the folder was touched: %v", listDir(t, r.root))
			}
		})
	}
}

// A film holdfast may not read is the same mistake as a folder it may not write to: no verdict on
// the film, and the first pass after the permission is corrected takes it. A plan says the same.
func TestHostCondition_AFilmThatCannotBeReadIsNotAFailure(t *testing.T) {
	r := newHostRig(t, "film.mkv", nil)
	if os.Geteuid() == 0 {
		t.Skip("root may read any file")
	}
	if err := os.Chmod(r.src, 0); err != nil {
		t.Fatal(err)
	}
	r.pass(t)
	if row, ok := ledgerRowFor(t, r.ts, r.src); !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipNoPermission || row.FailCount != 0 {
		t.Fatalf("row = %s %q with %d failure(s) (found %v), want skipped %q with none",
			row.Status, row.Outcome.Reason, row.FailCount, ok, SkipNoPermission)
	}
	if pf := r.eng.planFile(context.Background(), r.src, r.ts, r.eng.Probe.VideoProps, new(int)); pf.Guard != SkipNoPermission {
		t.Errorf("the plan reports %+v", pf)
	}
	if err := os.Chmod(r.src, 0o644); err != nil {
		t.Fatal(err)
	}
	r.swapped(t)
}

// What changes while a job runs is met as an error, wherever the job is by then. It is not held
// against the film, and the next pass, which now sees it coming, pays for no second encode. Nor do
// the passes of the next process: a `holdfast run` on a timer is one each time.
func TestHostCondition_DuringTheJobIsNotHeldAgainstTheFilm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config, string)
		during func(t *testing.T, r *hostRig)
		clear  func(t *testing.T, r *hostRig)
		guard  string
	}{
		{"the folder, at the encode", nil,
			func(t *testing.T, r *hostRig) { r.rec.before = func(string, string) { locked(t, r.root) } }, unlockRoot, SkipNoPermission},
		{"the folder, at the copy back", intoScratch,
			func(t *testing.T, r *hostRig) { r.rec.after = func(string, string) { locked(t, r.root) } }, unlockRoot, SkipNoPermission},
		{"the folder, at the swap", nil,
			func(t *testing.T, r *hostRig) { r.rec.after = func(string, string) { locked(t, r.root) } }, unlockRoot, SkipNoPermission},
		{"the disk, at the encode", nil, func(t *testing.T, r *hostRig) {
			r.eng.Enc = EncoderFunc(func(ctx context.Context, in, out string, props *probe.VideoProps) error {
				r.eng.freeBytes = func(string) (uint64, error) { return 0, nil }
				return onAFullDisk(ctx, r, in, out, props)
			})
		}, makeRoom, SkipNoRoom},
		{"the disk, at the copy back", intoScratch, fullBesideTheFilm, makeRoom, SkipNoRoom},
		{"the disk, at the flush", nil, fullBesideTheFilm, makeRoom, SkipNoRoom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root may write to any folder")
			}
			r := newHostRig(t, "film.mkv", tc.mutate)
			tc.during(t, r)
			r.pass(t)
			r.skipped(t, tc.guard)
			// The same condition, met by the next passes: no encode.
			for range 2 {
				r.eng.Enc = EncoderFunc(func(context.Context, string, string, *probe.VideoProps) error {
					t.Error("another encode was paid for")
					return errors.New("not to be reached")
				})
				r.pass(t)
				r.skipped(t, tc.guard)
				r.restarted()
			}
			r.rec.before, r.rec.after = nil, nil
			r.eng.Enc = r.rec
			tc.clear(t, r)
			r.swapped(t)
			// Nobody can take a file out of a locked folder, and the sweep keeps an encode that is finished.
			kept := tempPath(r.root, "film", "mkv", 0)
			if left := listDir(t, r.root); len(left) != 1 && (tc.name != "the folder, at the swap" || len(left) != 2 || !exists(kept)) {
				t.Errorf("the folder holds %v", left)
			}
		})
	}
}

func unlockRoot(t *testing.T, r *hostRig) {
	if err := os.Chmod(r.root, 0o755); err != nil {
		t.Fatal(err)
	}
}

func makeRoom(_ *testing.T, r *hostRig) { r.eng.freeBytes, r.eng.fsyncPath = nil, nil }

// fullBesideTheFilm is a disk that fills up under the finished encode: the flush says so, and from
// then on the free space does. With a scratch_dir only the library's disk is full.
func fullBesideTheFilm(_ *testing.T, r *hostRig) {
	r.eng.fsyncPath = func(p string) error {
		if filepath.Dir(p) != r.root || p == r.root {
			return fsyncPath(p)
		}
		r.eng.freeBytes = func(dir string) (uint64, error) {
			if dir == r.scratch {
				return 1 << 50, nil
			}
			return 1000, nil
		}
		return &os.PathError{Op: "sync", Path: p, Err: syscall.ENOSPC}
	}
}

// onAFullDisk is the real encode, written to a device that has no room: the exit status it ends
// with is the pinned ffmpeg's own.
func onAFullDisk(ctx context.Context, r *hostRig, in, out string, props *probe.VideoProps) error {
	if err := os.Symlink("/dev/full", out); err != nil {
		return err
	}
	return r.rec.enc.Encode(ctx, in, out, props)
}

// A refusal the checks before the encode do not see stays the failure it was. A skip would be
// asked again on every scan, and every scan would pay for the encode again.
func TestHostCondition_ARefusalNobodySeesComingIsStillCounted(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"the folder can be written", &os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}},
		{"the disk has room", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}},
		{"it is only in the text", errors.New("ffmpeg encode: exit status 1: No space left on device")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newHostRig(t, "film.mkv", nil)
			r.eng.Enc = EncoderFunc(func(context.Context, string, string, *probe.VideoProps) error { return tc.err })
			r.pass(t)
			row, ok := ledgerRowFor(t, r.ts, r.src)
			if !ok || row.Status != store.Failed || row.FailCount != 1 || !strings.Contains(row.Outcome.Reason, tc.err.Error()) {
				t.Errorf("row = %s %q with %d failure(s) (found %v), want failed with one", row.Status, row.Outcome.Reason, row.FailCount, ok)
			}
		})
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}
