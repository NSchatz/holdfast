package engine

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/node"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// The storage check ProcessFile makes after the start (storagedoor.go). A test cannot mount
// anything, so the platform is injected: the real directory tree, with mounts laid over it.

// mountable is the real host with every path on ext4, except at and beneath a mount a test
// lays over a directory: another device, another filesystem, the type it was mounted as.
type mountable struct {
	startup.Platform
	mu     sync.Mutex
	mounts map[string]string // mount point -> filesystem type, "" for one that was always there
	// onInspect, when non-nil, is called after each look at a path has been answered.
	onInspect func(path string)
}

func newMountable() *mountable {
	return &mountable{Platform: startup.System(func(string) (string, error) { return "ext4", nil },
		func(string) (bool, error) { return false, nil }), mounts: map[string]string{}}
}

func (m *mountable) mount(path, fsType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mounts[path] = fsType
}

// hide mounts a filesystem over dir as a real mount does: what was there is out of sight,
// the source and the working file included, and dir is another, empty directory. The returned
// call unmounts it.
func (m *mountable) hide(t *testing.T, dir, fsType string) (under string, unmount func()) {
	t.Helper()
	under = filepath.Join(t.TempDir(), "under")
	if err := os.Rename(dir, under); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m.mount(dir, fsType)
	return under, func() {
		t.Helper()
		m.unmount(dir)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(under, dir); err != nil {
			t.Fatal(err)
		}
	}
}

func (m *mountable) unmount(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.mounts, path)
}

// over is the innermost mount holding path, "" where none does.
func (m *mountable) over(path string) (point, fsType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for p, typ := range m.mounts {
		if (path == p || strings.HasPrefix(path, p+string(filepath.Separator))) && len(p) > len(point) {
			point, fsType = p, typ
		}
	}
	return point, fsType
}

func (m *mountable) Inspect(path string) (startup.Info, error) {
	info, err := m.Platform.Inspect(path)
	m.mu.Lock()
	then := m.onInspect
	m.mu.Unlock()
	if then != nil {
		defer then(path)
	}
	if point, typ := m.over(path); err == nil && typ != "" {
		info.DevID, info.Region.FS = "mounted:"+typ+point, "mounted:"+typ+point
	}
	return info, err
}

// ReadDir lists the real directory, and says it is what Inspect says it is.
func (m *mountable) ReadDir(path string) (startup.Info, []startup.Entry, error) {
	info, ents, err := m.Platform.ReadDir(path)
	if err == nil {
		info, err = m.Inspect(path)
	}
	return info, ents, err
}

func (m *mountable) FSType(path string) (string, error) {
	if _, typ := m.over(path); typ != "" {
		return typ, nil
	}
	return m.Platform.FSType(path)
}

func (m *mountable) MountPoint(path string) (bool, error) {
	point, _ := m.over(path)
	return point == path, nil
}

func (m *mountable) Mounts() (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for point, typ := range m.mounts {
		if typ == "" {
			typ = "ext4"
		}
		out[point] = typ
	}
	return out, nil
}

// startOver gives eng the startup check of root as p shows it, exactly as `serve` does.
func startOver(t *testing.T, eng *Engine, root string, p startup.Platform) {
	t.Helper()
	res := startup.Run(startup.Check{
		Roots:       []string{root},
		StateDir:    t.TempDir(),
		IsMediaFile: func(base string) bool { return IsSourceName(base, eng.Cfg.VideoExts) },
		Excluded:    eng.Cfg.DirectoryExcluded(),
		Platform:    p,
		Fresh:       func() startup.Platform { return p },
	})
	if !res.Start {
		t.Fatalf("the startup check refused the fixture: %+v", res.Causes)
	}
	eng.SetWalk(res)
}

