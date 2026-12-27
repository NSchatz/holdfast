package startup

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The re-walk (rewalk.go), over the layout Admit's own cases use (admitFixture).

// again walks once more and holds the walk to what is true of every one of them: it covers no
// folder the door would refuse, no storage twice, and it leaves the record it started from as
// it was.
func again(t *testing.T, s *Storage) Walk {
	t.Helper()
	covered, entered, accepted, names := len(s.covered), len(s.entered), len(s.accepted), allNames(s)
	w, err := s.Rewalk(context.Background(), goneFrom(s))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.covered) != covered || len(s.entered) != entered || len(s.accepted) != accepted || !reflect.DeepEqual(allNames(s), names) {
		t.Error("the walk wrote to the record it was given")
	}
	seen := map[Region]string{}
	for _, dir := range w.Coverage {
		root := slices.ContainsFunc(w.Renamed, func(d string) bool {
			return slices.Contains(s.check.Roots, d) && (d == dir || lexicallyBeneath(dir, d))
		})
		if _, refused := s.Admit(dir); refused != nil && !root {
			t.Errorf("the walk covered %s, which the record before it refuses: %v", dir, refused)
		}
		live, refused := w.Storage.Admit(dir)
		if refused != nil {
			t.Errorf("the walk covered %s, which its own record refuses: %v", dir, refused)
		}
		if first, twice := seen[live.Region]; twice {
			t.Errorf("one storage is covered as %s and as %s", first, dir)
		}
		seen[live.Region] = dir
		if _, listed := w.Entries[dir]; !listed {
			t.Errorf("%s is covered without its listing", dir)
		}
	}
	if len(w.Entries) != len(w.Coverage) {
		t.Errorf("%d listings for %d covered folders", len(w.Entries), len(w.Coverage))
	}
	return w
}

// allNames copies what s knows of folders with more than one name, the groups included.
func allNames(s *Storage) map[string][]string {
	out := map[string][]string{}
	for name, group := range s.names {
		out[name] = slices.Clone(group)
	}
	return out
}

// goneFrom is what the engine's guard answers, by what s holds of the roots and mounts: what is
// missing from dir is gone where each of them at or above it is as it was.
func goneFrom(s *Storage) func(string, func() bool) bool {
	return func(dir string, missing func() bool) bool {
		p := s.check.Fresh()
		for d := cleanPath(dir); d != filepath.Dir(d); d = filepath.Dir(d) {
			if !s.wasMount(d) && !slices.Contains(s.check.Roots, d) {
				continue
			}
			live, ents, err := p.ReadDir(d)
			if err != nil || len(ents) == 0 || live != s.covered[d] {
				return false
			}
		}
		return missing()
	}
}

// leftOut returns why a walk left dir out, nil where it did not.
func leftOut(w Walk, dir string) *Refusal {
	for _, r := range w.LeftOut {
		if r.Path == dir {
			return r
		}
	}
	return nil
}

// covers checks which of the folders named a walk covered.
func covers(t *testing.T, when string, w Walk, want map[string]bool) {
	t.Helper()
	for dir, covered := range want {
		if slices.Contains(w.Coverage, dir) != covered {
			t.Errorf("%s: %s covered is %v, want %v (left out: %v)", when, dir, !covered, covered, leftOut(w, dir))
		}
	}
}

func TestRewalk_AnUnchangedLibraryIsTheStartsAgain(t *testing.T) {
	f, s := admitFixture(t)
	start := Run(s.check)
	f.readDirs, f.inspects = 0, 0
	w, err := s.Rewalk(context.Background(), goneFrom(s))
	if err != nil {
		t.Fatal(err)
	}
	if f.readDirs != len(w.Coverage) {
		t.Errorf("%d listings for %d folders, want one each", f.readDirs, len(w.Coverage))
	}
	if !reflect.DeepEqual(w.Coverage, start.Coverage) {
		t.Errorf("covered %v, want the start's %v", w.Coverage, start.Coverage)
	}
	if !reflect.DeepEqual(w.Entries, start.Entries) {
		t.Errorf("listed %v, want the start's %v", w.Entries, start.Entries)
	}
	if w.Storage != s {
		t.Error("a walk that found nothing new made a new record")
	}
	again(t, s)
}

func TestRewalk_AFolderMadeSinceIsCoveredAndRecorded(t *testing.T) {
	f, s := admitFixture(t)
	f.mkfile("/srv/media/tv/new/season/e1.mkv")
	f.mkdir("/srv/media/nas/films/new")
	f.mkdir("/srv/media/skip/new")
	w := again(t, s)
	covers(t, "made", w, map[string]bool{"/srv/media/tv/new": true, "/srv/media/tv/new/season": true,
		"/srv/media/nas/films/new": true, "/srv/media/skip": false, "/srv/media/skip/new": false})
	if ents := w.Entries["/srv/media/tv/new/season"]; len(ents) != 1 || ents[0].Name != "e1.mkv" {
		t.Errorf("the new folder's listing is %v", ents)
	}
	if _, ok := w.Storage.Directory("/srv/media/tv/new/season"); !ok {
		t.Error("the new folder is not in the record")
	}
	if leftOut(w, "/srv/media/skip") != nil {
		t.Error("an excluded folder was reported as left out")
	}

	// Recorded, it costs one listing like any other; deleted, it is no longer read.
	f.readDirs = 0
	if w2 := again(t, w.Storage); f.readDirs != len(w2.Coverage) || w2.Storage != w.Storage {
		t.Errorf("%d listings for %d folders, and a new record %v", f.readDirs, len(w2.Coverage), w2.Storage != w.Storage)
	}
	delete(f.nodes, "/srv/media/tv/new/season/e1.mkv")
	delete(f.nodes, "/srv/media/tv/new/season")
	w3 := again(t, w.Storage)
	covers(t, "deleted", w3, map[string]bool{"/srv/media/tv/new": true, "/srv/media/tv/new/season": false})
	if leftOut(w3, "/srv/media/tv/new/season") != nil {
		t.Error("a deleted folder was reported as left out")
	}

	// Made again under another number, the record follows it.
	f.mkdir("/srv/media/tv/new/season")
	w4 := again(t, w3.Storage)
	live, _ := f.Inspect("/srv/media/tv/new/season")
	if was, _ := w4.Storage.Directory("/srv/media/tv/new/season"); was != live {
		t.Errorf("recorded %+v for a folder made again, want %+v", was, live)
	}
}

