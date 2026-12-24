package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// No swap overwrites or strands a live undo record (undo_live.go). Every case takes a real
// first swap, so the record in the way is one the engine wrote, and then arrives at the same
// path a second time by one of the routes that can.

// undoRig is one library and one ledger over any number of starts of the engine.
type undoRig struct {
	root, ffmpeg, ffprobe string
	ts                    *testStore
	p                     *mountable
	mutate                func(*config.Config)

	eng  *Engine
	rec  *realEncode
	logs *lockedBuffer
}

func newUndoRig(t *testing.T, mutate func(*config.Config), dirs ...string) *undoRig {
	t.Helper()
	eng, ts, rec, p, root := storageRig(t, dirs, func(c *config.Config) {
		c.UndoWindowHours = 24
		if mutate != nil {
			mutate(c)
		}
	})
	r := &undoRig{root: root, ffmpeg: eng.Probe.FFmpeg, ffprobe: eng.Probe.FFprobe, ts: ts, p: p, mutate: mutate}
	r.eng, r.rec, r.logs = eng, rec, captureLogs(eng)
	return r
}

// restart is another process on the same ledger: a new engine, whose start walks what is
// there now, under the configuration change also makes.
func (r *undoRig) restart(t *testing.T, change func(*config.Config)) {
	t.Helper()
	cfg := baseCfg(r.root)
	cfg.UndoWindowHours = 24
	for _, m := range []func(*config.Config){r.mutate, change} {
		if m != nil {
			m(&cfg)
		}
	}
	prober := probe.New(r.ffmpeg, r.ffprobe)
	r.rec = &realEncode{enc: FFmpegEncoder{FFmpeg: r.ffmpeg, Cfg: cfg, Probe: prober}}
	r.eng = New(cfg, prober, r.rec, r.ts, discardLogger())
	r.logs = captureLogs(r.eng)
	startOver(t, r.eng, r.root, r.p)
}

func (r *undoRig) process(t *testing.T, src string) {
	t.Helper()
	if err := r.eng.ProcessFile(context.Background(), "w0", src); err != nil {
		t.Fatalf("ProcessFile(%s): %v", src, err)
	}
}

// heldOriginal is a live undo record and the bytes it promises.
type heldOriginal struct {
	record store.Retained
	sum    string
}

// swap makes a file at src, swaps it, and returns what the undo window then holds.
func (r *undoRig) swap(t *testing.T, src string) heldOriginal {
	t.Helper()
	r.rec.source(t, src)
	sum := sha256f(t, src)
	r.process(t, src)
	h := heldOriginal{record: onlyRetained(t, r.ts), sum: sum}
	if h.record.SourcePath != src || sha256f(t, h.record.RetainedPath) != sum {
		t.Fatalf("the fixture's first swap did not retain its original: %+v", h.record)
	}
	r.forget()
	return h
}

// forget clears what the encoder was asked, so a later question is about a later job.
func (r *undoRig) forget() {
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	r.rec.outs = nil
}