// storageRig is an engine over a started library, with the real encoder behind a recorder.
func storageRig(t *testing.T, dirs []string, mutate func(*config.Config)) (*Engine, *testStore, *realEncode, *mountable, string) {
	t.Helper()
	ffmpeg, ffprobe := tools(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	eng, ts := buildEngineAndStore(t, ffmpeg, ffprobe, root, nil, mutate)
	rec := &realEncode{enc: FFmpegEncoder{FFmpeg: ffmpeg, Cfg: eng.Cfg, Probe: eng.Probe}}
	eng.Enc = rec
	p := newMountable()
	startOver(t, eng, root, p)
	return eng, ts, rec, p, root
}

// source writes one encodable clip, making its folder.
func (r *realEncode) source(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mkH264(t, r.enc.FFmpeg, path, "8M")
	return path
}

// refusal finds the one warning a refused file gets, and checks it says what was tried,
// which path was refused and the declaration that would allow it.
func refusal(t *testing.T, logs *lockedBuffer, src, path, declaration string) {
	t.Helper()
	var said []map[string]any
	for _, r := range jsonRecords(t, logs.String()) {
		if r["level"] == "WARN" && r["file"] == src && r["path"] == path {
			said = append(said, r)
		}
	}
	if len(said) != 1 {
		t.Fatalf("%d warning(s) refusing %s at %s, want one:\n%s", len(said), src, path, logs.String())
	}
	if got, _ := said[0]["declaration"].(string); got != declaration {
		t.Errorf("the refusal names the declaration %q, want %q", got, declaration)
	}
	for _, key := range []string{"attempted", "why", "next"} {
		if s, _ := said[0][key].(string); s == "" {
			t.Errorf("the refusal carries no %q: %v", key, said[0])
		}
	}
}

// leftOutOnce requires that path was warned about, that one line says the scan leaves it out,
// and that the line names the declaration that would let it in.
func leftOutOnce(t *testing.T, logs *lockedBuffer, path, declaration string) {
	t.Helper()
	var said []map[string]any
	warned := false
	for _, r := range jsonRecords(t, logs.String()) {
		if r["path"] != path {
			continue
		}
		warned = warned || r["level"] == "WARN"
		if msg, _ := r["msg"].(string); strings.Contains(msg, "left out of the scan") {
			said = append(said, r)
		}
	}
	if len(said) != 1 || !warned {
		t.Fatalf("%d line(s) say %s is left out, want one, and a warning about it is %v:\n%s", len(said), path, warned, logs.String())
	}
	if got, _ := said[0]["declaration"].(string); got != declaration {
		t.Errorf("the line names the declaration %q, want %q", got, declaration)
	}
}

func untouchedAndUnrecorded(t *testing.T, ts *testStore, rec *realEncode, src, sum string) {
	t.Helper()
	if encoded(rec, src) {
		t.Errorf("%s reached the encoder", src)
	}
	if got := sha256f(t, src); got != sum {
		t.Errorf("%s was modified", src)
	}
	if row, ok := ledgerRowFor(t, ts, src); ok {
		t.Errorf("%s got a ledger row (%s %q), and a file refused at the door gets none", src, row.Status, row.Outcome.Reason)
	}
}

// A NAS mounted under a root after the start, undeclared, then submitted by name. At the
// start it would have refused the run.
func TestStorageDoor_ASubmissionOnALateUndeclaredMountIsRefused(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, nil)
	nas := filepath.Join(root, "nas")
	src := rec.source(t, filepath.Join(nas, "films", "film.mkv"))
	sum := sha256f(t, src)
	p.mount(nas, "nfs4")
	logs := captureLogs(eng)

	submit(t, eng, src)

	untouchedAndUnrecorded(t, ts, rec, src, sum)
	refusal(t, logs, src, nas, nas)

	// A second file under the same refusal is said too, and not at warn again.
	other := rec.source(t, filepath.Join(nas, "films", "other.mkv"))
	logs = captureLogs(eng)
	submit(t, eng, other)
	untouchedAndUnrecorded(t, ts, rec, other, sha256f(t, other))
	if out := logs.String(); !strings.Contains(out, other) || strings.Contains(out, `"level":"WARN"`) {
		t.Errorf("the second refusal of one mount should be one info record:\n%s", out)
	}

	// Nothing held the file out: with the mount gone it is an ordinary new folder.
	p.unmount(nas)
	submit(t, eng, src)
	if !ledgerHas(t, ts, store.Done, "film.mkv") {
		t.Errorf("the file was not processed once its storage was acceptable: %+v", jsonRecords(t, logs.String()))
	}
}

// A folder made after the start on the library's own storage is what a submission is for.
func TestStorageDoor_ASubmissionInAPlainNewFolderIsProcessed(t *testing.T) {
	eng, ts, rec, _, root := storageRig(t, []string{"tv"}, nil)
	src := rec.source(t, filepath.Join(root, "tv", "new show", "season 1", "e1.mkv"))
	submit(t, eng, src)
	if !ledgerHas(t, ts, store.Done, "e1.mkv") || codecOf(t, eng.Probe.FFprobe, src) != "hevc" {
		t.Fatal("a file in a plain new folder was not processed")
	}
}

// The walk covered a folder under the name of a link to it, and the submission arrives
// resolved, so its directory is in no coverage under that name.
func TestStorageDoor_AFolderCoveredUnderALinksNameIsProcessed(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"real"}, nil)
	link := filepath.Join(root, "a-link")
	if err := os.Symlink(filepath.Join(root, "real"), link); err != nil {
		t.Fatal(err)
	}
	startOver(t, eng, root, p)
	if _, ok := eng.coverage.Load().storage.Directory(filepath.Join(root, "real")); ok {
		t.Fatal("the fixture needs the folder covered under the link's name")
	}
	rec.source(t, filepath.Join(root, "real", "film.mkv"))
	submit(t, eng, filepath.Join(link, "film.mkv"))
	if !ledgerHas(t, ts, store.Done, "film.mkv") {
		t.Fatal("a file in a linked folder the walk covered was refused")
	}
}

