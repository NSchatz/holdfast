package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// An original is never deleted unless its copy is there. The files here are plain ones: a release
// reads names, sizes and times.

const newBytes = 100

// film records an expired retention of an original at source whose copy, of newBytes, is at
// swapped, both under the library root.
func (f *retainFixture) film(t *testing.T, source, swapped string, ago time.Duration) store.Retained {
	t.Helper()
	at := f.now.Add(-ago)
	r := store.Retained{SourcePath: filepath.Join(f.root, source), SwappedPath: filepath.Join(f.root, swapped), SourceBytes: 300,
		RetainedAt: at.Unix(), ExpiresAt: at.Add(time.Hour).Unix()}
	r.RetainedPath = retainedPathFor(r.SourcePath, "300-1700000000")
	put(t, r.RetainedPath, 300)
	put(t, r.SwappedPath, newBytes)
	r.SwappedFingerprint = probe.Fingerprint(r.SwappedPath)
	if err := f.sql.Retain(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.sql.RecordSwaps(context.Background(), f.now.Unix()); err != nil {
		t.Fatal(err)
	}
	return r
}

// put writes size bytes to path, at a time no other file here has.
func put(t *testing.T, path string, size int) {
	t.Helper()
	// Not zeroes, which some storage keeps as a hole.
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o600)); err != nil {
		t.Fatal(err)
	}
	written(t, path, time.Unix(1_700_000_000+int64(size), 0))
}

// written sets path's time to at.
func written(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// now is what the ledger holds for r's source.
func (f *retainFixture) record(t *testing.T, r store.Retained) (store.Retained, bool) {
	t.Helper()
	got, ok, err := f.sql.GetRetained(context.Background(), r.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	return got, ok
}

func windowOnly(root string) config.Config { return undoCfg(root, 1) }

func TestReleaseCopy_AnOriginalGoesOnlyWhileItsCopyIsThere(t *testing.T) {
	const released, left = store.KeptReason("released"), store.KeptReason("")
	cases := []struct {
		name   string
		change func(t *testing.T, r *store.Retained)
		want   store.KeptReason
	}{
		{"the copy", func(*testing.T, *store.Retained) {}, released},
		{"a larger version", func(t *testing.T, r *store.Retained) { put(t, r.SwappedPath, 4*newBytes) }, released},
		{"nine tenths of it", func(t *testing.T, r *store.Retained) { put(t, r.SwappedPath, 90) }, released},
		{"less than nine tenths", func(t *testing.T, r *store.Retained) { put(t, r.SwappedPath, 89) }, store.KeptCopyDamaged},
		{"an empty file", func(t *testing.T, r *store.Retained) { put(t, r.SwappedPath, 0) }, store.KeptCopyDamaged},
		{"nothing", func(t *testing.T, r *store.Retained) { remove(t, r.SwappedPath) }, store.KeptCopyMissing},
		{"a folder", func(t *testing.T, r *store.Retained) {
			remove(t, r.SwappedPath)
			put(t, filepath.Join(r.SwappedPath, "x"), newBytes)
		}, store.KeptCopyMissing},
		{"a link to the original itself", func(t *testing.T, r *store.Retained) {
			remove(t, r.SwappedPath)
			if err := os.Symlink(r.RetainedPath, r.SwappedPath); err != nil {
				t.Fatal(err)
			}
		}, store.KeptCopyMissing},
		{"the copy under a new name", func(t *testing.T, r *store.Retained) {
			if err := os.Rename(r.SwappedPath, filepath.Join(filepath.Dir(r.SwappedPath), "Film (2020).mkv")); err != nil {
				t.Fatal(err)
			}
		}, released},
		{"another film beside it", func(t *testing.T, r *store.Retained) {
			remove(t, r.SwappedPath)
			put(t, filepath.Join(filepath.Dir(r.SwappedPath), "other.mkv"), newBytes+1)
		}, store.KeptCopyMissing},
		{"a path nobody can read", func(t *testing.T, r *store.Retained) {
			remove(t, r.SwappedPath)
			if err := os.Symlink(r.SwappedPath, r.SwappedPath); err != nil {
				t.Fatal(err)
			}
		}, left},
	}
	for _, by := range []struct {
		name string
		cfg  func(string) config.Config
		ago  time.Duration
		play bool
	}{
		{"window", windowOnly, 2 * time.Hour, false},
		{"playback", retainCfg, 2 * time.Hour, true},
		{"ceiling", retainCfg, (retainCeiling + 1) * time.Hour, false},
		{"floor", func(root string) config.Config { c := retainCfg(root); c.UndoRetainMinFreeGB = 1; return c }, 2 * time.Hour, false},
	} {
		for _, inPlace := range []bool{true, false} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s, in place=%v, %s", by.name, inPlace, tc.name), func(t *testing.T) {
					f := newRetainFixture(t, by.cfg)
					f.u.freeBytes = func(string) (uint64, error) { return 0, nil }
					f.u.fsID = func(string) (string, error) { return "one", nil }
					source := "film.mkv"
					if !inPlace {
						source = "film.avi"
					}
					r := f.film(t, source, "film.mkv", by.ago)
					if by.play {
						f.play(t, r, 0.95, "tv")
					}
					tc.change(t, &r)
					if held, gone := f.u.HeldBack(r); (held == "") != (tc.want == released) || gone {
						t.Errorf("held back by %q, original gone %v; want nothing only where the original goes", held, gone)
					}
					rep := f.u.ReleaseExpired(context.Background())
					got, live := f.record(t, r)
					if tc.want == released {
						if live || exists(r.RetainedPath) || rep.Released != 1 {
							t.Errorf("record %v, original there %v, report %+v; want it released", live, exists(r.RetainedPath), rep)
						}
						return
					}
					if !live || !exists(r.RetainedPath) || rep.Released != 0 {
						t.Fatalf("record %v, original there %v, report %+v; the last copy was released", live, exists(r.RetainedPath), rep)
					}
					if got.Kept() != tc.want || (tc.want == left && got.ExpiresAt != r.ExpiresAt) {
						t.Errorf("kept for %q until %d, want %q", got.Kept(), got.ExpiresAt, tc.want)
					}
					if n := map[bool]int{true: 0, false: 1}[tc.want == left]; rep.KeptWithoutCopy != n {
						t.Errorf("%d reported kept, want %d", rep.KeptWithoutCopy, n)
					}
				})
			}
		}
	}
}

