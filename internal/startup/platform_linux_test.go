//go:build linux

package startup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// TestRegionFSKey_PrefersThePublishedFilesystemIdOverThePerMountDevice is the
// unit half of the region key, and it is the reason one filesystem mounted twice
// collapses to one region: Linux derives an unpublished f_fsid from the BACKING
// device, so two mounts of one filesystem answer with the same id even where
// their device numbers differ. Keyed on st_dev alone the walk would descend both
// and enumerate one source twice.
func TestRegionFSKey_PrefersThePublishedFilesystemIdOverThePerMountDevice(t *testing.T) {
	twoMountsOfOneFilesystem := []string{
		regionFSKey(11, 22, true, 2049), // first mount, its own device number
		regionFSKey(11, 22, true, 2050), // second mount, a separate superblock
	}
	if twoMountsOfOneFilesystem[0] != twoMountsOfOneFilesystem[1] {
		t.Fatalf("two mounts of one filesystem keyed as two regions: %v", twoMountsOfOneFilesystem)
	}
	if regionFSKey(11, 22, true, 2049) == regionFSKey(33, 44, true, 2049) {
		t.Fatal("two different filesystems collapsed into one region")
	}
	// No published id: fall back to the device number, which still tells two
	// mounted filesystems apart.
	if got := regionFSKey(0, 0, true, 2049); got != "dev:2049" {
		t.Fatalf("fallback key = %q, want the device number", got)
	}
	if regionFSKey(0, 0, false, 7) == regionFSKey(0, 0, false, 8) {
		t.Fatal("the fallback collapsed two devices")
	}
}

// TestSystemPlatform_ReadsTheRealHost keeps the platform layer from being dead
// code behind the substituted seam: the real one stats, lists, resolves,
// classifies and answers the mount-point question on a real directory.
func TestSystemPlatform_ReadsTheRealHost(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Film.mkv"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := System(nil, nil)

	info, err := p.Inspect(dir)
	if err != nil || !info.IsDir {
		t.Fatalf("Inspect(%s) = %+v, %v; want a directory", dir, info, err)
	}
	if info.DevID == "" || info.Region.FS == "" || info.Region.Node == "" {
		t.Fatalf("Inspect returned no storage identity: %+v", info)
	}
	subInfo, err := p.Inspect(sub)
	if err != nil {
		t.Fatal(err)
	}
	if subInfo.Region == info.Region {
		t.Fatal("two distinct directories of one filesystem shared a region key")
	}
	if subInfo.DevID != info.DevID {
		t.Fatal("a subdirectory of one filesystem reported a different mounted filesystem")
	}

	_, ents, err := p.ReadDir(dir)
	if err != nil || len(ents) != 2 {
		t.Fatalf("ReadDir = %v, %v; want the two entries", ents, err)
	}
	if got, err := p.Resolve(dir); err != nil || got == "" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	if _, err := p.Inspect(filepath.Join(dir, "nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing path reported %v, want fs.ErrNotExist - the decision reads that distinction", err)
	}
	typ, err := p.FSType(dir)
	if err != nil && !errors.Is(err, ErrMountInfoUnavailable) {
		t.Fatalf("FSType(%s) = %q, %v", dir, typ, err)
	}
	if _, err := p.MountPoint(dir); err != nil && !errors.Is(err, ErrMountInfoUnavailable) {
		t.Fatalf("MountPoint(%s) = %v", dir, err)
	}
	// The filesystem root of this container is a mount point in anyone's mount
	// table; a temp directory is not.
	if ok, err := p.MountPoint("/"); err == nil && !ok {
		t.Fatal("/ was not recognised as a mount point")
	}
}

// TestSystemPlatform_SeamsReplaceTheRealLookups: the two seams are what make
// every criterion testable on a gate with no network mount and no second
// filesystem, so they must actually take precedence.
func TestSystemPlatform_SeamsReplaceTheRealLookups(t *testing.T) {
	p := System(
		func(path string) (string, error) { return "nfs", nil },
		func(path string) (bool, error) { return true, nil },
	)
	if got, err := p.FSType("/anything"); got != "nfs" || err != nil {
		t.Fatalf("FSType = %q, %v; want the substituted lookup to answer", got, err)
	}
	if ok, err := p.MountPoint("/anything"); !ok || err != nil {
		t.Fatalf("MountPoint = %v, %v; want the substituted layout to answer", ok, err)
	}
}