// What a start would refuse the run for is left out, and the rest of the library is not.
func TestRewalk_ALateMountNeedsWhatAStartAsksOfIt(t *testing.T) {
	f, s := admitFixture(t)
	f.mount("/srv/media/late", "nfs4").mkfile("/srv/media/late/films/a.mkv")
	f.mount("/srv/media/disk", "ext4").mkfile("/srv/media/disk/b.mkv")
	f.mount("/srv/media/later", "nfs4").mkfile("/srv/media/later/c.mkv") // declared
	f.readDirs = 0
	w := again(t, s)
	covers(t, "late", w, map[string]bool{"/srv/media/late": false, "/srv/media/late/films": false,
		"/srv/media/disk": true, "/srv/media/later": true, "/srv/media/tv/show": true})
	r := leftOut(w, "/srv/media/late")
	if r == nil || r.Declaration != "/srv/media/late" || !strings.Contains(r.Detail, "non-local (nfs4)") {
		t.Errorf("the undeclared mount is refused with %+v", r)
	}
	if leftOut(w, "/srv/media/late/films") != nil {
		t.Error("a folder beneath the refused mount has a refusal of its own")
	}

	// Gone again, its mountpoint was never read as anything else and is a plain new folder.
	delete(f.nodes, "/srv/media/late/films/a.mkv")
	delete(f.nodes, "/srv/media/late/films")
	delete(f.table, "/srv/media/late")
	f.remake("/srv/media/late")
	covers(t, "gone", again(t, w.Storage), map[string]bool{"/srv/media/late": true})
}

// A mount a walk accepted is held to as one the start met: away, its bare mountpoint is no
// library folder, and back, it is read again.
func TestRewalk_AMountThatArrivesLeavesAndReturns(t *testing.T) {
	for _, dir := range []string{"/srv/media/disk", "/srv/media/later", "/srv/media/nas"} {
		f, s := admitFixture(t)
		if f.nodes[dir] == nil {
			f.mount(dir, map[bool]string{true: "ext4", false: "nfs4"}[dir == "/srv/media/disk"])
		}
		f.mkdir(dir + "/season")
		w := again(t, s)
		covers(t, "arrived", w, map[string]bool{dir: true, dir + "/season": true})

		mount, season := f.nodes[dir], f.nodes[dir+"/season"]
		delete(f.nodes, dir+"/season")
		delete(f.table, dir)
		f.remake(dir)
		for range 2 {
			w = again(t, w.Storage)
			covers(t, "away", w, map[string]bool{dir: false, "/srv/media/tv": true})
			if leftOut(w, dir) == nil {
				t.Errorf("nothing says why %s is not read", dir)
			}
		}

		f.nodes[dir], f.nodes[dir+"/season"], f.table[dir] = mount, season, true
		w = again(t, w.Storage)
		covers(t, "back", w, map[string]bool{dir: true, dir + "/season": true})

		// Another disk in its place is not it, although a start would take it.
		f.mount(dir, "ext4")
		covers(t, "another", again(t, w.Storage), map[string]bool{dir: false})
	}
}

// A mount that is moved keeps its name: its old mountpoint looks as it does while the mount is
// away. Back there it is read again, as the very storage recorded of it.
func TestRewalk_AMountMovedAndMovedBack(t *testing.T) {
	const nas, later = "/srv/media/nas", "/srv/media/later"
	f, s := admitFixture(t)
	mount, films := f.nodes[nas], f.nodes[nas+"/films"]
	move := func(from, to string) {
		for _, dir := range []string{from, from + "/films", to} {
			delete(f.nodes, dir)
		}
		delete(f.table, from)
		f.mkdir(from)
		f.nodes[to], f.nodes[to+"/films"], f.table[to] = mount, films, true
	}
	move(nas, later)
	w := again(t, s)
	covers(t, "moved", w, map[string]bool{nas: false, later: false})
	if r := leftOut(w, later); r == nil || !strings.Contains(r.Detail, "it was read under "+nas) {
		t.Errorf("%s is left out with %+v", later, r)
	}
	move(later, nas)
	w = again(t, w.Storage)
	covers(t, "moved back", w, map[string]bool{nas: true, nas + "/films": true, later: true}) // later is a plain new folder
}

// What a walk took is held to by later ones: the bare folder beneath a bind mount, which is on
// the same device, and a folder read through a link that is gone since.
func TestRewalk_WhatAWalkTookIsHeldToAsWell(t *testing.T) {
	f, s := admitFixture(t)
	f.mkdir("/srv/spare2").bind("/srv/media/late", "/srv/spare2")
	w := again(t, s)
	covers(t, "bound", w, map[string]bool{"/srv/media/late": true})
	delete(f.binds, "/srv/media/late")
	delete(f.table, "/srv/media/late")
	f.mkdir("/srv/media/late")
	covers(t, "unbound", again(t, w.Storage), map[string]bool{"/srv/media/late": false})

	f, s = admitFixture(t)
	f.mkdir("/srv/media/z-new").symlink("/srv/media/e-link", "/srv/media/z-new")
	w = again(t, s)
	covers(t, "linked", w, map[string]bool{"/srv/media/e-link": true})
	delete(f.nodes, "/srv/media/e-link")
	f.mount("/srv/media/z-new", "ext4")
	covers(t, "mounted over", again(t, w.Storage), map[string]bool{"/srv/media/z-new": false})
}

