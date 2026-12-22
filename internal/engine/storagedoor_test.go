package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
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
	mounts map[string]string // mount point -> filesystem type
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
	if point, typ := m.over(path); err == nil && point != "" {
		info.DevID, info.Region.FS = "mounted:"+typ+point, "mounted:"+typ+point
	}
	return info, err
}

func (m *mountable) FSType(path string) (string, error) {
	if point, typ := m.over(path); point != "" {
		return typ, nil
	}
	return m.Platform.FSType(path)
}

func (m *mountable) MountPoint(path string) (bool, error) {
	point, _ := m.over(path)
	return point == path, nil
}

// startOver gives eng the startup check of root as p shows it, exactly as `serve` does.
func startOver(t *testing.T, eng *Engine, root string, p startup.Platform) {
	t.Helper()
	res := startup.Run(startup.Check{
		Roots:       []string{root},
		StateDir:    t.TempDir(),
		IsMediaFile: func(base string) bool { return IsSourceName(base, eng.Cfg.VideoExts) },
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
			untouchedAndUnrecorded(t, ts, rec, src, sum)
			declaration := tc.declaration
			if declaration != "" {
				declaration = nas
			}
			refusal(t, logs, src, nas, declaration)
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