// TestMountInfo_ParsesRealLinesAndRefusesADamagedTable. A half-read mount table
// would answer "not a mount point" for everything after the damage, so an
// unparseable file is an ERROR that classifies undetermined rather than a short
// list that silently answers no.
func TestMountInfo_ParsesRealLinesAndRefusesADamagedTable(t *testing.T) {
	good := strings.Join([]string{
		"23 28 0:21 / /proc rw,nosuid,nodev,noexec,relatime shared:12 - proc proc rw",
		"29 28 0:24 / /srv/my\\040media rw,relatime shared:15 - ext4 /dev/sdb1 rw",
		"31 29 0:25 /films /srv/my\\040media/tv rw,relatime - nfs4 nas:/films rw",
	}, "\n") + "\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	tbl, err := readMountInfo(path)
	if err != nil {
		t.Fatalf("readMountInfo: %v", err)
	}
	if !tbl.isMountPoint("/srv/my media") {
		t.Fatal("an escaped mount point was not unescaped")
	}
	if tbl.isMountPoint("/srv/my media/films") {
		t.Fatal("a path that is not a mount point was reported as one")
	}
	if got := tbl.typeFor("/srv/my media/tv/season1"); got != "nfs4" {
		t.Fatalf("typeFor under the deepest mount = %q, want nfs4", got)
	}
	if got := tbl.typeFor("/srv/my media/other"); got != "ext4" {
		t.Fatalf("typeFor = %q, want ext4", got)
	}

	bad := filepath.Join(dir, "damaged")
	if err := os.WriteFile(bad, []byte("23 28 0:21 / /proc rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMountInfo(bad); err == nil {
		t.Fatal("a damaged mount table parsed cleanly; every path after the damage would silently answer no")
	}
	if _, err := readMountInfo(filepath.Join(dir, "absent")); err == nil {
		t.Fatal("an absent mount table parsed cleanly")
	}
}

// TestSystemPlatform_TheStateDirectoryOnASymlinkedShareIsClassifiedByItsStorage
// is AC1's other subject - "a library root OR THE STATE DIRECTORY" - driven
// through the real platform layer, in the shape the research file calls the
// ordinary homelab reflex: state_dir pointed at a NAS share, here through a
// symbolic link, and not yet created. It is classified by the storage it WOULD
// be created on (Definitions), which is the longest existing prefix of its
// RESOLVED form, so the type lookup has to follow the link there too - or
// holdfast reports `local`, demands no opt-in, and opens a SQLite WAL on a
// network filesystem.
//
// The mount TABLE is a fixture read through mountInfoPath; every line of the
// lookup under test is production.
func TestSystemPlatform_TheStateDirectoryOnASymlinkedShareIsClassifiedByItsStorage(t *testing.T) {
	dir := realTempDir(t)
	nas := filepath.Join(dir, "nas")
	root := filepath.Join(dir, "media")
	for _, d := range []string{nas, root} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "share")
	if err := os.Symlink(nas, link); err != nil {
		t.Fatal(err)
	}
	mountinfoFixture(t, nas)

	stateDir := filepath.Join(link, "holdfast", "state")
	res := Run(Check{
		Roots:       []string{root},
		StateDir:    stateDir,
		IsMediaFile: mediaByExt,
		Platform:    System(nil, nil),
	})

	// Control: the library root, on the same temp filesystem but NOT through the
	// link, still classifies local - so this case is about the link and not about
	// the fixture blanketing everything.
	if rec, ok := recordFor(res, root); !ok || rec.Class != Local {
		t.Fatalf("the library root %s classified %+v, want local: the fixture is not wired in as intended", root, rec)
	}
	rec, ok := recordFor(res, stateDir)
	if !ok {
		t.Fatalf("no record for the state directory: %+v", res.Records)
	}
	if rec.Class != NonLocal || rec.Type != "nfs4" {
		t.Fatalf("the state directory %s classified %s (%s), want non-local (nfs4): it does not exist yet and the storage "+
			"it would be created on is %s, the nfs4 mount. record=%+v", stateDir, rec.Class, rec.Type, nas, rec)
	}
	if res.Start {
		t.Fatalf("the run started with the job store bound for a network filesystem, no opt-in declared: %+v", res.Causes)
	}
	if _, err := os.Stat(filepath.Join(nas, "holdfast")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused run left something behind on the state directory's storage: %v", err)
	}

	// AC11b: the declaration printed is one the malformed check accepts, and
	// feeding exactly it back starts the run against the same storage.
	decl := ""
	for _, c := range res.Causes {
		if c.Path == stateDir {
			decl = c.Declaration
		}
	}
	if decl == "" {
		t.Fatalf("no declaration was printed for the state directory: %+v", res.Causes)
	}
	again := Run(Check{
		Roots:        []string{root},
		StateDir:     stateDir,
		Declarations: []string{decl},
		IsMediaFile:  mediaByExt,
		Platform:     System(nil, nil),
	})
	if !again.Start {
		t.Fatalf("the declaration holdfast printed (%q) did not start the run: %+v", decl, again.Causes)
	}
}