// replace puts another film at path, as a download or an upgrade does, and returns its bytes. Its
// noise makes it larger than the encode that was there, as an upgrade is: a much smaller file is
// taken for damage (tooSmall).
func (r *undoRig) replace(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	ff(t, r.ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi",
		"-i", "testsrc=duration=2:size=320x240:rate=10,noise=alls=30:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "1", "-pix_fmt", "yuv420p", "--", path)
	return sha256f(t, path)
}

// recordKept asserts the ledger still holds h's record exactly as the swap wrote it.
func (r *undoRig) recordKept(t *testing.T, h heldOriginal) {
	t.Helper()
	rows := retainedRows(t, r.ts)
	if !slices.ContainsFunc(rows, func(got store.Retained) bool { return got == h.record }) {
		t.Fatalf("the live undo record of an earlier original is gone or changed.\nwas: %+v\nnow: %+v", h.record, rows)
	}
}

// waits asserts the file at path was left alone behind h's record: never encoded, unchanged, and
// skipped with a reason and a log line that name the record.
func (r *undoRig) waits(t *testing.T, path, sum string, h heldOriginal) {
	t.Helper()
	r.recordKept(t, h)
	if sha256f(t, path) != sum {
		t.Fatalf("%s was replaced while a live undo record named it", path)
	}
	if encoded(r.rec, path) {
		t.Errorf("%s was encoded for a swap that could not happen", path)
	}
	r.toldAbout(t, path, h)
	r.skippedAsHeld(t, path)
	// The read-only plan says what the run did.
	pf := r.eng.planFile(context.Background(), path, r.ts, r.eng.Probe.VideoProps, new(int))
	if pf.Guard != SkipEarlierOriginalHeld {
		t.Errorf("the plan reports %s as %+v, want guard %s", path, pf, SkipEarlierOriginalHeld)
	}
}

func (r *undoRig) skippedAsHeld(t *testing.T, path string) {
	t.Helper()
	row, ok := ledgerRowFor(t, r.ts, path)
	if !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipEarlierOriginalHeld || row.FailCount != 0 {
		t.Errorf("row = %s %q, %d failure(s) (found %v), want skipped %s with none",
			row.Status, row.Outcome.Reason, row.FailCount, ok, SkipEarlierOriginalHeld)
	}
}

// toldAbout asserts the log says which record is in the way, when its window closes, where the
// original is, and what happens next.
func (r *undoRig) toldAbout(t *testing.T, path string, h heldOriginal) {
	t.Helper()
	for _, line := range jsonRecords(t, r.logs.String()) {
		if line["file"] != path || line["record"] != h.record.SourcePath {
			continue
		}
		next, _ := line["next"].(string)
		if line["retained"] == h.record.RetainedPath && next != "" &&
			line["window_closes"] == time.Unix(h.record.ExpiresAt, 0).UTC().Format(time.RFC3339) {
			return
		}
	}
	t.Errorf("no log line for %s names the record of %s, its original, when it expires and what is next:\n%s",
		path, h.record.SourcePath, r.logs.String())
}

// The ordinary route, no mount involved: inside the window somebody puts another film at the
// path of a file holdfast swapped. It waits, is said once, and is taken by the very pass that
// releases the earlier original, with nobody touching anything.
func TestUndoLive_AReplacedFileWaitsForTheEarlierOriginal(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := filepath.Join(r.root, "tv", "film.mkv")
	h := r.swap(t, src)
	newSum := r.replace(t, src)
	skips := 0
	r.eng.Observer = func(ev Event) {
		if ev.Status == store.Skipped {
			skips++
		}
	}

	for range 2 {
		if err := r.eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	r.waits(t, src, newSum, h)
	if skips != 1 {
		t.Errorf("%d skip events over two passes, want one", skips)
	}

	r.eng.undoNow = func() time.Time { return time.Unix(h.record.ExpiresAt, 0) }
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(h.record.RetainedPath) {
		t.Error("the earlier original was not released at its expiry")
	}
	next := onlyRetained(t, r.ts)
	if codecOf(t, r.ffprobe, src) != "hevc" || sha256f(t, next.RetainedPath) != newSum {
		t.Errorf("the file was not taken once the earlier original was released: %+v", next)
	}
}

// A restore ends the record too, and what is put there afterwards is an ordinary file.
func TestUndoLive_ARestoredRecordHoldsNothingBack(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := filepath.Join(r.root, "tv", "film.mkv")
	r.swap(t, src)
	if _, err := r.eng.Restore(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	newSum := r.replace(t, src)
	r.process(t, src)
	if got := onlyRetained(t, r.ts); codecOf(t, r.ffprobe, src) != "hevc" || sha256f(t, got.RetainedPath) != newSum {
		t.Errorf("a restored record held its path back: %+v", got)
	}
}

// Storage that is away takes the original with it and leaves the record. What is found at the
// path meanwhile is another file on other storage, and it may not take the record over.
func TestUndoLive_OtherStorageAtThePathKeepsTheRecord(t *testing.T) {
	for _, tc := range []struct {
		name, dir string
		lose      func(t *testing.T, r *undoRig, dir string) (back func())
	}{
		{"a restart while the storage was away", "tv", func(t *testing.T, r *undoRig, dir string) func() {
			_, unmount := r.p.hide(t, dir, "")
			r.restart(t, nil)
			return unmount
		}},
		{"a folder made since the start is gone and a mount is in its place", "new", func(t *testing.T, r *undoRig, dir string) func() {
			_, unmount := r.p.hide(t, dir, "ext4")
			return unmount
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			dir := filepath.Join(r.root, tc.dir)
			src := filepath.Join(dir, "film.mkv")
			h := r.swap(t, src)

			back := tc.lose(t, r, dir)
			other := r.replace(t, src)
			r.process(t, src)
			r.waits(t, src, other, h)

			back()
			if _, err := r.eng.Restore(context.Background(), src); err != nil || sha256f(t, src) != h.sum {
				t.Errorf("the original could not be restored once its storage was back: %v", err)
			}
		})
	}
}

// A copy of the very original, put back by hand while its storage is away, has the name and the
// fingerprint the record was made under. It is not the retained file, so the record stands.
func TestUndoLive_ACopyOfTheOriginalIsNotTheRetainedOriginal(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	dir := filepath.Join(r.root, "tv")
	src := filepath.Join(dir, "film.mkv")
	h := r.swap(t, src)
	kept, err := os.ReadFile(h.record.RetainedPath)
	if err != nil {
		t.Fatal(err)
	}
	was, err := os.Stat(h.record.RetainedPath)
	if err != nil {
		t.Fatal(err)
	}
	r.p.hide(t, dir, "")
	r.restart(t, nil)
	if err := errors.Join(os.WriteFile(src, kept, 0o644), os.Chtimes(src, was.ModTime(), was.ModTime())); err != nil {
		t.Fatal(err)
	}
	if retainedPathFor(src, probe.Fingerprint(src)) != h.record.RetainedPath {
		t.Fatal("the fixture needs the copy to have the original's fingerprint")
	}
	r.process(t, src)
	r.waits(t, src, h.sum, h)
}

// holdfast's own output is offered again when the configuration its row was decided under moves.
// Swapping it once more would strand the original it replaced, whichever of the record's two
// paths it is at, and whether or not the window is still open for new swaps.
func TestUndoLive_AChangedEncoderDoesNotStrandTheOriginal(t *testing.T) {
	for _, tc := range []struct {
		name, base string
		hours      int
	}{
		{"swapped in place", "film.mkv", 24},
		{"swapped into another container", "film.mp4", 24},
		{"with the window since turned off", "film.mkv", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := filepath.Join(r.root, "tv", tc.base)
			h := r.swap(t, src)
			out := h.record.SwappedPath
			sum := sha256f(t, out)

			r.restart(t, func(c *config.Config) { c.Encoder, c.Preset, c.UndoWindowHours = "svtav1", "12", tc.hours })
			r.process(t, out)

			r.recordKept(t, h)
			if sha256f(t, out) != sum || encoded(r.rec, out) {
				t.Error("the replacement was encoded again over a live undo record")
			}
			// The row of the swap is still the answer about this file.
			if !ledgerHas(t, r.ts, store.Done, filepath.Base(out)) {
				t.Error("the done row of the swap was given up for a file that is only waiting")
			}
			if _, err := r.eng.Restore(context.Background(), src); err != nil || sha256f(t, src) != h.sum {
				t.Errorf("the original can no longer be restored: %v", err)
			}
		})
	}
}

// A swap publishes to a path of its own when the container changes. Where a live record names
// that path, putting a file there takes the place its original is restored to.
func TestUndoLive_ASwapDoesNotPublishOverARecordsPath(t *testing.T) {
	r := newUndoRig(t, func(c *config.Config) { c.ContainerExt = "mp4" }, "tv")
	dir := filepath.Join(r.root, "tv")
	h := r.swap(t, filepath.Join(dir, "film.mkv")) // now film.mp4
	r.restart(t, func(c *config.Config) { c.ContainerExt = "mkv" })
	other := filepath.Join(dir, "film.avi")
	sum := r.replace(t, other)

	r.process(t, other)

	r.waits(t, other, sum, h)
	if _, err := r.eng.Restore(context.Background(), h.record.SourcePath); err != nil {
		t.Errorf("the original can no longer be restored: %v", err)
	}
}

// A record can appear while the encode runs. Nothing is linked or renamed, the encode is
// dropped, and it is no failure of the file.
func TestUndoLive_ARecordThatAppearsDuringTheEncodeStopsTheSwap(t *testing.T) {
	r := newUndoRig(t, func(c *config.Config) { c.MaxFailures = 1 }, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	sum := sha256f(t, src)
	h := heldOriginal{record: store.Retained{SourcePath: src, SwappedPath: src, RetainedPath: filepath.Join(r.root, "elsewhere"),
		SourceBytes: 1, SwappedFingerprint: "1:1", RetainedAt: 100, ExpiresAt: time.Now().Unix() + 3600}}
	r.rec.after = func(string, string) {
		if err := r.ts.Retain(context.Background(), h.record); err != nil {
			t.Error(err)
		}
		h.record = onlyRetained(t, r.ts)
	}
	r.eng.hookAfterRetain = func(string) error {
		t.Error("the original was linked for a swap that could not happen")
		return nil
	}

	r.process(t, src)

	if !encoded(r.rec, src) {
		t.Fatal("the fixture needs the encode to have run")
	}
	r.recordKept(t, h)
	if sha256f(t, src) != sum {
		t.Fatal("the source was replaced")
	}
	if got := listDir(t, filepath.Dir(src)); len(got) != 1 {
		t.Errorf("the folder holds %v, want the source alone", got)
	}
	r.toldAbout(t, src, h)
	r.skippedAsHeld(t, src)
}

// gatedStore puts a test between the engine and two answers of its ledger.
type gatedStore struct {
	store.Store
	retain func(r store.Retained) error // asked before each Retain; an error is its answer
	live   func(path string) error      // asked before each look for a live record
	claim  func(path string)            // told of each Claim before it is made
}

func (g *gatedStore) Claim(ctx context.Context, path, key, worker string, max int, in store.DecisionInputs, supersede ...string) (bool, error) {
	if g.claim != nil {
		g.claim(path)
	}
	return g.Store.Claim(ctx, path, key, worker, max, in, supersede...)
}

func (g *gatedStore) Retain(ctx context.Context, r store.Retained) error {
	if g.retain != nil {
		if err := g.retain(r); err != nil {
			return err
		}
	}
	return g.Store.Retain(ctx, r)
}

func (g *gatedStore) LiveRetentionsAt(ctx context.Context, path string) ([]store.Retained, error) {
	if g.live != nil {
		if err := g.live(path); err != nil {
			return nil, err
		}
	}
	return g.Store.LiveRetentionsAt(ctx, path)
}

// whileStopped runs first's job until gate stops it, then second's until that one waits for a
// path or is done, and lets both finish. It reports whether second's job was done while first's
// was stopped. gate puts stop, which stops only its first caller, where the case wants it;
// makeSecond runs once first is stopped.
func (r *undoRig) whileStopped(t *testing.T, first, second string, gate func(g *gatedStore, stop func()), makeSecond func()) (early bool) {
	t.Helper()
	stopped, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	g := &gatedStore{Store: r.ts}
	gate(g, func() {
		if held.CompareAndSwap(false, true) {
			close(stopped)
			<-release
		}
	})
	r.eng.Store = g
	waiting := make(chan struct{})
	r.eng.hookTargetWait = func(string) { close(waiting) }

	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- r.eng.ProcessFile(context.Background(), "w0", first) }()
	<-stopped
	makeSecond()
	go func() { secondDone <- r.eng.ProcessFile(context.Background(), "w1", second) }()
	select {
	case <-waiting:
	case err := <-secondDone:
		early = true
		secondDone <- err
	}
	close(release)
	if err := errors.Join(<-firstDone, <-secondDone); err != nil {
		t.Fatal(err)
	}
	return early
}

// atTheRecord stops a job right before it writes its undo record.
func atTheRecord(g *gatedStore, stop func()) {
	g.retain = func(store.Retained) error { stop(); return nil }
}

// Between one worker's rename and its record the ledger names nothing. A second worker with the
// next file at that path must not get from its own check to its own record in that stretch: the
// first record would then be the one the store refuses, after its swap.
func TestUndoLive_TwoWorkersAtOnePathNeverSwapAheadOfARecord(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	first := sha256f(t, src)
	var second string
	if r.whileStopped(t, src, src, atTheRecord, func() { second = r.replace(t, src) }) {
		t.Error("the second worker finished between the first one's rename and its record")
	}
	if got := onlyRetained(t, r.ts); sha256f(t, got.RetainedPath) != first {
		t.Errorf("the first original is on disk with no record: the ledger holds %+v", got)
	}
	if sha256f(t, src) != second {
		t.Error("the second file was swapped while the first original was held")
	}
	r.skippedAsHeld(t, src)
}

// The second job may only PUBLISH to the path the first one's original leaves: film.mkv goes to
// film.mp4 while film.avi goes to film.mkv. The original keeps that name until its record is
// written, and from then on the record holds the path, so the second never finds it free. It is
// stopped here on either side of the removal.
func TestUndoLive_AWorkerNeverPublishesToAPathAnOriginalIsLeaving(t *testing.T) {
	mp4, mkv := "mp4", "mkv"
	for _, tc := range []struct {
		name   string
		gate   func(g *gatedStore, stop func())
		reason string
	}{
		{"before its record", atTheRecord, SkipTargetExists},
		{"after its removal", func(g *gatedStore, stop func()) {
			g.claim = func(path string) {
				if filepath.Ext(path) == ".mp4" { // the done row, which follows the removal
					stop()
				}
			}
		}, SkipEarlierOriginalHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, func(c *config.Config) {
				c.EncodeProfiles = []config.EncodeProfile{
					{Name: "to-mp4", Match: "*.mkv", ContainerExt: &mp4},
					{Name: "to-mkv", Match: "*.avi", ContainerExt: &mkv},
				}
			}, "tv")
			dir := filepath.Join(r.root, "tv")
			src := r.rec.source(t, filepath.Join(dir, "film.mkv"))
			avi := r.rec.source(t, filepath.Join(dir, "film.avi"))
			first, second := sha256f(t, src), sha256f(t, avi)

			r.whileStopped(t, src, avi, tc.gate, func() {})
			if got := onlyRetained(t, r.ts); got.SourcePath != src || got.SwappedPath != filepath.Join(dir, "film.mp4") {
				t.Fatalf("the fixture's first swap is not the one meant: %+v", got)
			}
			if !exists(avi) || sha256f(t, avi) != second || exists(src) {
				t.Errorf("the second file was swapped to a path the first original needs: %v", listDir(t, dir))
			}
			if row, ok := ledgerRowFor(t, r.ts, avi); !ok || row.Outcome.Reason != tc.reason {
				t.Errorf("row = %s %q (found %v), want %s", row.Status, row.Outcome.Reason, ok, tc.reason)
			}
			if _, err := r.eng.Restore(context.Background(), src); err != nil || sha256f(t, src) != first {
				t.Errorf("the first original can no longer be restored: %v", err)
			}
		})
	}
}