// A scan offers files from the directories the walk covered, by name. One of them becoming a
// mount point puts other storage under a name the run accepted.
func TestStorageDoor_ACoveredDirectoryThatBecomesAMountPointIsRefused(t *testing.T) {
	for _, tc := range []struct{ fsType, declaration string }{{"nfs4", "nas"}, {"ext4", ""}} {
		t.Run(tc.fsType, func(t *testing.T) {
			eng, ts, rec, p, root := storageRig(t, []string{"nas", "tv"}, nil)
			nas := filepath.Join(root, "nas")
			src := rec.source(t, filepath.Join(nas, "film.mkv"))
			beside := rec.source(t, filepath.Join(root, "tv", "e1.mkv"))
			sum := sha256f(t, src)
			p.mount(nas, tc.fsType)
			logs := captureLogs(eng)
			for range 2 {
				if err := eng.RunOneshot(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			submit(t, eng, src) // the passes leave the folder out, and a file named there is refused too
			untouchedAndUnrecorded(t, ts, rec, src, sum)
			declaration := tc.declaration
			if declaration != "" {
				declaration = nas
			}
			leftOutOnce(t, logs, nas, declaration)
			if codecOf(t, eng.Probe.FFprobe, beside) != "hevc" {
				t.Error("a folder nothing was mounted over was held back too")
			}

			p.unmount(nas)
			if err := eng.RunOneshot(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !ledgerHas(t, ts, store.Done, "film.mkv") {
				t.Error("the file was not processed once its storage was back")
			}
		})
	}
}

// The storage changes while the encode runs. Every gate passes, and then nothing is linked,
// renamed or left behind, whatever was mounted: storage a start would accept is still not
// the storage this source was read from.
func TestStorageDoor_StorageSwappedMidEncodeRefusesBeforeTheUndoLink(t *testing.T) {
	for _, tc := range []struct {
		name, dir, fsType string
		declared          bool
	}{
		{"an undeclared NAS over a covered folder", "tv", "nfs4", true},
		{"local storage over a covered folder", "tv", "ext4", false},
		{"local storage over a folder made since the start", "new", "ext4", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) {
				c.UndoWindowHours = 24
				c.MaxFailures = 1
			})
			dir := filepath.Join(root, tc.dir)
			src := rec.source(t, filepath.Join(dir, "film.mkv"))
			sum := sha256f(t, src)
			rec.after = func(string, string) { p.mount(dir, tc.fsType) }
			eng.hookAfterRetain = func(string) error {
				t.Error("the original was linked into the undo area on refused storage")
				return nil
			}
			logs := captureLogs(eng)

			submit(t, eng, src)

			if !encoded(rec, src) {
				t.Fatal("the fixture needs the encode to have run")
			}
			if sha256f(t, src) != sum {
				t.Fatal("the source was replaced")
			}
			if got := listDir(t, dir); len(got) != 1 {
				t.Errorf("the folder holds %v, want the source alone", got)
			}
			declaration := ""
			if tc.declared {
				declaration = dir
			}
			refusal(t, logs, src, dir, declaration)
			row, ok := ledgerRowFor(t, ts, src)
			if !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipStorageNotAccepted || row.FailCount != 0 {
				t.Errorf("row = %s %q, %d failure(s) (found %v), want skipped %s with none", row.Status, row.Outcome.Reason,
					row.FailCount, ok, SkipStorageNotAccepted)
			}

			// The row holds nothing out: with the storage back the file is taken.
			p.unmount(dir)
			rec.after, eng.hookAfterRetain = nil, nil
			submit(t, eng, src)
			if !ledgerHas(t, ts, store.Done, "film.mkv") {
				t.Error("the skip parked the file")
			}
		})
	}
}

// skippedForStorage is the row of a job whose storage went away under it: it holds nothing
// out and counts nothing, even where one failure would park the file.
func skippedForStorage(t *testing.T, ts *testStore, src string) {
	t.Helper()
	row, ok := ledgerRowFor(t, ts, src)
	if !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipStorageNotAccepted || row.FailCount != 0 {
		t.Fatalf("row = %s %q, %d failure(s) (found %v), want skipped %s with none", row.Status, row.Outcome.Reason,
			row.FailCount, ok, SkipStorageNotAccepted)
	}
}