// TestSystemFSType_ReportsMountInfoUnavailableRatherThanGuessing: where only the
// mount table could have settled a type, its absence is reported as such, which
// classifies the path undetermined and refuses the run unless it is opted in.
func TestSystemFSType_ReportsMountInfoUnavailableRatherThanGuessing(t *testing.T) {
	old := mountInfoPath
	mountInfoPath = filepath.Join(t.TempDir(), "absent")
	defer func() { mountInfoPath = old }()

	p := System(nil, nil)
	// A path whose magic number IS known still answers without the table (this
	// is why an ordinary local host starts with no /proc mounted).
	if _, err := p.MountPoint("/"); !errors.Is(err, ErrMountInfoUnavailable) {
		t.Fatalf("MountPoint with no mount table = %v, want ErrMountInfoUnavailable", err)
	}
	typ, err := p.FSType(t.TempDir())
	if err != nil && !errors.Is(err, ErrMountInfoUnavailable) {
		t.Fatalf("FSType = %q, %v; want either a magic-derived name or ErrMountInfoUnavailable", typ, err)
	}
	if err == nil && typ == "" {
		t.Fatal("FSType answered with no type and no error")
	}
}

// The real platform answers both questions from the directory it opened.
func TestSystem_ReadDirSaysWhatItOpened(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b", "a", "c"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := System(nil, nil)
	want, err := p.Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	// On a Platform of its own, so nothing the look above cached answers.
	got, ents, err := System(nil, nil).ReadDir(dir)
	if err != nil || got != want {
		t.Errorf("opened %+v (%v), want %+v", got, err, want)
	}
	if len(ents) != 3 || ents[0].Name != "a" || ents[2].Name != "c" {
		t.Errorf("entries %+v, want a, b, c in order", ents)
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ReadDir(pipe); err == nil {
		t.Error("a named pipe was listed")
	}
	if _, _, err := p.ReadDir(filepath.Join(dir, "none")); !os.IsNotExist(err) {
		t.Errorf("a missing directory answered %v, want %v", err, fs.ErrNotExist)
	}
}

// mountTableOf reads a mount table of these lines.
func mountTableOf(t *testing.T, lines ...string) (*mountTable, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return readMountInfo(path)
}

// The kernel writes a space, tab, newline and backslash in a name as octal, and every other
// byte as it is. So the only thing between two fields is an ASCII space: a name holding
// another kind of space is one field, whether it is the mount point or the directory of the
// source that a bind mount shows.
func TestMountInfo_ANameHoldingAnotherKindOfSpaceIsOneField(t *testing.T) {
	for name, space := range map[string]string{
		"no-break space": "\u00a0", "ideographic space": "\u3000", "next line": "\u0085",
		"vertical tab": "\v", "form feed": "\f", "carriage return": "\r",
	} {
		t.Run(name, func(t *testing.T) {
			tbl, err := mountTableOf(t, "29 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw",
				"31 29 0:25 /ex"+space+"port /srv/my"+space+"media rw,relatime - nfs4 nas:/ex"+space+"port rw")
			if err != nil {
				t.Fatalf("readMountInfo: %v", err)
			}
			mount := "/srv/my" + space + "media"
			if !tbl.isMountPoint(mount) {
				t.Errorf("%q is not a mount point; the table holds %+v", mount, tbl.points)
			}
			if got := tbl.typeFor(mount + "/films"); got != "nfs4" {
				t.Errorf("a folder on the network mount %q is on %q, want nfs4: it would need no opt-in", mount, got)
			}
			if tbl.isMountPoint("/srv/my") {
				t.Error("the start of the name was taken as a mount point")
			}
		})
	}
}

// Every form a line of the kernel's takes is read, so that no table it writes is refused. It
// writes a hash as octal in a type and a source only; one in a mount point is read as well.
func TestMountInfo_ReadsEachFormTheKernelWrites(t *testing.T) {
	for name, c := range map[string]struct{ line, point, fsType string }{
		"no optional field":             {`31 29 0:25 / /srv/media rw,relatime - nfs4 nas:/films rw`, "/srv/media", "nfs4"},
		"optional fields":               {`31 29 0:25 / /srv/media rw shared:7 master:3 propagate_from:2 unbindable - nfs4 nas:/films rw`, "/srv/media", "nfs4"},
		"escapes":                       {`31 29 0:25 / /srv/a\040b\011c\012d\134e rw - nfs4 nas:/a\040b rw`, "/srv/a b\tc\nd\\e", "nfs4"},
		"a name that looks escaped":     {`31 29 0:25 / /srv/\134040 rw - nfs4 nas:/films rw`, `/srv/\040`, "nfs4"},
		"a hash":                        {`31 29 0:25 / /srv/#1 rw - nfs4 \0431 rw`, "/srv/#1", "nfs4"},
		"a hash as octal":               {`31 29 0:25 / /srv/\0431 rw - nfs4 \0431 rw`, "/srv/#1", "nfs4"},
		"an empty source":               {`31 29 0:25 / /srv/media rw - tmpfs  rw`, "/srv/media", "tmpfs"},
		"a hyphen as source":            {`31 29 0:25 / /srv/- rw - tmpfs - rw`, "/srv/-", "tmpfs"},
		"the root of a deleted folder":  {`31 29 8:1 /films//deleted /srv/media rw - ext4 /dev/sda1 rw`, "/srv/media", "ext4"},
		"the root of an overlay folder": {`31 29 0:31 /my\040films /srv/media rw - overlay overlay rw,lowerdir=/a:/b\040c`, "/srv/media", "overlay"},
		"the root of a namespace":       {`31 29 0:4 net:[4026532281] /run/netns/a rw - nsfs nsfs rw`, "/run/netns/a", "nsfs"},
		"a long line":                   {`31 29 0:31 / /srv/media rw - overlay overlay rw,lowerdir=` + strings.Repeat("/l:", 40_000), "/srv/media", "overlay"},
	} {
		t.Run(name, func(t *testing.T) {
			tbl, err := mountTableOf(t, "29 1 8:1 / / rw - ext4 /dev/sda1 rw", c.line, "33 29 8:2 / /home rw - xfs /dev/sda2 rw")
			if err != nil {
				t.Fatalf("readMountInfo: %v", err)
			}
			if want := []mountEntry{{29, 1, "/", "ext4"}, {31, 29, c.point, c.fsType}, {33, 29, "/home", "xfs"}}; !slices.Equal(tbl.points, want) {
				t.Errorf("read %+v, want %+v", tbl.points, want)
			}
		})
	}
	if _, err := readMountInfo("/proc/self/mountinfo"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("this host's own table: %v", err)
	}
}

// The kernel writes six fields before the separator, three after it and an absolute mount
// point. Any other line is damage. Reading on would lose the mount without a word, and a
// folder on it would have the type of the mount above.
func TestMountInfo_RefusesATableWithADamagedLine(t *testing.T) {
	for name, line := range map[string]string{
		"a field lost":                        `31 29 0:25 /srv/media rw - nfs4 nas:/films rw`,
		"a field lost, an optional one there": `31 29 0:25 /srv/media rw shared:7 - nfs4 nas:/films rw`,
		"an empty mount point":                `31 29 0:25 /  rw - nfs4 nas:/films rw`,
		"an id that is no number":             `3l 29 0:25 / /srv/media rw - nfs4 nas:/films rw`,
		"a parent that is no number":          `31 2g 0:25 / /srv/media rw - nfs4 nas:/films rw`,
		"no mount options":                    `31 29 0:25 / /srv/media - nfs4 nas:/films rw`,
		"cut after the separator":             `31 29 0:25 / /srv/media rw - `,
		"cut in the type":                     `31 29 0:25 / /srv/media rw - nf`,
		"cut in the source":                   `31 29 0:25 / /srv/media rw - nfs4 nas:`,
		"too long to read":                    `31 29 0:25 / /srv/media rw - nfs4 nas:/films rw,` + strings.Repeat("x", 1<<20),
	} {
		t.Run(name, func(t *testing.T) {
			tbl, err := mountTableOf(t, "29 1 8:1 / / rw - ext4 /dev/sda1 rw", line, "33 29 8:2 / /home rw - xfs /dev/sda2 rw")
			if err == nil {
				t.Errorf("read as a whole table: %+v", tbl.points)
			}
		})
	}
}