// A file somebody is still writing is no copy yet, however large, and no damage either, however
// small. The file holdfast swapped in needs no age.
func TestReleaseCopy_ANewFileIsLeftUntilItHasSettled(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		age  time.Duration
		goes bool
		kept store.KeptReason
	}{
		{"whole, written now", newBytes, 0, false, ""},
		{"whole, just under an hour", newBytes, time.Hour - time.Second, false, ""},
		{"whole, an hour old", newBytes, time.Hour, true, ""},
		{"whole, by a clock that is ahead", newBytes, time.Second - time.Hour, false, ""},
		{"whole, dated far ahead", newBytes, -time.Hour, true, ""},
		{"short, written now", 1, 0, false, ""},
		{"empty, written now", 0, 0, false, ""},
		{"short, an hour old", 1, time.Hour, false, store.KeptCopyDamaged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			put(t, r.SwappedPath, tc.size)
			written(t, r.SwappedPath, f.now.Add(-tc.age))
			before, _ := f.record(t, r)
			for range 2 {
				f.logs.Reset()
				f.u.ReleaseExpired(context.Background())
			}
			got, live := f.record(t, r)
			if live == tc.goes || exists(r.RetainedPath) == tc.goes {
				t.Fatalf("record %v, original there %v; want released = %v", live, exists(r.RetainedPath), tc.goes)
			}
			if !tc.goes && (got.Kept() != tc.kept || (tc.kept == "" && got != before)) {
				t.Errorf("the record is %+v, want it kept for %q, and as it was where that is nothing", got, tc.kept)
			}
			if strings.Contains(f.logs.String(), `"level":"WARN"`) {
				t.Errorf("the second pass warns:\n%s", f.logs)
			}
		})
	}
	t.Run("the copy itself, written now", func(t *testing.T) {
		f := newRetainFixture(t, windowOnly)
		r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
		written(t, r.SwappedPath, f.now)
		r.SwappedFingerprint = probe.Fingerprint(r.SwappedPath)
		if err := f.sql.Retain(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		if f.u.ReleaseExpired(context.Background()); exists(r.RetainedPath) {
			t.Error("the original waits although its copy is there")
		}
	})
	t.Run("in the place of a lost copy", func(t *testing.T) {
		f := newRetainFixture(t, windowOnly)
		r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
		remove(t, r.SwappedPath)
		f.u.ReleaseExpired(context.Background())
		put(t, r.SwappedPath, newBytes+1)
		written(t, r.SwappedPath, f.now)
		rep := f.u.ReleaseExpired(context.Background())
		if got, _ := f.record(t, r); got.Kept() != store.KeptCopyMissing || rep.KeptWithoutCopy != 1 {
			t.Errorf("record %+v, report %+v; want it kept as it was", got, rep)
		}
	})
}

// The file beside the path has to be the copy: not the original by another name, which goes with
// it, nor an entry that holds no film.
func TestReleaseCopy_WhatLiesBesideThePathMustBeAFileOfItsOwn(t *testing.T) {
	for name, make := range map[string]func(r store.Retained, beside string) error{
		"the original's own inode": func(r store.Retained, beside string) error { return os.Link(r.RetainedPath, beside) },
		"a link that is no file":   func(_ store.Retained, beside string) error { return os.Symlink("nowhere", beside) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			remove(t, r.SwappedPath)
			beside := filepath.Join(f.root, "beside.mkv")
			if err := make(r, beside); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(beside)
			if err != nil {
				t.Fatal(err)
			}
			r.SwappedFingerprint = probe.AttributesOf(fi).String()
			if err := f.sql.Retain(context.Background(), r); err != nil {
				t.Fatal(err)
			}
			f.u.ReleaseExpired(context.Background())
			if got, _ := f.record(t, r); got.Kept() != store.KeptCopyMissing || !exists(r.RetainedPath) {
				t.Errorf("record %+v, original there %v; want it kept", got, exists(r.RetainedPath))
			}
		})
	}
}

// A copy whose size the ledger does not know is no copy anybody checked.
func TestReleaseCopy_AnUnknownSizeProvesNothing(t *testing.T) {
	for _, fp := range []string{"0:0", "", "x:1", "-5:1"} {
		if !tooSmall(1000, fp) {
			t.Errorf("a file was taken for a version of a copy recorded as %q", fp)
		}
	}
}