// A mount hides the source and the working file with it, so the encoder or a gate finds them
// gone before the check ahead of the swap is reached. That is the mount's doing, and the file
// is offered again once the storage is back, under a max_failures of one.
func TestStorageDoor_AMountThatHidesTheFolderIsNotTheFilesFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		// at arranges for hide to run at one point of the job.
		at func(eng *Engine, rec *realEncode, hide func(working string))
		// finished is whether the encode was complete when the mount landed.
		finished bool
	}{
		{"before the source is read", func(eng *Engine, _ *realEncode, hide func(string)) {
			eng.onClaim = func(string, string) { hide("") }
		}, false},
		{"before the encode opens the source", func(_ *Engine, rec *realEncode, hide func(string)) {
			rec.before = func(_, out string) { hide(out) }
		}, false},
		{"after the encode", func(_ *Engine, rec *realEncode, hide func(string)) {
			rec.after = func(_, out string) { hide(out) }
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) { c.MaxFailures = 1 })
			dir := filepath.Join(root, "tv")
			src := rec.source(t, filepath.Join(dir, "film.mkv"))
			sum := sha256f(t, src)
			var under, theirs string
			var unmount func()
			tc.at(eng, rec, func(working string) {
				under, unmount = p.hide(t, dir, "nfs4")
				if working != "" {
					// Another holdfast's file, on the storage that was mounted.
					theirs = working
					if err := os.WriteFile(theirs, []byte("not this job's"), 0o600); err != nil {
						t.Error(err)
					}
				}
			})
			logs := captureLogs(eng)

			if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
				t.Fatal(err)
			}

			if unmount == nil {
				t.Fatal("the fixture needs the mount to have landed")
			}
			skippedForStorage(t, ts, src)
			refusal(t, logs, src, dir, dir)
			if strings.Contains(logs.String(), "FAIL (") {
				t.Errorf("the log blames the file:\n%s", logs.String())
			}
			if said := strings.Contains(logs.String(), "out of reach"); said != tc.finished {
				t.Errorf("the log says a working file is out of reach: %v, and one was made: %v\n%s", said, tc.finished, logs.String())
			}
			if theirs != "" {
				if got, err := os.ReadFile(theirs); err != nil || string(got) != "not this job's" {
					t.Errorf("a file on the storage that was mounted was removed or changed: %q, %v", got, err)
				}
			}
			if sha256f(t, filepath.Join(under, "film.mkv")) != sum {
				t.Fatal("the source changed")
			}

			unmount()
			left := listDir(t, dir)
			if want := map[bool]int{true: 2, false: 1}[tc.finished]; len(left) != want {
				t.Fatalf("the folder holds %v, want %d file(s)", left, want)
			}
			eng.onClaim, rec.before, rec.after = nil, nil, nil
			if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
				t.Fatal(err)
			}
			if !ledgerHas(t, ts, store.Done, "film.mkv") || codecOf(t, eng.Probe.FFprobe, src) != "hevc" {
				t.Fatal("the file was not processed once its storage was back")
			}
			// The finished encode the mount hid is kept, as any finished encode with no record
			// is (strayReplacementHold): never swapped, never deleted.
			if after := listDir(t, dir); len(after) != len(left) {
				t.Errorf("the folder holds %v, and held %v before", after, left)
			}
		})
	}
}

// A hardware encode that fails because its storage went away is not tried again in software,
// into whatever is mounted there now.
func TestStorageDoor_AMountMidEncodeStartsNoSoftwareFallback(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) {
		c.Encoder, c.HWFallback, c.MaxFailures = "vaapi", config.HWFallbackSoftware, 1
	})
	eng.Hardware = Hardware{"vaapi": usable(true, true)}
	dir := filepath.Join(root, "tv")
	src := rec.source(t, filepath.Join(dir, "film.mkv"))
	runs := 0
	rec.before = func(string, string) {
		if runs++; runs == 1 {
			p.hide(t, dir, "nfs4")
		}
	}
	if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Errorf("the encoder ran %d times, want once", runs)
	}
	skippedForStorage(t, ts, src)
}

// The software encode after a node's refused output makes a file of its own, and that is the
// one a refusal removes.
func TestStorageDoor_AFallbackAfterANodesOutputLeavesNothingBehind(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) {
		c.Encoder, c.HWFallback = "vaapi", config.HWFallbackSoftware
	})
	eng.Hardware = Hardware{"vaapi": usable(true, true)}
	dir := filepath.Join(root, "tv")
	src := rec.source(t, filepath.Join(dir, "film.mkv"))
	nodes, err := os.Stat(src) // Any file but the one the fallback makes.
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	eng.Enc = EncoderFunc(func(_ context.Context, _, out string, _ *probe.VideoProps) error {
		if runs++; runs == 1 {
			return errors.New("the stand-in encoder failed on purpose")
		}
		p.mount(dir, "nfs4")
		return os.WriteFile(out, []byte("the software encode"), 0o600)
	})
	ctx := withNodeJob(context.Background(), &nodeJob{spent: true, made: nodes})
	if err := eng.ProcessFile(ctx, "w0", src); err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Fatalf("the encoder ran %d times, and the fixture needs the fallback to run", runs)
	}
	skippedForStorage(t, ts, src)
	if left := listDir(t, dir); len(left) != 1 {
		t.Errorf("the folder holds %v, want the source alone", left)
	}
}

