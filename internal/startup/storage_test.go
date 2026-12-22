package startup

import (
	"io/fs"
	"reflect"
	"syscall"
	"testing"
)

// The walk hands back what every covered directory WAS, and which checked paths it accepted:
// what a later question about a path's storage is answered against.
func TestStorage_RecordsEveryCoveredDirectoryAndWhatWasAccepted(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/tv/a.mkv")
	f.mount("/srv/media/nas", "nfs4")
	f.mkfile("/srv/media/nas/films/b.mkv")
	f.mkdir("/srv/media/closed").failRead("/srv/media/closed", fs.ErrPermission)
	f.mkdir("/scratch")
	c := storageCheck(f)
	c.ScratchDir = "/scratch"
	res := Run(c)
	if !res.Start {
		t.Fatalf("the fixture did not start: %+v", res.Causes)
	}

	if len(res.Coverage) != 4 {
		t.Fatalf("coverage = %v, want the root, nas, nas/films and tv", res.Coverage)
	}
	for _, dir := range res.Coverage {
		want, err := f.Inspect(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := res.Storage.Directory(dir); !ok || got != want {
			t.Errorf("Directory(%s) = %+v, %v, want %+v", dir, got, ok, want)
		}
	}
	if _, ok := res.Storage.Directory("/srv/media/closed"); ok {
		t.Error("a directory whose listing failed is recorded as covered")
	}

	var accepted []string
	for _, rec := range res.Storage.Accepted() {
		accepted = append(accepted, rec.Path)
	}
	if want := []string{"/srv/media", "/var/lib/holdfast", "/srv/media/nas"}; !reflect.DeepEqual(accepted, want) {
		t.Errorf("accepted = %v, want %v: the scratch directory is not storage a swap may happen on", accepted, want)
	}
	res.Storage.Accepted()[0].Path = "/changed"
	if got := res.Storage.Accepted()[0].Path; got != "/srv/media" {
		t.Errorf("a caller changed the snapshot: %s", got)
	}
}

// Every mount and every directory left out is reported under the path it was met at, whether or
// not it has a record: a later question about one must not take it for an ordinary folder.
func TestStorage_ReportsEveryMountAndEveryDirectoryItDidNotCover(t *testing.T) {
	f := newFS()
	f.mkfile("/srv/media/tv/a.mkv")
	f.mount("/srv/media/nas", "nfs4")
	f.symlink("/srv/media/a-link", "/srv/media/nas") // met first, so nas itself has no record
	f.mkdir("/srv/media/broken").failStat("/srv/media/broken", syscall.ENOTCONN)
	f.mkdir("/srv/media/closed").failRead("/srv/media/closed", fs.ErrPermission)
	f.mkdir("/elsewhere").symlink("/srv/media/out", "/elsewhere")
	f.mkdir("/srv/media/skip")
	c := storageCheck(f)
	c.Excluded = func(dir string) bool { return dir == "/srv/media/skip" }
	res := Run(c)

	if want := []string{"/srv/media/a-link", "/srv/media/nas"}; !reflect.DeepEqual(res.Mounts, want) {
		t.Errorf("mounts = %v, want %v", res.Mounts, want)
	}
	want := []string{"/srv/media/broken", "/srv/media/closed", "/srv/media/nas", "/srv/media/out", "/srv/media/skip"}
	if !reflect.DeepEqual(res.Uncovered, want) {
		t.Errorf("uncovered = %v, want %v", res.Uncovered, want)
	}
}

// A notice about a directory the walk did cover, here that the mount table could not be read when
// it got there, does not report that directory as left out.
func TestStorage_ACoveredDirectoryWithANoticeIsNotUncovered(t *testing.T) {
	f := newFS().hideMountTable()
	f.mkfile("/srv/media/tv/a.mkv")
	res := Run(storageCheck(f))
	if len(res.Notices) == 0 || res.Notices[0].Path != "/srv/media/tv" {
		t.Fatalf("the fixture gave no notice about tv: %+v", res.Notices)
	}
	if len(res.Uncovered) != 0 {
		t.Errorf("uncovered = %v, want none", res.Uncovered)
	}
}

// What a check refused is never recorded as accepted.
func TestStorage_AcceptsNothingTheCheckRefused(t *testing.T) {
	f := newFS()
	f.mkdir("/srv/media")
	f.mount("/srv/media/nas", "nfs4")
	c := storageCheck(f)
	c.Declarations = nil
	c.Roots = append(c.Roots, "/srv/gone")
	res := Run(c)
	if res.Start {
		t.Fatal("the fixture started")
	}
	for _, rec := range res.Storage.Accepted() {
		if rec.Path == "/srv/media/nas" || rec.Path == "/srv/gone" {
			t.Errorf("%s was refused and is recorded as accepted", rec.Path)
		}
	}
}

// storageCheck is one check over /srv/media with its NAS mount declared.
func storageCheck(f *fakeFS) Check {
	return Check{
		Roots:        []string{"/srv/media"},
		StateDir:     "/var/lib/holdfast",
		Declarations: []string{"/srv/media/nas"},
		IsMediaFile:  mediaByExt,
		Platform:     f,
	}
}