// The warning comes when the state changes, not on each pass, in this process or the next.
func TestReleaseCopy_AKeptOriginalIsSaidOnce(t *testing.T) {
	f := newRetainFixture(t, windowOnly)
	r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
	pass := func(what string, warnings int, kept store.KeptReason) {
		t.Helper()
		f.logs.Reset()
		u := NewUndoWindow(f.u.Cfg, f.st, f.u.Log) // as after a restart
		u.now = f.u.now
		u.ReleaseExpired(context.Background())
		if n := strings.Count(f.logs.String(), `"level":"WARN"`); n != warnings {
			t.Errorf("%s: %d warning(s), want %d:\n%s", what, n, warnings, f.logs)
		}
		if warnings == 1 && (!strings.Contains(f.logs.String(), r.RetainedPath) || !strings.Contains(f.logs.String(), "holdfast restore")) {
			t.Errorf("%s: the warning does not say where the original is and what to do:\n%s", what, f.logs)
		}
		if got, ok := f.record(t, r); !ok || got.Kept() != kept || !exists(r.RetainedPath) {
			t.Fatalf("%s: record %+v (live %v), original there %v; want it kept for %q", what, got, ok, exists(r.RetainedPath), kept)
		}
	}
	remove(t, r.SwappedPath)
	pass("lost", 1, store.KeptCopyMissing)
	pass("still lost", 0, store.KeptCopyMissing)
	put(t, r.SwappedPath, 0)
	pass("a stub came", 1, store.KeptCopyDamaged)
	pass("still a stub", 0, store.KeptCopyDamaged)
	put(t, r.SwappedPath, newBytes)
	pass("it is back", 0, "")
	f.u.ReleaseExpired(context.Background())
	if _, ok := f.record(t, r); ok || exists(r.RetainedPath) {
		t.Error("the original was not released once its copy was back")
	}
}

// The claim is a ledger write between the first look and the removal.
func TestReleaseCopy_ACopyLostDuringTheReleaseKeepsTheOriginal(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(t *testing.T, path string)
		kept store.KeptReason
	}{
		"gone": {remove, store.KeptCopyMissing},
		"unreadable": {func(t *testing.T, path string) {
			remove(t, path)
			if err := os.Symlink(path, path); err != nil {
				t.Fatal(err)
			}
		}, ""},
		"being replaced": {func(t *testing.T, path string) {
			put(t, path, newBytes+1)
			written(t, path, time.Unix(1_800_000_000, 0)) // the fixture's now
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			f.u.Store = claiming{f.st, func() { tc.lose(t, r.SwappedPath) }}
			f.u.ReleaseExpired(context.Background())
			got, ok := f.record(t, r)
			if !ok || !exists(r.RetainedPath) {
				t.Fatal("the last copy was released")
			}
			if got.Kept() != tc.kept || (tc.kept == "" && got.ExpiresAt != r.ExpiresAt) {
				t.Errorf("expiry %d, kept for %q; want %q, and no claim left behind", got.ExpiresAt, got.Kept(), tc.kept)
			}
		})
	}
}

// Storage that is away says nothing about the copy. A folder that holds nothing but the original
// does: the original was just read there.
func TestReleaseCopy_OnlyPresentStorageShowsThatACopyIsGone(t *testing.T) {
	f := newStorageFixture(t, 1)
	r := f.retain(t, f.nas, "film.dat")
	remove(t, r.SwappedPath)
	f.disks[f.nas] = "another-disk"
	f.eng.ReleaseExpired(context.Background())
	if got, ok, err := f.ts.GetRetained(context.Background(), r.SourcePath); err != nil || !ok || got.ExpiresAt != r.ExpiresAt || !exists(r.RetainedPath) {
		t.Errorf("record %+v (live %v, %v); want it as it was while the storage is away", got, ok, err)
	}

	f = newStorageFixture(t, 1)
	r = f.retain(t, filepath.Join(f.dir, "Film (2020)"), "film.dat")
	remove(t, r.SwappedPath)
	f.eng.ReleaseExpired(context.Background())
	if got, _, err := f.ts.GetRetained(context.Background(), r.SourcePath); err != nil || got.Kept() != store.KeptCopyMissing || !exists(r.RetainedPath) {
		t.Errorf("record %+v, %v; want the original kept, and said", got, err)
	}
	// A whole folder that was deleted took the original with it, as before.
	remove(t, filepath.Dir(r.SourcePath))
	if rep := f.eng.ReleaseExpired(context.Background()); rep.Unrestorable != 1 || f.hasRecord(t, r) {
		t.Errorf("report %+v, record there %v; want the record dropped", rep, f.hasRecord(t, r))
	}
}