// The control for both: with the storage unchanged, an encode the gates refuse and an encode
// that fails are the failures they always were.
func TestStorageDoor_AFailureOnUnchangedStorageIsStillAFailure(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, rec *realEncode){
		"a gate refuses the encode": func(t *testing.T, rec *realEncode) {
			rec.after = func(_, out string) {
				if err := os.WriteFile(out, []byte("not a video"), 0o600); err != nil {
					t.Error(err)
				}
			}
		},
		"the encode fails": func(t *testing.T, rec *realEncode) {
			rec.enc.FFmpeg = filepath.Join(t.TempDir(), "no-such-ffmpeg")
		},
	} {
		t.Run(name, func(t *testing.T) {
			eng, ts, rec, _, root := storageRig(t, []string{"tv"}, func(c *config.Config) { c.MaxFailures = 1 })
			src := rec.source(t, filepath.Join(root, "tv", "film.mkv"))
			breakIt(t, rec)
			logs := captureLogs(eng)
			submit(t, eng, src)
			row, ok := ledgerRowFor(t, ts, src)
			if !ok || row.Status != store.Failed || row.FailCount != 1 {
				t.Errorf("row = %s, %d failure(s) (found %v), want failed with one", row.Status, row.FailCount, ok)
			}
			if !strings.Contains(logs.String(), "FAIL (") {
				t.Errorf("the failure was not logged as one:\n%s", logs.String())
			}
			if got := listDir(t, filepath.Dir(src)); len(got) != 1 {
				t.Errorf("the folder holds %v, want the source alone", got)
			}
		})
	}
}

// The same trouble another day is a warning again: a file admitted in between ended the first.
func TestStorageDoor_AMountThatComesBackIsAWarningAgain(t *testing.T) {
	eng, _, rec, p, root := storageRig(t, []string{"tv"}, nil)
	nas := filepath.Join(root, "nas")
	first := rec.source(t, filepath.Join(nas, "films", "first.mkv"))
	second := rec.source(t, filepath.Join(nas, "films", "second.mkv"))
	for _, src := range []string{first, second} {
		p.mount(nas, "nfs4")
		logs := captureLogs(eng)
		submit(t, eng, src)
		refusal(t, logs, src, nas, nas)
		p.unmount(nas)
		submit(t, eng, first)
	}
}

// A file refused for its storage was not turned away by its row, whatever that row says, and
// `requeue` would change nothing.
func TestStorageDoor_ARefusedSubmissionIsNotBlamedOnItsRow(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, nil)
	src := rec.source(t, filepath.Join(root, "tv", "film.mkv"))
	submit(t, eng, src)
	if !ledgerHas(t, ts, store.Done, "film.mkv") {
		t.Fatal("the fixture needs a terminal row")
	}
	if !submit(t, eng, src).Results()[0].HeldByTerminalRow() {
		t.Fatal("the fixture needs the row to hold the file out")
	}
	p.mount(filepath.Dir(src), "nfs4")
	logs := captureLogs(eng)
	r := submit(t, eng, src).Results()[0]
	if !r.StorageRefused || r.HeldByTerminalRow() || strings.Contains(logs.String(), "requeue") {
		t.Errorf("the refusal is reported as the row's: %+v\n%s", r, logs.String())
	}
}

// hidingTool wraps a tool so that its first call whose arguments hold match finds dir hidden
// by a mount: moved out of sight, with another, empty directory in its place. It returns the
// wrapper and where dir went. Nothing is said to the platform: another directory is enough.
func hidingTool(t *testing.T, tool, match, dir string) (wrapper, under string) {
	t.Helper()
	at := t.TempDir()
	wrapper, under = filepath.Join(at, "tool"), filepath.Join(at, "under")
	script := "#!/bin/sh\ncase \"$*\" in *'" + match + "'*)\n" +
		"[ -e '" + under + "' ] || { mv '" + dir + "' '" + under + "' && mkdir '" + dir + "'; } ;;\nesac\n" +
		"exec '" + tool + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper, under
}