// A folder deleted while the walk is on its way to it is an ordinary deletion.
func TestRewalk_AFolderDeletedMeanwhileIsNotReported(t *testing.T) {
	f, s := admitFixture(t)
	s.check.Fresh = func() Platform {
		return during{f, func(dir string) {
			if dir == "/srv/media/tv" {
				delete(f.nodes, "/srv/media/tv/show")
			}
		}}
	}
	w, err := s.Rewalk(context.Background(), goneFrom(s))
	if err != nil {
		t.Fatal(err)
	}
	if r := leftOut(w, "/srv/media/tv/show"); r != nil {
		t.Errorf("a deleted folder is reported: %v", r)
	}
	covers(t, "deleted", w, map[string]bool{"/srv/media/tv": true, "/srv/media/tv/show": false})
}

// Storage that changed since the start stays out, also where a start would accept it.
func TestRewalk_WhatTheStartSawIsNeverReplaced(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *fakeFS)
		dir    string
	}{
		"a local mount over a covered folder": {func(f *fakeFS) { f.mount("/srv/media/tv/show", "ext4") }, "/srv/media/tv/show"},
		"a bind mount over a covered folder": {func(f *fakeFS) { f.mkdir("/srv/other"); f.bind("/srv/media/tv/show", "/srv/other") },
			"/srv/media/tv/show"},
		"another root":             {func(f *fakeFS) { f.mount("/srv/media", "ext4").mkdir("/srv/media/tv") }, "/srv/media"},
		"a root that is not there": {func(f *fakeFS) { delete(f.nodes, "/srv/media") }, "/srv/media"},
		"a covered link that leads nowhere": {func(f *fakeFS) { f.nodes["/srv/media/a-link"].link = "/srv/media/nowhere" },
			"/srv/media/a-link"},
		"a folder the start could not list": {func(f *fakeFS) { delete(f.readErr, "/srv/media/unlisted") }, "/srv/media/unlisted"},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := admitFixture(t)
			was := s.covered[tc.dir]
			tc.change(f)
			w := again(t, s)
			w = again(t, w.Storage)
			covers(t, "changed", w, map[string]bool{tc.dir: false})
			if leftOut(w, tc.dir) == nil {
				t.Errorf("nothing says why %s is not read: %v", tc.dir, w.LeftOut)
			}
			if w.Storage.covered[tc.dir] != was {
				t.Errorf("the record of %s was replaced", tc.dir)
			}
		})
	}
}

// One folder is read under one path, whichever names come and go.
func TestRewalk_OneFolderIsReadUnderOnePath(t *testing.T) {
	f, s := admitFixture(t)
	f.bind("/srv/media/a-copy", "/srv/media/tv") // before it in the walk's order
	f.symlink("/srv/media/a-show", "/srv/media/tv/show")
	w := again(t, s)
	covers(t, "copied", w, map[string]bool{"/srv/media/a-copy": false, "/srv/media/a-show": false, "/srv/media/tv/show": true})

	// Moved, it is read under its new path, and under the old one when it is moved back.
	f, s = admitFixture(t)
	show := f.nodes["/srv/media/tv/show"]
	delete(f.nodes, "/srv/media/tv/show")
	f.nodes["/srv/media/tv/moved"] = show
	w = again(t, s)
	covers(t, "moved", w, map[string]bool{"/srv/media/tv/moved": true, "/srv/media/tv/show": false})
	f.symlink("/srv/media/tv/show", "/srv/media/tv/moved")
	w = again(t, w.Storage)
	covers(t, "linked from the old name", w, map[string]bool{"/srv/media/tv/moved": true, "/srv/media/tv/show": false})
	if _, refused := w.Storage.Admit("/srv/media/tv/show"); refused == nil {
		t.Error("the old name of a moved folder is admitted beside the new one")
	}
	delete(f.nodes, "/srv/media/tv/moved")
	f.nodes["/srv/media/tv/show"] = show
	w = again(t, w.Storage)
	covers(t, "moved back", w, map[string]bool{"/srv/media/tv/moved": false, "/srv/media/tv/show": true})

	// A folder read through a link is read by its own name once the link is gone, and stays so.
	link := f.nodes["/srv/media/c-link"]
	delete(f.nodes, "/srv/media/c-link")
	w = again(t, w.Storage)
	covers(t, "unlinked", w, map[string]bool{"/srv/media/store": true, "/srv/media/store/films": true})
	f.nodes["/srv/media/c-link"] = link
	covers(t, "linked again", again(t, w.Storage), map[string]bool{"/srv/media/store": true, "/srv/media/c-link": false})

	// A new link to a new folder is one folder too, and what it led to is known by it.
	f, s = admitFixture(t)
	f.mkdir("/srv/media/z-new/sub").symlink("/srv/media/e-link", "/srv/media/z-new")
	w = again(t, s)
	covers(t, "new link", w, map[string]bool{"/srv/media/e-link/sub": true, "/srv/media/z-new": false})
	delete(f.nodes, "/srv/media/e-link")
	covers(t, "new link gone", again(t, w.Storage), map[string]bool{"/srv/media/z-new/sub": true})

	// Storage first met under an excluded name since the start is excluded under every name.
	f, s = admitFixture(t)
	f.remake("/srv/media/hidden")
	f.remake("/srv/media/skip")
	f.symlink("/srv/media/z-link", "/srv/media/skip")
	w = again(t, s)
	covers(t, "excluded under another name", w, map[string]bool{"/srv/media/b-link": false, "/srv/media/z-link": false})

	// So is an excluded folder that is new altogether, also where it is a mount shown twice.
	f, s = admitFixture(t)
	s.check.Excluded = func(dir string) bool { return strings.HasSuffix(dir, "/extras") }
	f.mkdir("/srv/media/tv/extras/sub").bind("/srv/media/z-extras", "/srv/media/tv/extras")
	w = again(t, s)
	covers(t, "a new excluded folder", w, map[string]bool{"/srv/media/tv/extras": false, "/srv/media/z-extras": false})
}