// What somebody does about a kept original ends it.
func TestReleaseCopy_AKeptOriginalIsRestoredOrDeletedByHand(t *testing.T) {
	ctx := context.Background()
	for _, source := range []string{"film.mkv", "film.avi"} {
		t.Run("restored to "+source, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, source, "film.mkv", 2*time.Hour)
			put(t, r.SwappedPath, 1)
			f.u.ReleaseExpired(ctx)
			if _, err := f.u.Restore(ctx, r.SourcePath); !errors.Is(err, ErrSwappedFileMoved) || !exists(r.RetainedPath) {
				t.Fatalf("restore over a damaged file = %v, want it refused", err)
			}
			remove(t, r.SwappedPath)
			f.logs.Reset()
			// A sweep on either side of the move finds nothing to take, and no record to drop.
			f.u.renameFn = func(from, to string) error {
				f.u.ReleaseExpired(ctx)
				err := os.Rename(from, to)
				f.u.ReleaseExpired(ctx)
				return err
			}
			if res, err := f.u.Restore(ctx, r.SourcePath); err != nil || res.Removed != "" {
				t.Fatalf("restore = %v, and it says it removed %q; nothing was there", err, res.Removed)
			}
			f.u.ReleaseExpired(ctx)
			if got, _ := f.record(t, r); probe.FileSize(r.SourcePath) != 300 || got.RestoredAt == nil {
				t.Errorf("the original has %d bytes at its path, record %+v; want it back", probe.FileSize(r.SourcePath), got)
			}
			if strings.Contains(f.logs.String(), "could not remove the encode") {
				t.Errorf("the restore warns of a file that was gone before it:\n%s", f.logs)
			}
		})
	}
	t.Run("deleted", func(t *testing.T) {
		f := newRetainFixture(t, windowOnly)
		r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
		remove(t, r.SwappedPath)
		f.u.ReleaseExpired(ctx)
		remove(t, r.RetainedPath)
		if rep := f.u.ReleaseExpired(ctx); rep.Unrestorable != 1 {
			t.Errorf("report = %+v, want the record dropped", rep)
		}
		if _, ok := f.record(t, r); ok {
			t.Error("a record leads to an original that somebody deleted")
		}
	})
}

// Two records can lead to one link, each by another name of its folder. It goes when neither needs
// it.
func TestReleaseCopy_AnotherRecordsOriginalIsNotReleased(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change func(o *store.Retained)
		goes   bool
	}{
		"its window is open": {func(o *store.Retained) { o.ExpiresAt += 24 * 3600 }, false},
		"its copy is gone":   {func(o *store.Retained) { o.SwappedPath += ".gone" }, false},
		"it has expired too": {func(*store.Retained) {}, true},
		"it is a copy's, in another folder": {func(o *store.Retained) {
			o.ExpiresAt += 24 * 3600
			o.RetainedPath = filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(o.RetainedPath))), "seed", UndoDirName, filepath.Base(o.RetainedPath))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, filepath.Join("tv", "film.mkv"), filepath.Join("tv", "film.mkv"), 2*time.Hour)
			if err := os.Symlink(filepath.Join(f.root, "tv"), filepath.Join(f.root, "a")); err != nil {
				t.Fatal(err)
			}
			o := r
			o.SourcePath = filepath.Join(f.root, "a", "film.mkv")
			o.SwappedPath, o.RetainedPath = o.SourcePath, filepath.Join(f.root, "a", UndoDirName, filepath.Base(r.RetainedPath))
			o.SwappedFingerprint = "100:1" // not the file's, so nothing beside it is taken for this one's
			tc.change(&o)
			if err := f.sql.Retain(ctx, o); err != nil {
				t.Fatal(err)
			}
			if _, err := f.u.List(ctx); err != nil {
				t.Fatal(err)
			}
			if held, gone := f.u.HeldBack(r); (held == "") != tc.goes || gone {
				t.Errorf("held back by %q, original gone %v; want nothing only where the original goes", held, gone)
			}
			f.u.ReleaseExpired(ctx)
			if exists(r.RetainedPath) == tc.goes {
				t.Errorf("the original is there = %v, want %v", exists(r.RetainedPath), !tc.goes)
			}
		})
	}
}

// A job that takes a kept original's link again gives its record a window, as it does an expired
// one, so that no sweep ends the keeping and releases the link under the job's feet.
func TestReleaseCopy_AJobGivesAKeptRecordAWindow(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, _, rec := r.expired(t, 30*time.Hour)
	rec.ExpiresAt = store.KeptCopyMissing.Expiry()
	if err := r.ts.Retain(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.undo().retain(context.Background(), src, probe.Fingerprint(src)); err != nil {
		t.Fatal(err)
	}
	left := time.Until(time.Unix(onlyRetained(t, r.ts).ExpiresAt, 0))
	if left < 23*time.Hour || left > 25*time.Hour {
		t.Errorf("the record has %v left, want this swap's window", left)
	}
}

// The far expiry stands for a reason, and is no date for anybody to read.
func TestReleaseCopy_TheReasonIsShown(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	rec := store.Retained{SourcePath: "/gone/film.mkv", SwappedPath: "/gone/film.mkv", RetainedPath: "/gone/.holdfast-undo/x", RetainedAt: 1,
		ExpiresAt: store.KeptCopyDamaged.Expiry()}
	if said := fmt.Sprint(r.eng.heldArgs("/f", &rec)...); !strings.Contains(said, "kept: copy-damaged") || strings.Contains(said, "nothing to do") {
		t.Errorf("a file that waits: %s", said)
	}
	if said := folderOutOfSight(rec).Error(); !strings.Contains(said, "is kept") || strings.Contains(said, utc(rec.ExpiresAt)) {
		t.Errorf("a folder out of sight: %s", said)
	}
}

// A file that is deleted while a program has it open keeps its size and time under a name the file
// system gives it, until that program closes it.
func TestReleaseCopy_ADeletedFileThatIsStillOpenIsNoCopy(t *testing.T) {
	for _, hidden := range []string{".nfs000000000012d68700000001", ".fuse_hidden0000001f00000002", ".__smbfile_silly1", "cifs1f"} {
		t.Run(hidden, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			if err := os.Rename(r.SwappedPath, filepath.Join(f.root, hidden)); err != nil {
				t.Fatal(err)
			}
			f.u.ReleaseExpired(context.Background())
			if got, _ := f.record(t, r); got.Kept() != store.KeptCopyMissing || !exists(r.RetainedPath) {
				t.Errorf("record %+v, original there %v; want it kept", got, exists(r.RetainedPath))
			}
		})
	}
}