// Every verdict taken before the encode, on a file whose folder a mount hid just before the
// probe or the tool behind that verdict read it. None of these reasons is cleared at the next
// claim, so one of them recorded here would hold the file out after its storage came back.
func TestStorageDoor_AMountIsNotAVerdictAboutTheSource(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	for _, tc := range []struct {
		name, tool, match, blamed string
		mutate                    func(*config.Config)
		source                    func(t *testing.T, src string)
		noRow                     bool // refused ahead of the claim, as at the door
	}{
		{name: "the source height", tool: "ffprobe", match: "", blamed: SkipUndeterminedSourceHeight,
			mutate: capping(240), noRow: true},
		{name: "the stream list", tool: "ffprobe", match: probe.StreamEntries, blamed: SkipUnreadableStreamList},
		{name: "the dynamic HDR", tool: "hdr10plus", match: "", blamed: SkipHDR10PlusUnreadable,
			mutate: func(c *config.Config) { c.PixelFormat = "auto" },
			source: func(t *testing.T, src string) { mkDynamicSource(t, src, false, true) }},
		{name: "the loudness the plan needs", tool: "ffmpeg", match: "loudnorm", blamed: "",
			mutate: func(c *config.Config) {
				reencodeTo("aac")(c)
				c.PixelFormat, c.AudioLoudness = "yuv420p", config.AudioLoudnessR128
			},
			source: func(t *testing.T, src string) { mkAudioSource(t, ffmpeg, src) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ts, rec, _, root := storageRig(t, []string{"tv"}, func(c *config.Config) {
				c.MaxFailures = 1
				if tc.mutate != nil {
					tc.mutate(c)
				}
			})
			dir := filepath.Join(root, "tv")
			src := filepath.Join(dir, "film.mkv")
			if tc.source == nil {
				rec.source(t, src)
			} else {
				tc.source(t, src)
			}
			sum := sha256f(t, src)
			probeAs := ffprobe
			if tc.tool == "hdr10plus" {
				probeAs = codecMaskingFFprobe(t, ffprobe)
				eng.DoviTool, eng.HDR10PlusTool = dvTools(t)
			}
			eng.Probe = probe.New(ffmpeg, probeAs)
			var under string
			switch tc.tool {
			case "ffprobe":
				eng.Probe.FFprobe, under = hidingTool(t, ffprobe, tc.match, dir)
			case "ffmpeg":
				eng.Probe.FFmpeg, under = hidingTool(t, ffmpeg, tc.match, dir)
			case "hdr10plus":
				eng.HDR10PlusTool, under = hidingTool(t, eng.HDR10PlusTool, tc.match, dir)
				// The tool reads what ffmpeg sends it, so the source is taken away outright.
				eng.HDR10PlusTool = failingAfter(t, eng.HDR10PlusTool)
			}
			logs := captureLogs(eng)

			if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
				t.Fatal(err)
			}

			if _, err := os.Stat(under); err != nil {
				t.Fatalf("the fixture needs the mount to have landed: %v\n%s", err, logs.String())
			}
			if tc.noRow {
				if row, ok := ledgerRowFor(t, ts, src); ok {
					t.Errorf("the file got a row (%s %q)", row.Status, row.Outcome.Reason)
				}
			} else {
				skippedForStorage(t, ts, src)
			}
			if tc.blamed != "" && strings.Contains(logs.String(), `"reason":"`+tc.blamed) || strings.Contains(logs.String(), "FAIL (") {
				t.Errorf("the log blames the file:\n%s", logs.String())
			}
			if encoded(rec, src) {
				t.Error("the file was encoded")
			}
			if sha256f(t, filepath.Join(under, "film.mkv")) != sum {
				t.Error("the source changed")
			}
			if left := listDir(t, dir); len(left) != 0 {
				t.Errorf("the job left %v on the storage that was mounted", left)
			}

			// With the storage back, nothing holds the file out of a claim.
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(under, dir); err != nil {
				t.Fatal(err)
			}
			eng.Probe = probe.New(ffmpeg, probeAs)
			claimed := false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			eng.onClaim = func(string, string) { claimed = true; cancel() }
			_ = eng.ProcessFile(ctx, "w0", src)
			if !claimed {
				t.Error("the file was not offered again once its storage was back")
			}
		})
	}
}