// Ledger rows, undo records and withheld paths go by the name a folder is read by, so a pass
// keeps that name for as long as it leads there, whatever sorts before it now.
func TestRewalk_AFolderKeepsTheNameItIsReadBy(t *testing.T) {
	for _, tc := range []struct{ name, link, to, remade, stays string }{
		{"a link to a folder", "/srv/media/a-show", "/srv/media/tv/show", "", "/srv/media/tv/show"},
		{"and the folder made again", "/srv/media/a-show", "/srv/media/tv/show", "/srv/media/tv/show", "/srv/media/tv/show"},
		{"a link to what is read through a link", "/srv/media/a-first", "/srv/media/real", "", "/srv/media/a-link"},
		{"and the folder made again", "/srv/media/a-first", "/srv/media/real", "/srv/media/real", "/srv/media/a-link"},
		{"a link beneath a link", "/srv/media/a-first", "/srv/media/real/sub", "/srv/media/real/sub", "/srv/media/a-link/sub"},
	} {
		t.Run(tc.name+" "+tc.link, func(t *testing.T) {
			f, s := admitFixture(t)
			f.symlink(tc.link, tc.to)
			if tc.remade != "" {
				f.remake(tc.remade)
			}
			w := again(t, s)
			covers(t, "linked", w, map[string]bool{tc.link: false, tc.stays: true})
			f.remake(tc.to)
			w = again(t, w.Storage)
			covers(t, "made again later", w, map[string]bool{tc.link: false, tc.stays: true})
		})
	}

	// The name stops leading there. The next one takes over and is kept in its turn.
	f, s := admitFixture(t)
	link := f.nodes["/srv/media/a-link"]
	delete(f.nodes, "/srv/media/a-link")
	w := again(t, s)
	covers(t, "link removed", w, map[string]bool{"/srv/media/real": true, "/srv/media/real/sub": true})
	f.nodes["/srv/media/a-link"] = link
	f.remake("/srv/media/real")
	f.remake("/srv/media/real/sub")
	w = again(t, w.Storage)
	covers(t, "link back and the folder made again", w, map[string]bool{"/srv/media/a-link": false, "/srv/media/real": true, "/srv/media/real/sub": true})

	// Moved, with a link left at the old name: that still leads there.
	f, s = admitFixture(t)
	f.nodes["/srv/media/tv/moved"] = f.nodes["/srv/media/tv/show"]
	delete(f.nodes, "/srv/media/tv/show")
	f.symlink("/srv/media/tv/show", "/srv/media/tv/moved")
	w = again(t, s)
	covers(t, "moved behind a link", w, map[string]bool{"/srv/media/tv/moved": false, "/srv/media/tv/show": true})

	// Beneath a library root that is itself a link.
	f = newFS().mkfile("/data/lib/tv/show/a.mkv").symlink("/srv/lib", "/data/lib")
	res := startOf(f, nil, "/srv/lib")
	f.symlink("/data/lib/a-show", "/data/lib/tv/show").remake("/data/lib/tv/show")
	w = again(t, res.Storage)
	covers(t, "a linked root", w, map[string]bool{"/srv/lib/a-show": false, "/srv/lib/tv/show": true})
}

// An excluded folder is looked at when it is new and not on every pass.
func TestRewalk_AnExcludedFolderIsLeftAlone(t *testing.T) {
	f, s := admitFixture(t)
	s.check.Excluded = func(dir string) bool { return dir == "/srv/media/skip" || dir == "/srv/media/new-skip" }
	f.mkdir("/srv/media/new-skip")
	w := again(t, s)
	for _, dir := range []string{"/srv/media/skip", "/srv/media/new-skip"} {
		f.failStat(dir, errors.New("stale file handle"))
	}
	w = again(t, w.Storage)
	for _, dir := range []string{"/srv/media/skip", "/srv/media/new-skip"} {
		if leftOut(w, dir) != nil {
			t.Errorf("a later walk looked at %s: %v", dir, leftOut(w, dir))
		}
	}
	covers(t, "beside them", w, map[string]bool{"/srv/media/tv/show": true})
}

func TestRewalk_AnEmptiedRootIsLeftOutUntilItHoldsSomething(t *testing.T) {
	f := newFS().mkdir("/srv/films").mkdir("/srv/tv/show")
	s := startOf(f, nil, "/srv/films", "/srv/tv").Storage
	w := again(t, s)
	covers(t, "one empty from the start", w, map[string]bool{"/srv/films": true, "/srv/tv": true})
	f.mkfile("/srv/films/a.mkv")
	show := f.nodes["/srv/tv/show"]
	delete(f.nodes, "/srv/tv/show")
	w = again(t, w.Storage)
	covers(t, "the other emptied", w, map[string]bool{"/srv/films": true, "/srv/tv": false})
	if r := leftOut(w, "/srv/tv"); r == nil || !strings.Contains(r.Detail, "empty") {
		t.Errorf("the emptied root is left out with %+v", r)
	}
	delete(f.nodes, "/srv/films/a.mkv")
	f.nodes["/srv/tv/show"] = show
	covers(t, "swapped over", again(t, w.Storage), map[string]bool{"/srv/films": false, "/srv/tv": true})
}