// sized is a file of size bytes of which the storage says it holds held.
type sized struct {
	os.FileInfo
	size, held int64
}

func (s sized) Size() int64 { return s.size }
func (s sized) Sys() any    { return &syscall.Stat_t{Blocks: s.held / 512} }

// What storage says it holds of a file is read by what it says of the original, which is whole.
func TestReleaseCopy_LittleIsMeasuredByTheOriginal(t *testing.T) {
	const gb = 1 << 30
	for name, tc := range map[string]struct {
		original, file sized
		little         bool
	}{
		"both whole":                 {sized{size: 40 * gb, held: 40 * gb}, sized{size: 8 * gb, held: 8 * gb}, false},
		"nothing of it":              {sized{size: 40 * gb, held: 40 * gb}, sized{size: 8 * gb}, true},
		"half of it":                 {sized{size: 40 * gb, held: 40 * gb}, sized{size: 8 * gb, held: 4 * gb}, false},
		"just under half":            {sized{size: 40 * gb, held: 40 * gb}, sized{size: 8 * gb, held: 4*gb - 512}, true},
		"parity storage counts less": {sized{size: 40 * gb, held: 34 * gb}, sized{size: 8 * gb, held: 6 * gb}, false},
		"compressed to a quarter, as the original was": {sized{size: 40 * gb, held: 10 * gb}, sized{size: 8 * gb, held: 2 * gb}, false},
		"a tenth, where the original was a quarter":    {sized{size: 40 * gb, held: 10 * gb}, sized{size: 10 * gb, held: gb}, true},
		"a sparse original, a whole file":              {sized{size: 40 * gb, held: gb}, sized{size: 8 * gb, held: 8 * gb}, false},
		"a sparse original, nothing of the file":       {sized{size: 40 * gb, held: gb}, sized{size: 8 * gb}, true},
		"storage that counts nothing":                  {sized{size: 40 * gb}, sized{size: 8 * gb}, false},
		"small files, which take whole blocks":         {sized{size: 300, held: 4096}, sized{size: 4000, held: 4096}, false},
	} {
		if got := thin(tc.file, tc.original); got != tc.little {
			t.Errorf("%s: little = %v, want %v", name, got, tc.little)
		}
	}
}

// Storage says where the data of a file is, or that it cannot tell.
func TestReleaseCopy_OnlyDataFillsAFile(t *testing.T) {
	const size = 100
	pieces := func(ps ...[2]int64) func(int64, int) (int64, error) {
		return func(at int64, whence int) (int64, error) {
			for _, p := range ps {
				switch {
				case at >= p[1]:
				case whence == unix.SEEK_DATA:
					return max(at, p[0]), nil
				case at >= p[0]:
					return p[1], nil
				}
			}
			return 0, syscall.ENXIO
		}
	}
	fails := func(err error) func(int64, int) (int64, error) {
		return func(int64, int) (int64, error) { return 0, &os.PathError{Op: "seek", Path: "film.mkv", Err: err} }
	}
	for name, tc := range map[string]struct {
		seek func(int64, int) (int64, error)
		want float64
		err  error
	}{
		"all of it":                    {pieces([2]int64{0, size}), 1, nil},
		"none of it":                   {pieces(), 0, nil},
		"the start":                    {pieces([2]int64{0, 25}), 0.25, nil},
		"pieces":                       {pieces([2]int64{10, 20}, [2]int64{50, size}), 0.6, nil},
		"it cannot tell":               {fails(syscall.EINVAL), 1, nil},
		"it answers with the question": {func(at int64, _ int) (int64, error) { return at, nil }, 1, nil},
		"it cannot be read":            {fails(syscall.EIO), 0, syscall.EIO},
	} {
		if got, err := filled(tc.seek, size); got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: %v filled, %v; want %v, %v", name, got, err, tc.want, tc.err)
		}
	}
}

// restoring is a ledger that calls recorded when it has the row of a restore. The original moves next.
type restoring struct {
	store.Store
	recorded func()
}

func (s restoring) RecordRestored(ctx context.Context, path, key string) error {
	err := s.Store.RecordRestored(ctx, path, key)
	s.recorded()
	return err
}