// failingAfter runs tool and then fails, as a tool whose input went away does.
func failingAfter(t *testing.T, tool string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "failing")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n'"+tool+"' \"$@\" >/dev/null 2>&1\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// A mount that lands after the gates have passed, at each point of the way to the swap a test
// can reach. What the job made under the mounted storage's path is not touched, whatever it
// did there itself is removed, and nothing is held against the file.
func TestStorageDoor_AMountAfterTheGatesLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scratch bool
		// arm sets the moment hide is called at.
		arm func(eng *Engine, rec *realEncode, p *mountable, dir string, hide func())
	}{
		{"while the encode is made durable", false, func(eng *Engine, _ *realEncode, _ *mountable, _ string, hide func()) {
			eng.fsyncPath = func(string) error { hide(); return errors.New("the file is gone") }
		}},
		{"while the original is retained", false, func(eng *Engine, _ *realEncode, _ *mountable, _ string, hide func()) {
			eng.hookUndoArea = func(string) { hide() }
		}},
		{"after the original is retained", false, func(eng *Engine, _ *realEncode, _ *mountable, _ string, hide func()) {
			eng.hookAfterRetain = func(string) error { hide(); return nil }
		}},
		{"while the accepted encode is copied back", true, func(eng *Engine, _ *realEncode, _ *mountable, _ string, hide func()) {
			eng.afterCopyBack = func(string) error { hide(); return errors.New("the copy is gone") }
		}},
		// The check ahead of the copy is answered, and then the mount lands: the copy is
		// written onto it.
		{"just before the accepted encode is copied back", true, func(_ *Engine, rec *realEncode, p *mountable, dir string, hide func()) {
			rec.after = func(string, string) {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.onInspect = func(path string) {
					if path == dir {
						hide()
					}
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratch := t.TempDir()
			eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) {
				c.MaxFailures, c.UndoWindowHours = 1, 24
				if tc.scratch {
					c.ScratchDir = scratch
				}
			})
			dir := filepath.Join(root, "tv")
			src := rec.source(t, filepath.Join(dir, "film.mkv"))
			sum := sha256f(t, src)
			var under string
			var unmount func()
			tc.arm(eng, rec, p, dir, func() {
				if unmount == nil {
					under, unmount = p.hide(t, dir, "nfs4")
				}
			})
			logs := captureLogs(eng)

			if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
				t.Fatal(err)
			}

			if unmount == nil {
				t.Fatalf("the fixture needs the mount to have landed:\n%s", logs.String())
			}
			skippedForStorage(t, ts, src)
			if strings.Contains(logs.String(), "FAIL (") {
				t.Errorf("the log blames the file:\n%s", logs.String())
			}
			if left := listDir(t, dir); len(left) != 0 {
				t.Errorf("the job left %v on the storage that was mounted", left)
			}
			if sha256f(t, filepath.Join(under, "film.mkv")) != sum {
				t.Fatal("the source changed")
			}
			if left := listDir(t, scratch); len(left) != 0 {
				t.Errorf("the scratch directory holds %v", left)
			}
			if hidden := len(listDir(t, under)) > 1; hidden != strings.Contains(logs.String(), "out of reach") {
				t.Errorf("a working file is left under the mount: %v, and the log should say exactly that:\n%s", hidden, logs.String())
			}
		})
	}
}

// With a scratch_dir, storage that moved while the encode ran gets no copy at all.
func TestStorageDoor_NothingIsCopiedOntoStorageThatMoved(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) { c.ScratchDir = t.TempDir() })
	dir := filepath.Join(root, "tv")
	src := rec.source(t, filepath.Join(dir, "film.mkv"))
	rec.after = func(string, string) { p.mount(dir, "nfs4") }
	eng.afterCopyBack = func(path string) error {
		t.Errorf("the encode was copied to %s", path)
		return nil
	}
	submit(t, eng, src)
	skippedForStorage(t, ts, src)
}

// A copy is known by the file that was made: another file at its path stays, even in the
// directory the copy was made in.
func TestStorageDoor_AnotherFileInTheCopysPlaceIsLeft(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) { c.ScratchDir = t.TempDir() })
	dir := filepath.Join(root, "tv")
	src := rec.source(t, filepath.Join(dir, "film.mkv"))
	var copied string
	eng.afterCopyBack = func(path string) error {
		copied = path
		theirs := filepath.Join(t.TempDir(), "theirs")
		if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(theirs, path); err != nil {
			t.Fatal(err)
		}
		p.mount(dir, "nfs4")
		return errors.New("the copy is gone")
	}
	submit(t, eng, src)
	skippedForStorage(t, ts, src)
	if got, _ := os.ReadFile(copied); string(got) != "theirs" {
		t.Errorf("the file that took the copy's place holds %q", got)
	}
}