// A ledger that cannot say whether a record exists licenses no swap, at either check.
func TestUndoLive_AnUnreadableLedgerSwapsNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answered int // looks answered before the ledger stops answering
		encodes  bool
	}{{"before the job starts", 0, false}, {"before the swap", 1, true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, func(c *config.Config) { c.MaxFailures = 1 }, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			sum := sha256f(t, src)
			looks := 0
			r.eng.Store = &gatedStore{Store: r.ts, live: func(string) error {
				if looks++; looks > tc.answered && (!tc.encodes || encoded(r.rec, src)) {
					return errors.New("disk I/O error")
				}
				return nil
			}}
			r.process(t, src)

			if sha256f(t, src) != sum || len(retainedRows(t, r.ts)) != 0 {
				t.Fatal("a file was swapped though the ledger could not be read")
			}
			if encoded(r.rec, src) != tc.encodes {
				t.Errorf("encoded = %v, want %v", !tc.encodes, tc.encodes)
			}
			if !strings.Contains(r.logs.String(), "disk I/O error") {
				t.Errorf("the log does not say why:\n%s", r.logs.String())
			}

			// Nothing was found out about the file, so nothing is said about it.
			row, ok := ledgerRowFor(t, r.ts, src)
			if ok != tc.encodes || (ok && (row.Status != store.Pending || row.Outcome.Reason != "")) {
				t.Errorf("row = %s %q (found %v), want %v, and pending with no reason", row.Status, row.Outcome.Reason, ok, tc.encodes)
			}

			r.eng.Store = r.ts
			r.process(t, src)
			if codecOf(t, r.ffprobe, src) != "hevc" {
				t.Error("the file was held out once the ledger answered again")
			}
		})
	}
}