// A restore replaces and removes the file holdfast swapped in, and nothing else, whenever it came.
func TestReleaseCopy_ARestoreTouchesNothingThatArrived(t *testing.T) {
	ctx := context.Background()
	atCopy := func(r store.Retained) string { return r.SwappedPath }
	atOriginal := func(r store.Retained) string { return r.SourcePath }
	for _, where := range []struct {
		name, source string
		path         func(store.Retained) string
		goesOn       bool // where what arrived meanwhile is in nobody's way
	}{
		{"in place", "film.mkv", atCopy, false},
		{"at the copy's path", "film.avi", atCopy, true},
		{"at the original's own path", "film.avi", atOriginal, false},
	} {
		for what, arrive := range map[string]func(path string) error{
			"a file":                    func(path string) error { return os.WriteFile(path, []byte("another film"), 0o600) },
			"a link that leads nowhere": func(path string) error { return os.Symlink("nowhere", path) },
		} {
			for _, lost := range []bool{true, false} {
				for _, meanwhile := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s, %s, copy lost=%v, meanwhile=%v", where.name, what, lost, meanwhile), func(t *testing.T) {
						f := newRetainFixture(t, windowOnly)
						r := f.film(t, where.source, "film.mkv", 2*time.Hour)
						if lost {
							remove(t, r.SwappedPath)
						}
						path := where.path(r)
						var came os.FileInfo
						comes := func() {
							remove(t, path)
							err := arrive(path)
							if came, _ = os.Lstat(path); err != nil || came == nil {
								t.Fatal(err)
							}
						}
						if meanwhile {
							f.u.Store = restoring{f.st, comes}
						} else {
							comes()
						}
						_, err := f.u.Restore(ctx, r.SourcePath)
						f.u.Store = f.st
						if is, lerr := os.Lstat(path); lerr != nil || !os.SameFile(came, is) {
							t.Fatalf("restore = %v, and what arrived is gone (%v)", err, lerr)
						}
						if goesOn := where.goesOn && meanwhile; (err == nil) != goesOn {
							t.Fatalf("restore = %v, want it to go on = %v", err, goesOn)
						}
						if err != nil {
							if !exists(r.RetainedPath) {
								t.Fatal("the restore was refused, and the original is gone")
							}
							remove(t, path)
							if _, err := f.u.Restore(ctx, r.SourcePath); err != nil {
								t.Errorf("restore with nothing in the way = %v", err)
							}
						}
						if n := probe.FileSize(r.SourcePath); n != 300 {
							t.Errorf("%d bytes at the original's path, want the original", n)
						}
					})
				}
			}
		}
	}
}

// What the warning says to do about a kept original is what works.
func TestReleaseCopy_TheAdviceWorks(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		source string
		change func(r store.Retained) error
		path   func(r store.Retained) string // what is in the way
	}{
		"nothing":   {"film.mkv", func(store.Retained) error { return nil }, nil},
		"a stub":    {"film.mkv", func(r store.Retained) error { return os.WriteFile(r.SwappedPath, nil, 0o600) }, nil},
		"a folder":  {"film.mkv", func(r store.Retained) error { return os.Mkdir(r.SwappedPath, 0o700) }, nil},
		"a link":    {"film.mkv", func(r store.Retained) error { return os.Symlink("nowhere", r.SwappedPath) }, nil},
		"the link":  {"film.mkv", func(r store.Retained) error { return os.Symlink(r.RetainedPath, r.SwappedPath) }, nil},
		"a new one": {"film.avi", func(r store.Retained) error { return os.WriteFile(r.SourcePath, nil, 0o600) }, func(r store.Retained) string { return r.SourcePath }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, tc.source, "film.mkv", 2*time.Hour)
			remove(t, r.SwappedPath)
			if err := tc.change(r); err != nil {
				t.Fatal(err)
			}
			path := r.SwappedPath
			if tc.path != nil {
				path = tc.path(r)
			}
			f.u.ReleaseExpired(ctx)
			move := strings.Contains(f.logs.String(), "move what is at "+path+" out of the way, and then put the original back")
			_, err := f.u.Restore(ctx, r.SourcePath)
			if (err != nil) != move || (err != nil) != (name != "nothing") {
				t.Fatalf("restore = %v, told to move something first = %v:\n%s", err, move, f.logs)
			}
			if err == nil {
				return
			}
			remove(t, path)
			if _, err := f.u.Restore(ctx, r.SourcePath); err != nil {
				t.Errorf("restore after what the warning says = %v", err)
			}
		})
	}
}

// Storage that ignores case gives the area's one file two names, and a letter can have more than two
// forms. A hard link stands in for the second name.
func TestReleaseCopy_TheOtherRecordIsFoundWhateverItsCase(t *testing.T) {
	for _, names := range [][2]string{{"FILM", "film"}, {"\u039f\u0394\u039f\u03a3", "\u03bf\u03b4\u03bf\u03c2"}} {
		t.Run(names[1], func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, names[0]+".mkv", names[0]+".mkv", 2*time.Hour)
			o := r
			o.SourcePath = filepath.Join(f.root, names[1]+".mkv")
			o.SwappedPath, o.RetainedPath = o.SourcePath, retainedPathFor(o.SourcePath, "300-1700000000")
			o.ExpiresAt += 24 * 3600
			if err := errors.Join(os.Link(r.RetainedPath, o.RetainedPath), f.sql.Retain(context.Background(), o)); err != nil {
				t.Fatal(err)
			}
			f.u.ReleaseExpired(context.Background())
			if !exists(r.RetainedPath) {
				t.Error("released while the window of the entry's other record is open")
			}
		})
	}
}