// A folder that could not be read once is asked about again.
func TestRewalk_AFailureIsNotRemembered(t *testing.T) {
	f, s := admitFixture(t)
	f.mkdir("/srv/media/new/sub").failRead("/srv/media/new", errors.New("input/output error"))
	f.failRead("/srv/media/tv", fs.ErrPermission)
	w := again(t, s)
	covers(t, "failing", w, map[string]bool{"/srv/media/new": false, "/srv/media/tv": false, "/srv/media/nas": true})
	if r := leftOut(w, "/srv/media/new"); r == nil || !strings.Contains(r.Detail, "input/output error") {
		t.Errorf("the unreadable folder is left out with %+v", r)
	}
	if _, recorded := w.Storage.Directory("/srv/media/new"); recorded {
		t.Error("a folder that could not be listed is in the record")
	}
	delete(f.readErr, "/srv/media/new")
	delete(f.readErr, "/srv/media/tv")
	covers(t, "repaired", again(t, w.Storage), map[string]bool{"/srv/media/new/sub": true, "/srv/media/tv/show": true})
}

func TestRewalk_ANewAutomountIsRecordedAsWhatItMounts(t *testing.T) {
	const at = "/srv/media/later" // declared
	f, s := admitFixture(t)
	f.idleAutomount(at, func() { f.mount(at, "nfs4").mkdir(at + "/films") })
	w := again(t, s)
	covers(t, "opened", w, map[string]bool{at: true, at + "/films": true})
	live, _ := f.Inspect(at)
	if was, _ := w.Storage.Directory(at); was != live {
		t.Errorf("recorded %+v, want the mount %+v", was, live)
	}
}

// during calls then after each listing the walk makes.
type during struct {
	*fakeFS
	then func(dir string)
}

func (d during) ReadDir(dir string) (Info, []Entry, error) {
	info, ents, err := d.fakeFS.ReadDir(dir)
	d.then(dir)
	return info, ents, err
}

func TestRewalk_ACancelledWalkStopsAndReturnsNothing(t *testing.T) {
	f, s := admitFixture(t)
	f.mkdir("/srv/media/aa")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	last := ""
	s.check.Fresh = func() Platform {
		return during{f, func(dir string) {
			last = dir
			if dir == "/srv/media/aa" {
				cancel()
			}
		}}
	}
	w, err := s.Rewalk(ctx, goneFrom(s))
	if !errors.Is(err, context.Canceled) || w.Coverage != nil || w.Storage != nil {
		t.Errorf("a cancelled walk returned %+v, %v", w, err)
	}
	if last != "/srv/media/aa" {
		t.Errorf("the walk went on to %s after it was cancelled", last)
	}
	if _, ok := s.Directory("/srv/media/aa"); ok {
		t.Error("the cancelled walk wrote to the record")
	}
}

// A folder that is another one at every look is left out, and the walk ends.
func TestRewalk_AFolderThatKeepsChangingIsLeftOut(t *testing.T) {
	f, s := admitFixture(t)
	f.mkdir("/srv/media/new")
	s.check.Fresh = func() Platform {
		f.remake("/srv/media/new") // each question is asked of a fresh view
		return keepsChanging{f}
	}
	w, err := s.Rewalk(context.Background(), goneFrom(s))
	if err != nil {
		t.Fatal(err)
	}
	covers(t, "changing", w, map[string]bool{"/srv/media/new": false, "/srv/media/tv": true})
	if r := leftOut(w, "/srv/media/new"); r == nil || !strings.Contains(r.Detail, "changed") {
		t.Errorf("it is left out with %+v", r)
	}
}

type keepsChanging struct{ *fakeFS }

func (k keepsChanging) ReadDir(dir string) (Info, []Entry, error) {
	if dir == "/srv/media/new" {
		k.remake(dir)
	}
	return k.fakeFS.ReadDir(dir)
}

func TestRewalk_WithoutAFreshViewThereIsNoWalk(t *testing.T) {
	s := &Storage{}
	if _, err := s.Rewalk(context.Background(), goneFrom(s)); !errors.Is(err, ErrNoFreshView) {
		t.Errorf("err = %v, want %v", err, ErrNoFreshView)
	}
}