// What an interrupted run leaves finishes as it always has. The record here names the very
// original still at its path, so the swap ends with that record brought up to date.
func TestUndoLive_ARecordOfTheFileItselfIsNotInTheWay(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	sum := sha256f(t, src)
	u, ctx := r.eng.undo(), context.Background()
	retained, err := u.retain(ctx, src, probe.Fingerprint(src))
	if err != nil {
		t.Fatal(err)
	}
	if err := u.record(ctx, src, src, retained, probe.FileSize(src)); err != nil {
		t.Fatal(err)
	}

	r.process(t, src)

	got := onlyRetained(t, r.ts)
	if codecOf(t, r.ffprobe, src) != "hevc" || got.RetainedPath != retained || sha256f(t, retained) != sum {
		t.Fatalf("the interrupted swap did not finish: %+v\n%s", got, r.logs.String())
	}
	if got.SwappedFingerprint != probe.Fingerprint(src) {
		t.Errorf("the record describes %s, not the file the swap left (%s)", got.SwappedFingerprint, probe.Fingerprint(src))
	}
}

// With the window off the swap would write no record, so that same record would be left naming a
// file that is no longer there, and its original could not be restored. It waits instead.
func TestUndoLive_ARecordOfTheFileItselfWaitsWhereNoneWouldReplaceIt(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	u, ctx := r.eng.undo(), context.Background()
	retained, err := u.retain(ctx, src, probe.Fingerprint(src))
	if err != nil {
		t.Fatal(err)
	}
	if err := u.record(ctx, src, src, retained, probe.FileSize(src)); err != nil {
		t.Fatal(err)
	}
	h := heldOriginal{record: onlyRetained(t, r.ts), sum: sha256f(t, src)}
	r.restart(t, func(c *config.Config) { c.UndoWindowHours = 0 })
	r.process(t, src)
	r.waits(t, src, h.sum, h)
}

