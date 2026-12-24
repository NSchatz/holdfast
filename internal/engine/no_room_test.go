package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// A job refused for want of room is SKIPPED under the mutable no-room guard, never failed:
// pass after pass - past max_failures - its row stays a skip with no failure counted, the
// encoder is never asked, and the first pass after the disk is cleared encodes and swaps it
// with nothing requeued. Both places the working file can go are covered: beside the source
// and in a scratch directory.
//
// A failed row here counted toward max_failures and parked the file, so a disk that was full
// for three scans held it out until an operator ran `requeue --failed`; that build reds on
// the first pass's status and, if that were patched alone, on the final pass's swap.
func TestNoRoom_IsASkipThatTheFirstScanWithRoomReclaims(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, mode := range []string{"beside the source", "scratch_dir"} {
		t.Run(mode, func(t *testing.T) {
			root, scratch := scratchDirs(t)
			src := filepath.Join(root, "film.mkv")
			mkH264(t, ffmpeg, src, "8M")
			size := uint64(probe.FileSize(src))
			sum := sha256f(t, src)

			eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, root, nil, func(c *config.Config) {
				if mode == "scratch_dir" {
					c.ScratchDir = scratch
				}
			})
			rec := &realEncode{enc: FFmpegEncoder{FFmpeg: ffmpeg, Cfg: eng.Cfg, Probe: eng.Probe, X265: oneFrameThread}}
			eng.Enc = rec
			avail := size - 1
			eng.freeBytes = func(string) (uint64, error) { return avail, nil }

			// More passes than max_failures allows failures: a refusal counted as one would be
			// parked by the last of them.
			passes := eng.Cfg.MaxFailures + 1
			for pass := 1; pass <= passes; pass++ {
				logs := captureLogs(eng)
				if err := eng.RunOneshot(context.Background()); err != nil {
					t.Fatalf("pass %d: RunOneshot: %v", pass, err)
				}
				refusedBeforeEncoding(t, ts, rec, logs, src, sum, fmt.Sprint(avail), fmt.Sprint(size))
			}

			// The disk is cleared: the very next pass takes the file, with nothing requeued.
			avail = 1 << 50
			if err := eng.RunOneshot(context.Background()); err != nil {
				t.Fatalf("RunOneshot with room: %v", err)
			}
			if !encoded(rec, src) {
				t.Fatalf("the first pass with room never reached the encoder: the no-room skip parked the file")
			}
			if codecOf(t, ffprobe, src) != "hevc" || !ledgerHas(t, ts, store.Done, "film.mkv") {
				t.Fatalf("the first pass with room did not swap the file (codec %q)", codecOf(t, ffprobe, src))
			}
		})
	}
}

// The margin through the real pipeline: with job_min_free_gb at 1, a source exactly the size
// of the free space - which job_min_free_gb: 0 admits (TestSourceRoom_ExactlyEnough...) - is
// skipped no-room before the encoder runs, and so is one a single byte short of the margin.
func TestNoRoom_TheMarginRefusesWhatWouldOtherwiseFit(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, tc := range []struct {
		name  string
		extra uint64 // free space beyond the source's size
	}{
		{"free space equal to the source", 0},
		{"one byte short of the margin", 1<<30 - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := scratchDirs(t)
			src := filepath.Join(root, "film.mkv")
			mkH264(t, ffmpeg, src, "8M")
			size := uint64(probe.FileSize(src))
			sum := sha256f(t, src)
			eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, root, nil, func(c *config.Config) { c.JobMinFreeGB = 1 })
			rec := &realEncode{enc: FFmpegEncoder{FFmpeg: ffmpeg, Cfg: eng.Cfg, Probe: eng.Probe, X265: oneFrameThread}}
			eng.Enc = rec
			logs := captureLogs(eng)
			avail := size + tc.extra
			eng.freeBytes = func(string) (uint64, error) { return avail, nil }
			if err := eng.RunOneshot(context.Background()); err != nil {
				t.Fatalf("RunOneshot: %v", err)
			}
			refusedBeforeEncoding(t, ts, rec, logs, src, sum, fmt.Sprint(avail), fmt.Sprint(size), fmt.Sprint(1<<30))
		})
	}
}