// The copy back never opens over a file that is there already, and does not take it for its own.
func TestStorageDoor_TheCopyBackOverwritesNothing(t *testing.T) {
	eng, _, _, _, root := storageRig(t, []string{"tv"}, nil)
	work, dst := filepath.Join(t.TempDir(), "work"), filepath.Join(root, "tv", "theirs")
	for path, body := range map[string]string{work: "the encode", dst: "theirs"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	made, err := eng.copyBackBesideSource(work, dst)
	if err == nil || made != nil {
		t.Errorf("made %v, err %v; want a refusal that made nothing", made, err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "theirs" {
		t.Errorf("the file that was there holds %q", got)
	}
}

// A software fallback that fails under a mount is the mount's doing as well.
func TestStorageDoor_AMountDuringTheFallbackIsNotTheFilesFailure(t *testing.T) {
	eng, ts, rec, p, root := storageRig(t, []string{"tv"}, func(c *config.Config) {
		c.Encoder, c.HWFallback, c.MaxFailures = "vaapi", config.HWFallbackSoftware, 1
	})
	eng.Hardware = Hardware{"vaapi": usable(true, true)}
	dir := filepath.Join(root, "tv")
	src := rec.source(t, filepath.Join(dir, "film.mkv"))
	runs := 0
	eng.Enc = EncoderFunc(func(context.Context, string, string, *probe.VideoProps) error {
		if runs++; runs == 2 {
			p.hide(t, dir, "nfs4")
		}
		return errors.New("the stand-in encoder failed on purpose")
	})
	if err := eng.ProcessFile(context.Background(), "w0", src); err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Fatalf("the encoder ran %d times, and the fixture needs the fallback to run", runs)
	}
	skippedForStorage(t, ts, src)
}

// A node's upload that begins after the mount landed creates the working file on the mounted
// storage. It is this job's file, and it goes with the job.
func TestStorageDoor_ANodeUploadOntoAMountIsRemoved(t *testing.T) {
	r := newNodeRig(t, func(c *config.Config) { c.MaxFailures = 1 })
	dir := filepath.Join(r.root, "tv")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := r.source(filepath.Join("tv", "film.mkv"))
	sum := sha256f(t, src)
	p := newMountable()
	startOver(t, r.eng, r.root, p)

	poll := r.poll("node-a")
	done := r.offer(src)
	l := waitAnswer(t, poll).lease
	out, source := r.reencode(l), fileDigestOf(t, src)
	under, _ := p.hide(t, dir, "nfs4")
	if a := r.put(l, out, digestOf(out)); a.status != http.StatusOK {
		t.Fatalf("upload: %d %s", a.status, a.body)
	}
	if left := listDir(t, dir); len(left) != 1 {
		t.Fatalf("the fixture needs the upload on the mounted storage, which holds %v", left)
	}
	if a := r.post(leasePath(node.RouteComplete, l.LeaseID), node.CompleteRequest{Epoch: l.Epoch,
		OutputDigest: digestOf(out), SourceDigest: source, OutputBytes: int64(len(out))}); a.status != http.StatusOK {
		t.Fatalf("complete: %d %s", a.status, a.body)
	}
	waitDone(t, done)

	skippedForStorage(t, r.ts, src)
	if left := listDir(t, dir); len(left) != 0 {
		t.Errorf("the upload was left on the mounted storage: %v", left)
	}
	if sha256f(t, filepath.Join(under, "film.mkv")) != sum {
		t.Error("the source changed")
	}
}

// A folder that stays refused is warned about once, however many files are admitted in the
// folders beneath it that are still what they were.
func TestStorageDoor_AnAdmittedFileBeneathARefusedFolderEndsNoWarning(t *testing.T) {
	eng, _, rec, p, root := storageRig(t, []string{"nas/films"}, func(c *config.Config) { c.DryRun = true })
	nas := filepath.Join(root, "nas")
	refused := []string{rec.source(t, filepath.Join(nas, "a.mkv")), rec.source(t, filepath.Join(nas, "b.mkv"))}
	admitted := rec.source(t, filepath.Join(nas, "films", "c.mkv"))
	p.mount(nas, "nfs4")
	p.mount(filepath.Join(nas, "films"), "")
	logs := captureLogs(eng)
	submit(t, eng, refused[0])
	submit(t, eng, admitted)
	submit(t, eng, refused[1])
	warned := 0
	for _, r := range jsonRecords(t, logs.String()) {
		if r["level"] == "WARN" && r["path"] == nas {
			warned++
		}
	}
	if !strings.Contains(logs.String(), "would transcode") || warned != 1 {
		t.Errorf("%d warning(s) about %s, want one, with the file beneath it admitted:\n%s", warned, nas, logs.String())
	}
}

// EVERY VERDICT IN ProcessFile GOES THROUGH record, which asks the storage question first. A
// site that wrote the ledger itself could blame a file for a mount, so a new one fails here
// until it goes through record or is added below with the reason it need not.
func TestStorageDoor_EveryVerdictAsksTheStorageFirst(t *testing.T) {
	need := map[string]int{
		// The answer itself, and the two ways record writes a verdict it has asked about. The other
		// fail comes after the rename, for an undo record that could not be written: the replacement
		// is published by then, so record's "the encode is not used" would be false.
		"finish": 2, "fail": 2,
		// The withheld path, a live undo record and the hard link count: a person's decision, a
		// question for the ledger alone, and a number read off the stat the door took. All are
		// cleared at the next claim.
		"RecordSkip": 3,
		// Asks at its one call, ahead of the claim it takes.
		"recordUndeterminedHeight": 1,
		// The rename failed. It re-stats the source and records a failure only where the source
		// is still, attribute for attribute, the file that was encoded.
		"handleFailedSwap": 1,
		// The swap has happened.
		"finishStore": 1,
	}
	file, err := parser.ParseFile(token.NewFileSet(), "engine.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "ProcessFile" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					switch name := sel.Sel.Name; name {
					case "finish", "fail", "RecordSkip", "recordUndeterminedHeight", "handleFailedSwap", "finishStore",
						"Finish", "RecordSwapIncident", "recordIncident":
						got[name]++
					}
				}
			}
			return true
		})
	}
	for name := range got {
		if got[name] != need[name] {
			t.Errorf("ProcessFile calls %s %d time(s), want %d: a verdict goes through record", name, got[name], need[name])
		}
	}
	if len(got) != len(need) {
		t.Errorf("ProcessFile calls %v, want %v", got, need)
	}
}