// A name on storage that is away is not gone: ledger rows, undo records and withheld paths go by
// it, and a folder read under its next name would not be held by any of them.
func TestRewalk_ANameWhoseStorageIsAwayIsNotReplaced(t *testing.T) {
	const films, mount, second = "/srv/media/films", "/srv/media/a-links", "/srv/a-second"
	for name, tc := range map[string]struct {
		holder string // of the link
		away   func(f *fakeFS)
	}{
		"its bare mountpoint is there": {mount, func(f *fakeFS) { delete(f.table, mount); f.remake(mount) }},
		"its mountpoint is gone":       {mount, func(f *fakeFS) { delete(f.table, mount); delete(f.nodes, mount) }},
		"a root that is empty":         {second, func(*fakeFS) {}},
		"a root on other storage":      {second, func(f *fakeFS) { f.mount(second, "ext4").mkfile(second + "/other.mkv") }},
		"a root that is gone":          {second, func(f *fakeFS) { delete(f.nodes, second) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFS().mkfile(films + "/sub/a.mkv").mkfile("/srv/media/tv/b.mkv").mkdir(second)
			if tc.holder == mount {
				f.mount(mount, "ext4")
			}
			link := tc.holder + "/films"
			f.symlink(link, films)
			s := startOf(f, nil, second, "/srv/media").Storage
			holder, at := f.nodes[tc.holder], f.nodes[link]
			delete(f.nodes, link)
			tc.away(f)
			w := again(t, s)
			for range 2 {
				covers(t, "away", w, map[string]bool{films: false, films + "/sub": false, "/srv/media/tv": true})
				if r := leftOut(w, films); r == nil || !r.SinceStart || !strings.Contains(r.Detail, "it was read under "+link) {
					t.Errorf("films is left out with %+v", r)
				}
				w = again(t, w.Storage)
			}
			for path := range f.nodes {
				if lexicallyBeneath(path, tc.holder) {
					delete(f.nodes, path)
				}
			}
			f.nodes[tc.holder], f.nodes[link] = holder, at
			f.table[mount] = tc.holder == mount
			w = again(t, w.Storage)
			covers(t, "back", w, map[string]bool{films: false, link: true, link + "/sub": true})

			// Deleted from storage that is there, it is gone, and the next name is read.
			delete(f.nodes, link)
			f.mkdir(tc.holder + "/beside")
			covers(t, "deleted", again(t, w.Storage), map[string]bool{films: true, films + "/sub": true})
		})
	}
}

// A library root read through a link in another root is read by its own name once the link is
// deleted, and never drops out without a word.
func TestRewalk_ARootReadThroughALinkDoesNotDropOut(t *testing.T) {
	const first, second = "/srv/first", "/srv/second"
	fixture := func() (*fakeFS, *Storage) {
		f := newFS().mkfile(first+"/a.mkv").mkfile(second+"/tv/b.mkv").symlink(first+"/link", second)
		return f, startOf(f, nil, first, second).Storage
	}
	f, s := fixture()
	w := again(t, s)
	covers(t, "linked", w, map[string]bool{first + "/link/tv": true, second: false})
	if r := leftOut(w, second); r != nil {
		t.Errorf("a root the start reported as read elsewhere is reported again: %v", r)
	}
	link := f.nodes[first+"/link"]
	delete(f.nodes, first+"/link")
	w = again(t, w.Storage)
	covers(t, "deleted", w, map[string]bool{second: true, second + "/tv": true})
	if !slices.Contains(w.Mounts, second) || !slices.Contains(w.Renamed, second) {
		t.Error("the root is not reported as accepted")
	}
	f.nodes[first+"/link"] = link
	covers(t, "linked again", again(t, w.Storage), map[string]bool{second: true, second + "/tv": true, first + "/link": false})

	for name, change := range map[string]func(f *fakeFS){
		"the link's root is away":      func(f *fakeFS) { delete(f.nodes, first+"/link"); delete(f.nodes, first+"/a.mkv"); f.remake(first) },
		"the link's root is emptied":   func(f *fakeFS) { delete(f.nodes, first+"/link"); delete(f.nodes, first+"/a.mkv") },
		"the link cannot be reached":   func(f *fakeFS) { f.failRead(first, fs.ErrPermission) },
		"the root is on other storage": func(f *fakeFS) { delete(f.nodes, first+"/link"); f.mount(second, "ext4").mkfile(second + "/c.mkv") },
		"the root is gone":             func(f *fakeFS) { delete(f.nodes, second) },
	} {
		t.Run(name, func(t *testing.T) {
			f, s := fixture()
			change(f)
			w := again(t, s)
			covers(t, "changed", w, map[string]bool{second: false})
			if r := leftOut(w, second); r == nil || !r.SinceStart {
				t.Errorf("the root is left out with %+v", r)
			}
		})
	}
}

// hung fails the test on any look at or beneath a mount that has stopped answering.
type hung struct {
	*fakeFS
	t  *testing.T
	at string
}

func (h hung) touch(path string) {
	h.t.Helper()
	to, err := h.resolveLinks(path, 0)
	if err != nil {
		to = cleanPath(path)
	}
	if withinResolved(to, h.at) {
		h.t.Errorf("the walk looked at %s, which leads to a mount that does not answer", path)
	}
}

func (h hung) Inspect(p string) (Info, error) { h.touch(p); return h.fakeFS.Inspect(p) }
func (h hung) ReadDir(p string) (Info, []Entry, error) {
	h.touch(p)
	return h.fakeFS.ReadDir(p)
}
func (h hung) Resolve(p string) (string, error)  { h.touch(p); return h.fakeFS.Resolve(p) }
func (h hung) FSType(p string) (string, error)   { h.touch(p); return h.fakeFS.FSType(p) }
func (h hung) MountPoint(p string) (bool, error) { h.touch(p); return h.fakeFS.MountPoint(p) }
func (h hung) Readlink(p string) (string, error) {
	if withinResolved(cleanPath(p), h.at) {
		h.touch(p)
	}
	return h.fakeFS.Readlink(p)
}

