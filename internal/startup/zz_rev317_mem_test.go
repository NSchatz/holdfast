package startup

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"
)

// treeFS is a big synthetic library held as maps, so a walk of it costs what the walk itself costs.
type treeFS struct {
	kids  map[string][]Entry // by real path
	ino   map[string]int
	links map[string]string // real path of the link -> real target
}

func (f *treeFS) real(p string) string {
	p = cleanPath(p)
	for {
		changed := false
		for d := p; d != "/"; d = filepath.Dir(d) {
			if to, ok := f.links[d]; ok {
				p, changed = filepath.Join(to, p[len(d):]), true
				break
			}
		}
		if !changed {
			return p
		}
	}
}
func (f *treeFS) Inspect(p string) (Info, error) {
	r := f.real(p)
	n, ok := f.ino[r]
	if !ok {
		return Info{}, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
	}
	return Info{IsDir: true, DevID: "dev:1", Region: Region{FS: "fsid:1:2", Node: strconv.Itoa(n)}}, nil
}
func (f *treeFS) ReadDir(p string) (Info, []Entry, error) {
	at, err := f.Inspect(p)
	return at, slices.Clone(f.kids[f.real(p)]), err
}
func (f *treeFS) Resolve(p string) (string, error) {
	r := f.real(p)
	if _, ok := f.ino[r]; !ok {
		return "", fs.ErrNotExist
	}
	return r, nil
}
func (f *treeFS) FSType(string) (string, error)     { return "ext4", nil }
func (f *treeFS) MountPoint(string) (bool, error)   { return false, nil }
func (f *treeFS) FreeBytes(string) (uint64, error)  { return 1 << 40, nil }
func (f *treeFS) ProbeWritable(string) error        { return nil }

func bigTree(folders, filesPer, linksPer int) *treeFS {
	f := &treeFS{kids: map[string][]Entry{}, ino: map[string]int{}, links: map[string]string{}}
	n := 0
	dir := func(p string) {
		if _, ok := f.ino[p]; ok {
			return
		}
		n++
		f.ino[p] = n
	}
	dir("/")
	dir("/srv")
	dir("/srv/media")
	dir("/srv/media/tv")
	dir("/state")
	f.kids["/srv/media"] = append(f.kids["/srv/media"], Entry{Name: "tv", IsDir: true})
	for l := range linksPer {
		g := fmt.Sprintf("/srv/media/by-%02d", l)
		dir(g)
		f.kids["/srv/media"] = append(f.kids["/srv/media"], Entry{Name: filepath.Base(g), IsDir: true})
	}
	for i := range folders {
		show := fmt.Sprintf("Synthetic Show Number %05d (2001) {tvdb-%06d}", i, i)
		p := "/srv/media/tv/" + show
		dir(p)
		f.kids["/srv/media/tv"] = append(f.kids["/srv/media/tv"], Entry{Name: show, IsDir: true})
		for k := range filesPer {
			f.kids[p] = append(f.kids[p], Entry{Name: fmt.Sprintf("%s - S01E%02d - Title [WEBDL-1080p].mkv", show, k)})
		}
		for l := range linksPer {
			g := fmt.Sprintf("/srv/media/by-%02d", l)
			f.links[g+"/"+show] = p
			f.kids[g] = append(f.kids[g], Entry{Name: show, IsLink: true})
		}
	}
	return f
}

func heapNow() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestRev317Memory(t *testing.T) {
	for _, linksPer := range []int{0, 1, 5} {
		f := bigTree(30000, 7, linksPer)
		c := Check{Roots: []string{"/srv/media"}, StateDir: "/state", Platform: f, Fresh: func() Platform { return f },
			IsMediaFile: func(b string) bool { return filepath.Ext(b) == ".mkv" }}
		base := heapNow()
		at := time.Now()
		res := Run(c)
		took := time.Since(at)
		if !res.Start {
			t.Fatalf("%+v", res.Causes)
		}
		all := heapNow() - base
		entries := len(res.Entries)
		res.Entries, res.Notices, res.Uncovered = nil, nil, nil
		s := res.Storage
		cov := res.Coverage
		res = Result{}
		kept := heapNow() - base
		names := len(s.names)
		s.names = nil
		without := heapNow() - base
		t.Logf("links per folder %d: walk %v, %d folders covered, result %.1f MiB; storage kept %.1f MiB, of which names %.2f MiB in %d entries",
			linksPer, took.Round(time.Millisecond), entries, float64(all)/(1<<20), float64(kept)/(1<<20), float64(kept-without)/(1<<20), names)
		runtime.KeepAlive(s)
		runtime.KeepAlive(cov)
		runtime.KeepAlive(f)
	}
}

// One folder that many links lead to: what noting them costs the walk.
func TestRev317ManyLinksToOneFolder(t *testing.T) {
	for _, n := range []int{100, 1000, 4000} {
		f := bigTree(1, 1, 0)
		show := f.kids["/srv/media/tv"][0].Name
		n0 := len(f.ino)
		f.ino["/srv/media/l"] = n0 + 1
		f.kids["/srv/media"] = append(f.kids["/srv/media"], Entry{Name: "l", IsDir: true})
		for i := range n {
			f.links[fmt.Sprintf("/srv/media/l/%05d", i)] = "/srv/media/tv/" + show
			f.kids["/srv/media/l"] = append(f.kids["/srv/media/l"], Entry{Name: fmt.Sprintf("%05d", i), IsLink: true})
		}
		at := time.Now()
		res := Run(Check{Roots: []string{"/srv/media"}, StateDir: "/state", Platform: f, Fresh: func() Platform { return f },
			IsMediaFile: func(b string) bool { return filepath.Ext(b) == ".mkv" }})
		took := time.Since(at)
		at = time.Now()
		got, all := res.Storage.OtherNames("/srv/media/tv/" + show + "/x.mkv")
		t.Logf("%d links to one folder: walk %v; OtherNames of one file %v gives %d names, all = %v", n, took, time.Since(at), len(got), all)
	}
}