// The boundary, at both checks: free space equal to the source passes only with no margin,
// and with a margin M exactly size+M passes and size+M-1 is refused, naming the margin.
func TestNoRoom_TheMarginIsHonouredAtTheBoundary(t *testing.T) {
	const size = 5_000_000
	const gib = uint64(1) << 30
	for _, check := range []string{"beside the source", "scratch"} {
		for _, tc := range []struct {
			name   string
			gb     int
			avail  uint64
			admits bool
		}{
			{"no margin, free equals the source", 0, size, true},
			{"no margin, one byte short", 0, size - 1, false},
			{"1 GiB margin, free equals the source", 1, size, false},
			{"1 GiB margin, free equals source plus margin", 1, size + gib, true},
			{"1 GiB margin, one byte short of source plus margin", 1, size + gib - 1, false},
			{"3 GiB margin, free equals source plus margin", 3, size + 3*gib, true},
			{"3 GiB margin, one byte short", 3, size + 3*gib - 1, false},
		} {
			t.Run(check+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				eng := &Engine{Log: discardLogger(), Cfg: config.Config{JobMinFreeGB: tc.gb},
					freeBytes: func(string) (uint64, error) { return tc.avail, nil }}
				src := filepath.Join(dir, "film.mkv")
				var release func()
				var err error
				if check == "scratch" {
					release, err = eng.scratchRoomFor(context.Background(), dir, src, size)
				} else {
					release, err = eng.sourceRoomFor(context.Background(), dir, src, size)
				}
				if tc.admits {
					if err != nil {
						t.Fatalf("refused with %d byte(s) free, a %d-byte source and a %d GiB margin: %v",
							tc.avail, size, tc.gb, err)
					}
					if held := holdsNow(eng); len(held) != 1 || sumHeld(held) != size {
						t.Errorf("an admitted job holds %v, want only its source's %d byte(s): the margin is "+
							"left once per filesystem, not reserved per job", held, size)
					}
					release()
					return
				}
				if err == nil {
					release()
					t.Fatalf("admitted with %d byte(s) free, a %d-byte source and a %d GiB margin", tc.avail, size, tc.gb)
				}
				for _, want := range []string{fmt.Sprint(tc.avail), fmt.Sprint(size), fmt.Sprint(uint64(tc.gb) * gib), "job_min_free_gb"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the refusal does not name %q: %q", want, err)
					}
				}
				if held := holdsNow(eng); len(held) != 0 {
					t.Errorf("a refused job holds bytes: %v", held)
				}
			})
		}
	}
}

// The margin counts in the wait too: a job that fits the free space with its margin but not
// beside a sibling's reservation waits rather than eating into the margin, and one that fits
// beside it as well is admitted at once.
func TestNoRoom_TheMarginIsKeptBesideTheOtherJobsReservations(t *testing.T) {
	const size = 5_000_000
	const gib = uint64(1) << 30
	for _, tc := range []struct {
		name  string
		avail uint64
		waits bool
	}{
		{"room for both and the margin", 2*size + gib, false},
		{"one byte short of both and the margin", 2*size + gib - 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			eng := &Engine{Log: discardLogger(), Cfg: config.Config{JobMinFreeGB: 1},
				freeBytes: func(string) (uint64, error) { return tc.avail, nil },
				fsID:      func(string) (string, error) { return "fs:one", nil }}
			sibling, err := eng.sourceRoomFor(context.Background(), dir, filepath.Join(dir, "other.mkv"), size)
			if err != nil {
				t.Fatalf("the sibling's reservation: %v", err)
			}
			defer sibling()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waited := false
			eng.hookRoomWait = func(string) { waited = true; cancel() }
			release, err := eng.sourceRoomFor(ctx, dir, filepath.Join(dir, "film.mkv"), size)
			if err == nil {
				release()
			}
			if waited != tc.waits {
				t.Fatalf("waited = %v (err %v), want %v with %d byte(s) free, two %d-byte sources and a 1 GiB margin",
					waited, err, tc.waits, tc.avail, size)
			}
			if !tc.waits && err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

func sumHeld(held map[string]uint64) uint64 {
	var n uint64
	for _, v := range held {
		n += v
	}
	return n
}