// A run killed after its record and before its done row leaves the replacement with no row. It
// is not encoded again, and an ordinary pass settles it once the record is gone.
func TestUndoLive_ASwapWhoseDoneRowWasLostSettlesByItself(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := filepath.Join(r.root, "tv", "film.mkv")
	h := r.swap(t, src)
	sum := sha256f(t, src)
	if err := r.ts.Delete(context.Background(), src, h.record.SwappedFingerprint); err != nil {
		t.Fatal(err)
	}
	r.process(t, src)
	r.waits(t, src, sum, h)

	r.restart(t, nil)
	r.eng.undoNow = func() time.Time { return time.Unix(h.record.ExpiresAt, 0) }
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := skipReason(t, r.ts, "film.mkv"); got != SkipAlreadyTargetCodec || sha256f(t, src) != sum {
		t.Errorf("the replacement ended %q, want %q and untouched", got, SkipAlreadyTargetCodec)
	}
}

// A swap whose record could not be written leaves a retained original no record names, and says
// so, with whether the job had been cancelled. The next file there is swapped and recorded, and
// that original's bytes are left alone.
func TestUndoLive_ASwapWhoseRecordWasLostBlocksNothing(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted=%v", interrupted), func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			first, orphan := sha256f(t, src), retainedPathFor(src, probe.Fingerprint(src))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.eng.Store = &gatedStore{Store: r.ts, retain: func(store.Retained) error {
				if interrupted {
					cancel()
				}
				return errors.New("killed")
			}}
			_ = r.eng.ProcessFile(ctx, "w0", src)
			if len(retainedRows(t, r.ts)) != 0 || sha256f(t, orphan) != first {
				t.Fatal("the fixture needs a swap whose record was lost")
			}
			r.saidUnrecorded(t, "WARN", orphan, interrupted)

			r.eng.Store = r.ts
			second := r.replace(t, src)
			r.process(t, src)
			if got := onlyRetained(t, r.ts); sha256f(t, got.RetainedPath) != second || sha256f(t, orphan) != first {
				t.Errorf("the second swap was not recorded beside the first original: %+v", got)
			}
		})
	}
}

