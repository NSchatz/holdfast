package engine

// EXPERIMENT ONLY (find-ledger). Never pushed.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

func labLog() (*slog.Logger, *bytes.Buffer) {
	var b bytes.Buffer
	return slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelWarn})), &b
}

// A swap that lands while the playback poll's RecordSwaps holds the ledger's one connection, on a
// ledger of 290,000 rows (LAB_BIG_LEDGER is a copy of it).
func TestLab_SwapWhileTheLedgerIsBusyWithItsOwnPoll(t *testing.T) {
	big := os.Getenv("LAB_BIG_LEDGER")
	if big == "" {
		t.Skip("no big ledger")
	}
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	src := filepath.Join(d, "movie.mkv")
	mkH264(t, ffmpeg, src, "8M")
	path := filepath.Join(t.TempDir(), "jobs.db")
	in, err := os.Open(big)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := os.Create(path)
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The state of a daemon that has polled before.
	t0 := time.Now()
	if _, _, err := st.RecordSwaps(context.Background(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	t.Logf("first poll's RecordSwaps: %s", time.Since(t0))

	cfg := baseCfg(d)
	cfg.UndoWindowHours = 24
	prober := probe.New(ffmpeg, ffprobe)
	log, lines := labLog()
	eng := New(cfg, prober, FFmpegEncoder{FFmpeg: ffmpeg, Cfg: cfg, Probe: prober}, st, log)
	poll := make(chan time.Duration, 1)
	eng.renameFn = func(oldpath, newpath string) error {
		go func() {
			t := time.Now()
			_, _, _ = st.RecordSwaps(context.Background(), time.Now().Unix())
			poll <- time.Since(t)
		}()
		time.Sleep(200 * time.Millisecond)
		return os.Rename(oldpath, newpath)
	}
	if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
		t.Fatal(err)
	}
	t.Logf("the poll's RecordSwaps, nothing new to record: %s", <-poll)
	recs, err := st.LiveRetentionsAt(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	status, _, found, err := st.Get(context.Background(), src, probe.Fingerprint(src))
	t.Logf("undo records of the film: %d; row of what is at its path now: %q found=%v err=%v", len(recs), status, found, err)
	links, _ := filepath.Glob(filepath.Join(d, ".holdfast-undo", "*"))
	t.Logf("originals on disk: %d", len(links))
	for _, l := range strings.Split(lines.String(), "\n") {
		t.Log(l)
	}
}

// ghost rows: a dry run, then the files go away or are replaced, then live passes with retention on.
func TestLab_GhostRowsStayPending(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	for _, n := range []string{"a.mkv", "b.mkv", "keep.mkv"} {
		mkH264(t, ffmpeg, filepath.Join(d, n), "8M")
	}
	eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.DryRun = true })
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	// One job of a killed daemon, on a file that is then renamed.
	mkH264(t, ffmpeg, filepath.Join(d, "c.mkv"), "8M")
	c := filepath.Join(d, "c.mkv")
	if ok, err := ts.Claim(context.Background(), c, probe.Fingerprint(c), "w0", 3, store.DecisionInputs{}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv"} {
		if err := os.Remove(filepath.Join(d, n)); err != nil {
			t.Fatal(err)
		}
	}
	live, _ := buildEngineAndStore(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.HistoryRetentionRows = 1 })
	live.Store = ts
	for i := 0; i < 3; i++ {
		if err := live.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	sum, _ := ts.Summary(context.Background())
	t.Logf("ledger after three live passes over a library that holds ONE finished file: %v", sum)
	t.Logf("reported: %v", store.ReportedCounts(sum, true))
	tot, _ := ts.RootTotals(context.Background())
	t.Logf("sizing: %+v", tot)
}

// the ledger refuses every write from the encode on.
func TestLab_LedgerFullAtTheSwap(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, base := range []string{"movie.mkv", "movie.mp4"} {
		t.Run(base, func(t *testing.T) {
			d := t.TempDir()
			src := filepath.Join(d, base)
			mkH264(t, ffmpeg, src, "8M")
			eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, d, nil, func(c *config.Config) { c.UndoWindowHours = 24 })
			log, lines := labLog()
			eng.Log = log
			eng.renameFn = func(oldpath, newpath string) error {
				ts.LabQueryOnly(true)
				return os.Rename(oldpath, newpath)
			}
			err := eng.ProcessFile(context.Background(), "w0", src)
			t.Logf("ProcessFile: %v", err)
			ts.LabQueryOnly(false)
			for i := 0; i < 2; i++ {
				eng.renameFn = nil
				if err := eng.RunOneshot(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			ents := ""
			_ = filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
				if !e.IsDir() {
					ents += " " + strings.TrimPrefix(p, d)
				}
				return nil
			})
			t.Logf("on disk: %s", ents)
			rows, _ := ts.List(context.Background(), nil, 0)
			for _, r := range rows {
				t.Logf("row %s %s %s %q", filepath.Base(r.Path), r.Fingerprint, r.Status, r.Outcome.Reason)
			}
			recs, _ := ts.ListRetained(context.Background())
			t.Logf("undo records: %d", len(recs))
			for _, l := range strings.Split(lines.String(), "\n") {
				t.Log(l)
			}
		})
	}
}