// A floor that kept originals hold down is said once per pass, for the filesystem it is true of.
func TestReleaseCopy_AFloorThatNoReleaseMeetsIsSaid(t *testing.T) {
	f := newRetainFixture(t, func(root string) config.Config { c := retainCfg(root); c.UndoRetainMinFreeGB = 1; return c })
	full := true
	disk := func(path string) string { return filepath.Base(filepath.Dir(path)) }
	f.u.fsID = func(path string) (string, error) { return disk(path), nil }
	f.u.freeBytes = func(path string) (uint64, error) {
		if full && disk(path) == "full" {
			return 1<<30 - 1, nil
		}
		return 1 << 30, nil
	}
	for _, name := range []string{"full/a/a.mkv", "full/b/b.mkv", "roomy/c/c.mkv"} {
		remove(t, f.film(t, name, name, 2*time.Hour).SwappedPath)
	}
	goes := f.film(t, "full/d/d.mkv", "full/d/d.mkv", 2*time.Hour)
	for pass := 1; pass <= 3; pass++ {
		full = pass < 3
		f.logs.Reset()
		f.u.ReleaseExpired(context.Background())
		said := 0
		for _, line := range strings.Split(f.logs.String(), "\n") {
			if strings.Contains(line, "no release will change that") {
				said++
				if !strings.Contains(line, `"kept":2,"kept_bytes":600,`) || !strings.Contains(line, "holdfast restore") {
					t.Errorf("pass %d: want the two of that filesystem, their bytes and what to do: %s", pass, line)
				}
			}
		}
		if want := map[bool]int{true: 1, false: 0}[full]; said != want {
			t.Errorf("pass %d: said %d time(s), want %d:\n%s", pass, said, want, f.logs)
		}
	}
	if exists(goes.RetainedPath) {
		t.Error("the floor did not release the original whose copy is there")
	}
}

// refusing is a ledger that does not write why an original is kept: it fails with err, or, where that
// is nil, answers that the record is no longer the one that was read.
type refusing struct {
	store.Store
	err error
}

func (s refusing) SetRetentionExpiry(ctx context.Context, r store.Retained, at int64) (bool, error) {
	if (store.Retained{ExpiresAt: at}).Kept() != "" {
		return false, s.err
	}
	return s.Store.SetRetentionExpiry(ctx, r, at)
}

// An original counts as kept, and is said to be, only where the ledger holds that.
func TestReleaseCopy_KeptIsWhatTheLedgerHolds(t *testing.T) {
	locked := errors.New("database is locked")
	for _, tc := range []struct {
		name string
		err  error
		late bool // the copy goes once the release has claimed the record
	}{{"cannot be written", locked, false}, {"cannot be written after the claim", locked, true}, {"changed meanwhile", nil, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetainFixture(t, windowOnly)
			r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			lose := func() { remove(t, r.SwappedPath) }
			f.u.Store = refusing{f.st, tc.err}
			if tc.late {
				f.u.Store = claiming{f.u.Store, lose}
			} else {
				lose()
			}
			rep := f.u.ReleaseExpired(context.Background())
			if got, live := f.record(t, r); !live || got.ExpiresAt != r.ExpiresAt || rep.KeptWithoutCopy != 0 || !exists(r.RetainedPath) {
				t.Errorf("record %+v (live %v), report %+v; want the record as it was, and none reported kept", got, live, rep)
			}
			if f.warned("is kept past") || f.warned("could not") != (tc.err != nil) {
				t.Errorf("the log says it is kept, or not why it is not:\n%s", f.logs)
			}
		})
	}
}

// What cannot be listed shows nothing, and a small file at the path does not end the look beside it.
func TestReleaseCopy_TheFolderIsLookedThrough(t *testing.T) {
	t.Run("one that cannot be listed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root lists every folder")
		}
		f := newRetainFixture(t, windowOnly)
		r := f.film(t, "Film/film.mkv", "Film/film.mkv", 2*time.Hour)
		remove(t, r.SwappedPath)
		dir := filepath.Dir(r.SwappedPath)
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		rep := f.u.ReleaseExpired(context.Background())
		if got, live := f.record(t, r); !live || got.ExpiresAt != r.ExpiresAt || rep.KeptWithoutCopy != 0 {
			t.Errorf("record %+v (live %v), report %+v; want it as it was", got, live, rep)
		}
	})
	t.Run("a small file in the place of a renamed copy", func(t *testing.T) {
		f := newRetainFixture(t, windowOnly)
		r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
		if err := os.Rename(r.SwappedPath, filepath.Join(f.root, "Film (2020).mkv")); err != nil {
			t.Fatal(err)
		}
		put(t, r.SwappedPath, 1)
		if rep := f.u.ReleaseExpired(context.Background()); rep.Released != 1 || exists(r.RetainedPath) {
			t.Errorf("report %+v; want it released, with its copy beside the path", rep)
		}
	})
}