// A mount refused for its type alone is refused from the mount table. One that has stopped
// answering, and that nobody declared, would otherwise hold up every pass and the shutdown.
func TestRewalk_AMountRefusedByItsTypeIsNotTouched(t *testing.T) {
	for name, tc := range map[string]struct {
		at, path, declaration string
		links                 []string
		excluded              bool
	}{
		"a new mount":                {at: "/srv/media/late", path: "/srv/media/late", declaration: "/srv/media/late"},
		"over a folder already read": {at: "/srv/media/tv/show", path: "/srv/media/tv/show", declaration: "/srv/media/tv/show"},
		"links into it":              {at: "/srv/media/late", path: "/srv/media/late", declaration: "/srv/media/late", links: []string{"/srv/media/late/x", "/srv/media/late"}},
		"links to it outside":        {at: "/mnt/nas", path: "/mnt/nas", links: []string{"/mnt/nas/x", "/mnt/nas/deep/er", "../../mnt/nas"}},
		"excluded":                   {at: "/srv/media/late", excluded: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := admitFixture(t)
			f.mount(tc.at, "nfs4").mkdir(tc.at + "/x")
			f.mkdir("/srv/media/tv/links")
			for i, to := range tc.links {
				f.symlink("/srv/media/tv/links/"+string(rune('a'+i)), to)
			}
			if tc.excluded {
				was := s.check.Excluded
				s.check.Excluded = func(dir string) bool { return dir == tc.at || was(dir) }
			}
			s.check.Fresh = func() Platform { return hung{f, t, tc.at} }
			for range 2 {
				w, err := s.Rewalk(context.Background(), goneFrom(s))
				if err != nil {
					t.Fatal(err)
				}
				covers(t, name, w, map[string]bool{tc.at: false, "/srv/media/tv": true, "/srv/media/tv/links": true, "/srv/media/tv/links/a": false})
				said := 0
				for _, r := range w.LeftOut {
					if withinResolved(r.Path, "/srv/media/tv/links") {
						t.Errorf("a link has a line of its own: %v", r)
					}
					if r.Path == tc.path {
						said++
					}
				}
				if want := map[bool]int{false: 1, true: 0}[tc.excluded]; said != want {
					t.Errorf("%d reports about the mount, want %d: %v", said, want, w.LeftOut)
				}
				if r := leftOut(w, tc.path); r != nil && r.Declaration != tc.declaration {
					t.Errorf("the declaration named is %q, want %q", r.Declaration, tc.declaration)
				}
				s = w.Storage
			}
		})
	}
}

// Links whose end cannot be looked at are one report for each mount and cause, whatever they
// would have led to. One that leads nowhere is a broken link and none of a pass's business.
func TestRewalk_LinksThatCannotBeFollowedAreReportedOnce(t *testing.T) {
	f, s := admitFixture(t)
	f.mount("/srv/media/disk", "ext4").mkfile("/srv/media/disk/kept.mkv")
	s = again(t, s).Storage
	for _, name := range []string{"a", "b", "c"} {
		f.mkfile("/srv/media/disk/"+name+".mkv").failStat("/srv/media/disk/"+name+".mkv", errors.New("input/output error"))
		f.symlink("/srv/media/tv/"+name+".mkv", "/srv/media/disk/"+name+".mkv")
	}
	f.symlink("/srv/media/tv/nowhere", "/srv/media/none")
	w := again(t, s)
	if len(w.LeftOut) == 0 {
		t.Fatal("nothing is reported")
	}
	links := 0
	for _, r := range w.LeftOut {
		if r.Links {
			links++
			if r.Path != "/srv/media/disk" || !strings.Contains(r.Detail, "input/output error") || strings.Contains(r.Detail, ".mkv") {
				t.Errorf("the links are reported as %+v", r)
			}
		} else if lexicallyBeneath(r.Path, "/srv/media/tv") {
			t.Errorf("a link has a line of its own: %v", r)
		}
	}
	if links != 1 {
		t.Errorf("%d reports for three links to one broken disk, want one", links)
	}
}

// A folder that is moved is read by its new name, and by the first one again once it is back.
func TestRewalk_AFolderMovedAndMovedBack(t *testing.T) {
	const from, to = "/srv/media/tv/show", "/srv/media/tv/moved"
	f, s := admitFixture(t)
	folder := f.nodes[from]
	delete(f.nodes, from)
	f.nodes[to] = folder
	w := again(t, s)
	covers(t, "moved", w, map[string]bool{from: false, to: true})
	delete(f.nodes, to)
	f.nodes[from] = folder
	covers(t, "moved back", again(t, w.Storage), map[string]bool{from: true, to: false})
}

// An idle automount that nobody declared is left alone, since opening it mounts what it stands
// for. Once something else has opened it, it is judged by that.
func TestRewalk_ANewAutomountIsNotOpened(t *testing.T) {
	const at = "/srv/media/auto"
	f, s := admitFixture(t)
	opened := func() { f.mount(at, "ext4").mkdir(at + "/films") }
	f.idleAutomount(at, func() { t.Error("the walk opened the automount"); opened() })
	w := again(t, s)
	covers(t, "idle", w, map[string]bool{at: false})
	if r := leftOut(w, at); r == nil || r.Declaration != at {
		t.Errorf("the idle automount is left out with %+v", r)
	}
	delete(f.automount, at)
	opened()
	covers(t, "opened by another", again(t, w.Storage), map[string]bool{at: true, at + "/films": true})
}

// A mount gets a new device number each time it is mounted, which is no new reason.
func TestRewalk_ARefusalIsTheSameAfterARemount(t *testing.T) {
	f, s := admitFixture(t)
	f.mount("/srv/media/tv/show", "ext4")
	first := leftOut(again(t, s), "/srv/media/tv/show")
	f.mount("/srv/media/tv/show", "ext4")
	second := leftOut(again(t, s), "/srv/media/tv/show")
	if first == nil || second == nil || first.Detail != second.Detail {
		t.Errorf("mounted twice, it is refused with %v and with %v", first, second)
	}
}

