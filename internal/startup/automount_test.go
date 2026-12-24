package startup

import "testing"

// An idle automount: a look at its path describes the trigger, and opening it mounts what it
// stands for. The walk has to record, classify and hold to later what it listed.

// idleAutomount lays an automount trigger at path. Opening path runs mount.
func (f *fakeFS) idleAutomount(path string, mount func()) *fakeFS {
	f.mount(path, "autofs")
	if f.automount == nil {
		f.automount = map[string]func(){}
	}
	f.automount[cleanPath(path)] = mount
	return f
}

func startOf(f *fakeFS, declarations []string, roots ...string) Result {
	fresh := func() Platform { return cached{f, map[string]string{}} }
	return Run(Check{Roots: roots, StateDir: "/var/lib/holdfast", Declarations: declarations,
		IsMediaFile: mediaByExt, Platform: fresh(), Fresh: fresh})
}

// cached answers for a path's type what it answered first, as the host's view does with the
// mount table it read: the trigger's type, for a path that was idle then.
type cached struct {
	*fakeFS
	types map[string]string
}

func (c cached) FSType(path string) (string, error) {
	if was, ok := c.types[path]; ok {
		return was, nil
	}
	typ, err := c.fakeFS.FSType(path)
	if err == nil {
		c.types[path] = typ
	}
	return typ, err
}

func TestAutomount_TheMountIsRecordedAndNotItsTrigger(t *testing.T) {
	const at = "/srv/media/auto"
	f := newFS().mkfile("/srv/media/tv/a.mkv")
	f.idleAutomount(at, func() { f.mount(at, "ext4").mkfile(at + "/film.mkv").mkdir(at + "/season") })
	res := startOf(f, nil, "/srv/media")
	if !res.Start {
		t.Fatalf("a local automount refused the start: %+v", res.Causes)
	}
	live, err := f.Inspect(at)
	if err != nil {
		t.Fatal(err)
	}
	if was, covered := res.Storage.Directory(at); !covered || was != live {
		t.Errorf("recorded %+v (covered %v), want the mount %+v", was, covered, live)
	}
	if rec, ok := recordFor(res, at); !ok || rec.Class != Local || rec.Type != "ext4" || rec.Kind != KindMount {
		t.Errorf("the record is %+v, want the mount's own", rec)
	}
	for _, dir := range []string{at, at + "/season"} {
		if _, refused := res.Storage.Admit(dir); refused != nil {
			t.Errorf("%s is refused after the start that listed it: %v", dir, refused)
		}
	}
}

func TestAutomount_WhatItMountsNeedsItsDeclaration(t *testing.T) {
	const at = "/srv/media/auto"
	layout := func() *fakeFS {
		f := newFS().mkdir("/srv/media/tv")
		return f.idleAutomount(at, func() { f.mount(at, "nfs4").mkfile(at + "/film.mkv") })
	}
	res := startOf(layout(), nil, "/srv/media")
	if causes := causesOf(res, CauseNotLocal); res.Start || len(causes) != 1 ||
		causes[0].Detail != "non-local (nfs4)" || causes[0].Declaration != at {
		t.Errorf("start %v over an undeclared NFS automount, causes %+v; want one naming nfs4 and %s", res.Start, res.Causes, at)
	}
	if res := startOf(layout(), []string{at}, "/srv/media"); !res.Start {
		t.Errorf("a declared automount refused the start: %+v", res.Causes)
	}
}

func TestAutomount_ALibraryRootThatIsOne(t *testing.T) {
	f := newFS()
	f.idleAutomount("/srv/media", func() { f.mount("/srv/media", "xfs").mkfile("/srv/media/film.mkv") })
	res := startOf(f, nil, "/srv/media")
	if !res.Start {
		t.Fatalf("a root that is a local automount refused the start: %+v", res.Causes)
	}
	if live, _ := f.Inspect("/srv/media"); res.Storage.covered["/srv/media"] != live {
		t.Errorf("recorded %+v, want the mount %+v", res.Storage.covered["/srv/media"], live)
	}
	if hasNotice(res, NoticeEmptyRoot, "/srv/media") {
		t.Error("a root holding a film was reported empty")
	}

	f = newFS()
	f.idleAutomount("/srv/media", func() { f.mount("/srv/media", "nfs4") })
	if res := startOf(f, nil, "/srv/media"); res.Start || !hasCause(res, CauseNotLocal, "/srv/media") {
		t.Errorf("an undeclared NFS automount as a root started: %+v", res.Causes)
	}
}

// The region rule holds for what the trigger mounts: storage walked elsewhere is not walked
// again through it.
func TestAutomount_StorageAlreadyWalkedIsNotWalkedAgain(t *testing.T) {
	const at = "/srv/media/z-auto"
	layout := func() *fakeFS {
		f := newFS().mkfile("/srv/media/films/a.mkv")
		return f.idleAutomount(at, func() { delete(f.nodes, at); f.bind(at, "/srv/media/films") })
	}
	res := startOf(layout(), nil, "/srv/media")
	if _, covered := res.Storage.Directory(at); covered || len(res.Entries[at]) != 0 || !hasNotice(res, NoticeRegionWalked, at) {
		t.Errorf("films was walked a second time through the automount: coverage %v", res.Coverage)
	}
	res = startOf(layout(), nil, "/srv/media/films", at)
	if _, covered := res.Storage.Directory(at); covered || !hasNotice(res, NoticeRegionWalked, at) {
		t.Errorf("a root's storage was walked a second time through another root: coverage %v", res.Coverage)
	}
}

// It holds the other way round as well: storage first met through an automount is walked there,
// and not again where it is shown a second time.
func TestAutomount_WhatItMountsIsWalkedOnce(t *testing.T) {
	const at, again = "/srv/media/a-auto", "/srv/media/z-again"
	f := newFS().mkfile("/mnt/nas/a.mkv").mkfile("/srv/media/films/b.mkv").bind(again, "/mnt/nas")
	f.idleAutomount(at, func() { delete(f.nodes, at); f.bind(at, "/mnt/nas") })
	res := startOf(f, nil, "/srv/media")
	if _, covered := res.Storage.Directory(at); !covered || len(res.Entries[at]) != 1 {
		t.Fatalf("what the automount mounted was not walked: coverage %v", res.Coverage)
	}
	if _, covered := res.Storage.Directory(again); covered || !hasNotice(res, NoticeRegionWalked, again) {
		t.Errorf("it was walked a second time under %s: coverage %v", again, res.Coverage)
	}
}