// A folder the scan leaves out is on storage that is there. One whose storage is away is waited for,
// and that is counted and said.
func TestReleaseCopy_AWaitForStorageIsSaid(t *testing.T) {
	ctx := context.Background()
	f := newStorageFixture(t, 1, func(_ *storageFixture, c *config.Config) { c.ExcludePaths = []string{"later"} })
	left := f.retain(t, filepath.Join(f.root, "later"), "film.dat")
	remove(t, left.SwappedPath)
	rep := f.eng.ReleaseExpired(ctx)
	if got, _, err := f.ts.GetRetained(ctx, left.SourcePath); err != nil || got.Kept() != store.KeptCopyMissing || rep.StorageAway != 0 {
		t.Errorf("in a folder left out: record %+v, %v, report %+v; want it kept", got, err, rep)
	}
	away := f.retain(t, f.nas, "film.dat")
	remove(t, away.SwappedPath)
	f.disks[f.nas] = "another-disk"
	if rep := f.eng.ReleaseExpired(ctx); rep.StorageAway != 1 || f.logged("WARN", awayText) != 1 {
		t.Errorf("on storage that is away: report %+v; want the wait counted, and said once:\n%s", rep, f.logs)
	}
}

// What the floor leaves for a later pass still counts as held past its window. A kept original does
// not: no playback and no ceiling releases it.
func TestReleaseCopy_TheFloorCountsWhatItLeaves(t *testing.T) {
	for name, held := range map[string]int{"a file that is new": 1, "nothing": 0} {
		t.Run(name, func(t *testing.T) {
			f := newRetainFixture(t, func(root string) config.Config { c := retainCfg(root); c.UndoRetainMinFreeGB = 1; return c })
			f.u.freeBytes = func(string) (uint64, error) { return 0, nil }
			f.u.fsID = func(string) (string, error) { return "one", nil }
			r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
			remove(t, r.SwappedPath)
			if held == 1 {
				put(t, r.SwappedPath, newBytes+1)
				written(t, r.SwappedPath, f.now)
			}
			rep := f.u.ReleaseExpired(context.Background())
			if rep.HeldPastWindow != held || rep.KeptWithoutCopy != 1-held || rep.Released != 0 || !exists(r.RetainedPath) {
				t.Errorf("report %+v; want %d held past its window, and %d kept", rep, held, 1-held)
			}
		})
	}
}

// A copy is never an empty file, whatever the record says, and nine tenths are nine tenths to the byte.
func TestReleaseCopy_TheLinesAreExact(t *testing.T) {
	f := newRetainFixture(t, windowOnly)
	r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
	put(t, r.SwappedPath, 0)
	r.SwappedFingerprint = probe.Fingerprint(r.SwappedPath)
	if err := f.sql.Retain(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if f.u.ReleaseExpired(context.Background()); !exists(r.RetainedPath) {
		t.Error("an empty file was taken for the copy, and the last copy released")
	}
	check := func(was, size int64) {
		if got, want := tooSmall(size, fmt.Sprintf("%d:1", was)), size <= 0 || 10*size < 9*was; got != want {
			t.Fatalf("%d of %d bytes: too small = %v, want %v", size, was, got, want)
		}
	}
	for was := int64(1); was < 4000; was++ {
		for size := was*9/10 - 1; size <= was*9/10+2; size++ {
			check(was, size)
		}
	}
	for _, was := range []int64{1<<33 + 7, 1<<40 + 3, 9_999_999_999, 1<<46 + 1, 123_456_789_012_345} {
		for size := was/10*9 - 3; size <= was/10*9+12; size++ {
			check(was, size)
		}
	}
}

// A claim that a dead sweep left, given back, is a window that has closed, and no claim.
func TestReleaseCopy_ADeadClaimIsGivenBackAsAClosedWindow(t *testing.T) {
	f := newRetainFixture(t, windowOnly)
	r := f.film(t, "film.mkv", "film.mkv", 2*time.Hour)
	r.ExpiresAt = -(f.now.Unix() - 3600)
	if err := f.sql.Retain(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	f.u.Store = claiming{f.st, func() { put(t, r.SwappedPath, newBytes+1); written(t, r.SwappedPath, f.now) }}
	f.u.ReleaseExpired(context.Background())
	if got, live := f.record(t, r); !live || got.BeingReleased() || got.ExpiresAt > f.now.Unix() || !exists(r.RetainedPath) {
		t.Errorf("record %+v (live %v), original there %v; want a closed window, that nobody is releasing", got, live, exists(r.RetainedPath))
	}
}

// An undo folder alone in the film's folder shows no deletion, since a bare mountpoint can hold one.
// So the film's folder goes too, as the log says, and then the record does.
func TestReleaseCopy_AnOriginalDeletedByHandTakesItsFolderAlong(t *testing.T) {
	f := newStorageFixture(t, 1)
	dir := filepath.Join(f.root, "Film (2020)")
	r := f.retain(t, dir, "film.dat")
	remove(t, r.SwappedPath)
	f.eng.ReleaseExpired(context.Background())
	if f.logged("WARN", "delete the retained original by hand, and the film's folder too if nothing else is left in it") != 1 {
		t.Errorf("the log does not say what to delete:\n%s", f.logs)
	}
	remove(t, r.RetainedPath)
	if f.eng.ReleaseExpired(context.Background()); !f.hasRecord(t, r) {
		t.Error("a folder with nothing but an undo folder was taken for a deletion")
	}
	remove(t, dir)
	if f.eng.ReleaseExpired(context.Background()); f.hasRecord(t, r) {
		t.Error("the record is still there, and nothing it speaks of is")
	}
}