func (r *undoRig) saidUnrecorded(t *testing.T, level, retained string, interrupted bool) {
	t.Helper()
	for _, line := range jsonRecords(t, r.logs.String()) {
		if line["level"] == level && line["retained"] == retained && line["interrupted"] == interrupted {
			return
		}
	}
	t.Errorf("no %s line says %s has no record, with interrupted=%v:\n%s", level, retained, interrupted, r.logs.String())
}

// Another process on the ledger can still record this path between the last check and this swap's
// own record. The ledger keeps its record, and the log says that is why, cancelled or not.
func TestUndoLive_ARefusedRecordIsSaidEvenWhenTheJobWasCancelled(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted=%v", interrupted), func(t *testing.T) {
			r := newUndoRig(t, nil, "tv")
			src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
			theirs := store.Retained{SourcePath: src, SwappedPath: src, RetainedPath: "/elsewhere", SourceBytes: 1,
				SwappedFingerprint: "1:1", RetainedAt: 100, ExpiresAt: 200}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var ours string
			r.eng.Store = &gatedStore{Store: r.ts, retain: func(mine store.Retained) error {
				ours = mine.RetainedPath
				if err := r.ts.Retain(context.Background(), theirs); err != nil {
					t.Error(err)
				}
				if err := r.ts.Retain(context.Background(), mine); err != nil {
					if interrupted {
						cancel()
					}
					return err
				}
				return nil
			}}
			_ = r.eng.ProcessFile(ctx, "w0", src)
			if got := onlyRetained(t, r.ts); got.RetainedPath != theirs.RetainedPath {
				t.Errorf("the ledger gave up a live record for %+v", got)
			}
			r.saidUnrecorded(t, "ERROR", ours, interrupted)
		})
	}
}