// knownAs checks every name s knows a file by, the one it is asked by left out.
func knownAs(t *testing.T, when string, s *Storage, file string, want ...string) {
	t.Helper()
	got, all := s.OtherNames(file)
	slices.Sort(got)
	slices.Sort(want)
	if !all || !slices.Equal(got, want) {
		t.Errorf("%s: %s is also known as\n%v (all of them: %v), want\n%v", when, file, got, all, want)
	}
}

// What the ledger holds a film by can be written under any name of its folder, so a later walk
// keeps the names it meets as the start keeps its own.
func TestRewalk_KeepsTheNamesItMeets(t *testing.T) {
	const tv, copied = "/srv/media/tv/show/a.mkv", "/srv/media/u-copy/show/a.mkv"
	f, s := admitFixture(t)
	knownAs(t, "at the start", s, tv, copied)
	f.symlink("/srv/media/z-tv", "/srv/media/tv")
	f.bind("/srv/media/z-show", "/srv/media/tv/show")
	f.mkdir("/srv/media/z-new/sub").symlink("/srv/media/e-link", "/srv/media/z-new")
	f.symlink("/srv/media/f-link", "/srv/media/z-new")
	w := again(t, s)
	knownAs(t, "met since", w.Storage, tv, copied, "/srv/media/z-tv/show/a.mkv", "/srv/media/z-show/a.mkv")
	knownAs(t, "by a new name", w.Storage, "/srv/media/z-show/a.mkv", tv, copied, "/srv/media/z-tv/show/a.mkv")
	knownAs(t, "a new folder read under a link", w.Storage, "/srv/media/e-link/sub/b.mkv",
		"/srv/media/z-new/sub/b.mkv", "/srv/media/f-link/sub/b.mkv")
	knownAs(t, "a folder with one name", w.Storage, "/srv/media/a-link/c.mkv", "/srv/media/real/c.mkv")
	knownAs(t, "the start's own record", s, tv, copied)

	// Met again they are no news.
	if w2 := again(t, w.Storage); w2.Storage != w.Storage {
		t.Error("a walk that found nothing new made a new record")
	}
}

// A library root that a start declined can show another folder of the library since.
func TestRewalk_KeepsTheNameOfARootReadElsewhere(t *testing.T) {
	const root = "/srv/other"
	f := newFS().mkfile("/srv/media/films/a.mkv").mkfile("/srv/media/tv/b.mkv")
	f.bind(root, "/srv/media/films")
	s := startOf(f, nil, "/srv/media", root).Storage
	knownAs(t, "at the start", s, root+"/a.mkv", "/srv/media/films/a.mkv")
	f.bind(root, "/srv/media/tv")
	w := again(t, s)
	knownAs(t, "bound elsewhere", w.Storage, root+"/b.mkv", "/srv/media/tv/b.mkv")
	knownAs(t, "what it was bound to", w.Storage, "/srv/media/films/a.mkv")
}

// A name whose storage is away may still be what the ledger holds a film by, so it stays. One that
// leads to another folder now is a name of that one, and one that was deleted is none.
func TestRewalk_ANameStaysUntilItIsGone(t *testing.T) {
	const drive, films, other = "/srv/media/z-links", "/srv/media/films", "/srv/media/other"
	const link = drive + "/films"
	start := func() (*fakeFS, *Storage) {
		f := newFS().mkfile(films + "/a.mkv").mkfile(other + "/b.mkv")
		s := startOf(f, nil, "/srv/media").Storage
		f.mount(drive, "ext4").symlink(link, films).mkfile(drive + "/notes.txt")
		s = again(t, s).Storage
		knownAs(t, "met", s, films+"/a.mkv", link+"/a.mkv")
		return f, s
	}
	for name, lose := range map[string]func(f *fakeFS){
		"its bare mountpoint is there": func(f *fakeFS) { f.remake(drive) },
		"its mountpoint is gone":       func(f *fakeFS) { delete(f.nodes, drive) },
	} {
		t.Run(name, func(t *testing.T) {
			f, s := start()
			delete(f.table, drive)
			delete(f.nodes, link)
			delete(f.nodes, drive+"/notes.txt")
			lose(f)
			f.symlink("/srv/media/z-second", films) // so there is something new to write down
			knownAs(t, "away", again(t, s).Storage, films+"/a.mkv", link+"/a.mkv", "/srv/media/z-second/a.mkv")
		})
	}
	t.Run("it leads elsewhere", func(t *testing.T) {
		f, s := start()
		f.symlink("/srv/media/y-second", films)
		s = again(t, s).Storage
		f.nodes[link].link = other
		w := again(t, s)
		knownAs(t, "led on", w.Storage, films+"/a.mkv", "/srv/media/y-second/a.mkv")
		knownAs(t, "led on", w.Storage, other+"/b.mkv", link+"/b.mkv")
	})
}

// The mounts a walk reads under another name are reported: the storage of such a name can go away
// and take its mountpoint along, and it is not a removed link then.
func TestRewalk_ReportsTheMountsItReadsUnderAnotherName(t *testing.T) {
	f, s := admitFixture(t)
	f.bind("/srv/media/z-show", "/srv/media/tv/show")
	f.mount("/srv/media/z-disk", "ext4").symlink("/srv/media/e-disk", "/srv/media/z-disk")
	f.symlink("/srv/media/z-tv", "/srv/media/tv")
	w := again(t, s)
	for dir, want := range map[string]bool{"/srv/media/z-show": true, "/srv/media/z-disk": true, "/srv/media/z-tv": false, "/srv/media/tv/show": false} {
		if slices.Contains(w.OtherMounts, dir) != want {
			t.Errorf("%s reported as a mount read under another name = %v, want %v: %v", dir, !want, want, w.OtherMounts)
		}
	}
}
