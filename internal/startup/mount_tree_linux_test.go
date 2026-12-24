//go:build linux

package startup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/NSchatz/holdfast/internal/fsclass"
)

// Two tables as a 6.12 kernel wrote them, with the ids and paths shortened. Each type is the
// name of its mount. The kernel also said which mount every path asked about in them is on (the
// mnt_id of the opened path), and again after a mount on / was added to each.
const (
	// lower is on hid/media, then above on hid. older and newer change places: older was
	// mounted first, and then moved over newer. two is over one. Two binds show deep again, and
	// the second one takes the mount inside deep with it.
	layeredMounts = `20 19 0:31 / / rw - root none rw
30 20 0:40 / /m rw - base none rw
31 30 0:41 / /m/hid/media rw - lower none rw
32 30 0:42 / /m/hid rw - above none rw
33 34 0:43 / /m/mv rw - older none rw
34 30 0:44 / /m/mv rw - newer none rw
35 30 0:45 / /m/st rw - one none rw
36 35 0:46 / /m/st rw - two none rw
37 30 0:47 / /m/deep rw - deep none rw
38 37 0:48 / /m/deep/a/b rw - inner none rw
39 36 0:47 / /m/st/x rw - deep none rw
40 30 0:47 / /m/tree rw - deep none rw
41 40 0:48 / /m/tree/a/b rw - inner none rw`

	// The root of this process is a plain folder of a mount, so the table lists neither that
	// mount nor a line for /. low is on srv/media, then high on srv.
	chrootMounts = `50 49 0:31 /usr /usr rw - root none rw
51 49 0:31 /etc /etc rw - root none rw
52 51 0:40 /hosts /etc/hosts rw - disk none rw
53 49 0:41 / /srv/media rw - low none rw
54 49 0:42 / /srv rw - high none rw`
)

// A path is on the mount the kernel reaches when it follows the path from the root of this
// process. The deepest mount point above it can belong to a mount that another one hides.
func TestMountTable_AnswersForTheMountAPathIsOn(t *testing.T) {
	type answer struct {
		path, mount string
		point       bool
	}
	for name, c := range map[string]struct {
		table string
		want  []answer
	}{
		"mounts over mounts": {layeredMounts, []answer{
			{"/", "root", true}, {"/usr", "root", false}, {"/m", "base", true},
			{"/m/hid", "above", true}, {"/m/hid/media", "above", false}, {"/m/hid/media/x", "above", false},
			{"/m/mv", "older", true}, {"/m/mv/x", "older", false},
			{"/m/st", "two", true}, {"/m/st/x", "deep", true}, {"/m/st/x/a/b", "deep", false},
			{"/m/deep/a", "deep", false}, {"/m/deep/a/b", "inner", true}, {"/m/deep/a/b/x", "inner", false},
			{"/m/tree/a/b/x", "inner", false},
		}},
		// The first table with other ids, and two lines of it.
		"a root that is its own parent": {strings.NewReplacer("20 19 ", "1 1 ", "30 20 ", "30 1 ").Replace(layeredMounts), []answer{
			{"/", "root", true}, {"/m/hid/media", "above", false}, {"/m/mv", "older", true},
		}},
		"one mount moved over another, and nothing else": {
			"33 34 0:43 / /m/mv rw - older none rw\n34 30 0:44 / /m/mv rw - newer none rw", []answer{
				{"/m", "", false}, {"/m/mv", "older", true},
			}},
		// From the source of 4.4, not from a table it wrote.
		"two mounts with one parent and one point, before Linux 4.11": {
			layeredMounts + "\n42 30 0:49 / /m/two rw - first none rw\n43 30 0:50 / /m/two rw - second none rw", []answer{
				{"/m/two", "first", true}, {"/m/two/x", "first", false},
			}},
		"a mount on the root of this process, later": {layeredMounts + "\n42 20 0:49 / / rw - later none rw", []answer{
			{"/", "root", true}, {"/usr", "root", false}, {"/m/hid/media", "above", false},
		}},
		"a plain folder as the root": {chrootMounts, []answer{
			{"/", "", false}, {"/srv", "high", true}, {"/srv/media", "high", false},
			{"/usr/bin", "root", false}, {"/etc/hosts", "disk", true},
		}},
		"a plain folder as the root, with a later mount on it": {chrootMounts + "\n55 49 0:49 / / rw - later none rw", []answer{
			{"/", "", false}, {"/opt", "", false}, {"/srv", "high", true}, {"/srv/media", "high", false},
			{"/usr/bin", "root", false},
		}},
	} {
		tbl, err := mountTableOf(t, strings.Split(c.table, "\n")...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, w := range c.want {
			if got := tbl.typeFor(w.path); got != w.mount {
				t.Errorf("%s: %s is on %q, want %q", name, w.path, got, w.mount)
			}
			if got := tbl.isMountPoint(w.path); got != w.point {
				t.Errorf("%s: %s is a mount point: %v, want %v", name, w.path, got, w.point)
			}
		}
	}
}

// Some systems that write this table for Linux programs do not track what is mounted on what.
// Their parent ids say nothing, and neither do those of a table that is not one tree. The
// deepest mount point answers there, and the later line where two have the same.
func TestMountTable_WithoutUsableParentIdsTheDeepestPointAnswers(t *testing.T) {
	for name, ids := range map[string][5]string{
		"every parent is 0":              {"11 0", "12 0", "13 0", "14 0", "15 0"}, // FreeBSD
		"every parent is the root":       {"1 0", "2 1", "3 1", "4 1", "5 1"},      // an illumos LX zone
		"every line has the same id":     {"1 1", "1 1", "1 1", "1 1", "1 1"},
		"two lines have the same id":     {"1 0", "2 1", "3 2", "2 1", "5 1"},
		"two parents that are not there": {"1 0", "2 1", "3 2", "4 90", "5 1"},
		"two lines on each other":        {"1 0", "2 1", "3 2", "4 5", "5 4"},
		"no root at all":                 {"1 2", "2 3", "3 4", "4 5", "5 1"},
	} {
		tbl, err := mountTableOf(t,
			ids[0]+" 0:31 / / rw - root none rw",
			ids[1]+" 0:32 / /media rw - disk none rw",
			ids[2]+" 0:33 / /media/nas/films rw - share none rw",
			ids[3]+" 0:34 / /media/nas rw - other none rw",
			ids[4]+" 0:35 / /media rw - second none rw")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for path, want := range map[string]string{"/usr": "root", "/media/x": "second", "/media/nas/x": "other", "/media/nas/films/x": "share"} {
			if got := tbl.typeFor(path); got != want {
				t.Errorf("%s: %s is on %q, want %q", name, path, got, want)
			}
		}
		for path, want := range map[string]bool{"/": true, "/media": true, "/media/nas/films": true, "/media/x": false} {
			if got := tbl.isMountPoint(path); got != want {
				t.Errorf("%s: %s is a mount point: %v, want %v", name, path, got, want)
			}
		}
	}
}

// This kernel's own table, and the mount it says each mount point in it is on. Network mounts are
// left out: one whose server is gone can hold the test up.
func TestMountTable_AgreesWithThisKernel(t *testing.T) {
	const oPath = 0x200000 // O_PATH: it opens no file and starts no automount
	for range 5 {
		table, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			t.Skip(err)
		}
		tbl, err := mountTableOf(t, strings.TrimSuffix(string(table), "\n"))
		if err != nil {
			t.Fatal(err)
		}
		asked := 0
		var wrong []string
		for _, e := range tbl.points {
			got := tbl.mountOf(e.point)
			if fsclass.IsNetworkBacked(e.fsType) || fsclass.IsNetworkBacked(got.fsType) {
				continue
			}
			fd, err := syscall.Open(e.point, oPath|syscall.O_CLOEXEC, 0)
			if err != nil {
				continue // not for this account to see
			}
			info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
			_ = syscall.Close(fd)
			_, id, says := strings.Cut(string(info), "mnt_id:\t")
			if err != nil || !says {
				t.Skipf("this kernel does not say which mount a path is on: %v", err)
			}
			asked++
			if id, _, _ = strings.Cut(id, "\n"); id != fmt.Sprint(got.id) {
				wrong = append(wrong, fmt.Sprintf("%s is on mount %s, not %d", e.point, id, got.id))
			}
		}
		if after, err := os.ReadFile("/proc/self/mountinfo"); err != nil || !bytes.Equal(table, after) {
			continue // a mount came or went meanwhile
		}
		t.Logf("asked about %d mount points of %d", asked, len(tbl.points))
		if asked == 0 {
			t.Skip("no mount point here can be asked about")
		}
		if len(wrong) > 0 {
			t.Errorf("wrong on:\n%s", strings.Join(wrong, "\n"))
		}
		return
	}
	t.Skip("the mounts of this host keep changing")
}

// layTable has this process read table as its mount table, and number answer for statfs.
func layTable(t *testing.T, table string, number func(path string) int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(table+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldPath, oldStatfs := mountInfoPath, statfsMagic
	mountInfoPath = path
	statfsMagic = func(path string) (int64, error) {
		target, err := filepath.EvalSymlinks(path)
		return number(target), err
	}
	t.Cleanup(func() { mountInfoPath, statfsMagic = oldPath, oldStatfs })
}

// shareAt answers as statfs does where share is an NFS share and everything else is on ext4.
func shareAt(share string) func(string) int64 {
	return func(path string) int64 {
		if withinResolved(path, share) {
			return 0x6969
		}
		return 0xEF53
	}
}

// Every Linux system has mounts like these.
const systemMounts = `20 19 0:31 / / rw - overlay overlay rw
21 20 0:5 / /dev rw - tmpfs tmpfs rw
22 21 0:6 / /dev/pts rw - devpts devpts rw
`

// mediaFolder makes a folder DIR/media, and returns a function that says its type and class on a
// host with these mounts beside the system's own, where statfs answers number.
func mediaFolder(t *testing.T) func(mounts string, number int64) (string, Class) {
	t.Helper()
	dir := realTempDir(t)
	media := filepath.Join(dir, "media")
	if err := os.Mkdir(media, 0o755); err != nil {
		t.Fatal(err)
	}
	var number int64
	layTable(t, systemMounts, func(string) int64 { return number })
	return func(mounts string, answer int64) (string, Class) {
		t.Helper()
		number = answer
		table := strings.ReplaceAll(systemMounts+mounts+"\n", "DIR", escapeMountField(dir))
		if err := os.WriteFile(mountInfoPath, []byte(table), 0o600); err != nil {
			t.Fatal(err)
		}
		typ, err := System(nil, nil).FSType(media)
		if err != nil {
			t.Errorf("FSType: %v", err)
		}
		return typ, classify(typ, err).Class
	}
}

// The setups people run holdfast on. In each the deepest mount point above the folder is the
// right answer, and none may need a declaration because of how mounts are looked up.
func TestSystemFSType_AnOrdinarySetupIsNamedByItsMount(t *testing.T) {
	typeOf := mediaFolder(t)
	for name, c := range map[string]struct {
		mounts string
		number int64
		typ    string
		class  Class
	}{
		"a folder of the container itself": {"", 0x794C7630, "overlay", Undetermined},
		"a folder of an ext4 disk, bound":  {"30 20 8:1 /srv/media DIR/media rw master:1 - ext4 /dev/sda1 rw", 0xEF53, "ext4", Local},
		"a folder on a mounted disk":       {"30 20 8:1 / DIR rw - ext4 /dev/sda1 rw", 0xEF53, "ext4", Local},
		"xfs on LVM":                       {"30 20 253:0 / DIR/media rw - xfs /dev/mapper/vg-media rw", 0x58465342, "xfs", Local},
		"a btrfs subvolume, mounted":       {"30 20 0:40 /media DIR/media rw - btrfs /dev/sda2 rw,subvol=/media", 0x9123683E, "btrfs", Local},
		"a btrfs subvolume, not mounted":   {"30 20 0:40 / DIR rw - btrfs /dev/sda2 rw,subvol=/", 0x9123683E, "btrfs", Local},
		"a ZFS dataset in another": {"30 20 0:40 / DIR rw - zfs tank rw\n31 30 0:41 / DIR/media rw - zfs tank/media rw",
			0x2FC12FC1, "zfs", Local},
		"a disk an automount brought": {"30 20 0:40 / DIR/media rw - autofs systemd-1 rw\n31 30 8:1 / DIR/media rw - ext4 /dev/sda1 rw",
			0xEF53, "ext4", Local},
		"a disk in a folder of a share": {"30 20 0:40 / DIR rw - nfs4 nas:/srv rw\n31 30 8:1 / DIR/media rw - ext4 /dev/sda1 rw",
			0xEF53, "ext4", Local},
		"a share in a folder of a disk": {"30 20 8:1 / DIR rw - ext4 /dev/sda1 rw\n31 30 0:40 / DIR/media rw - nfs4 nas:/media rw",
			0x6969, "nfs4", NonLocal},
		"an SMB share":                     {"30 20 0:40 / DIR/media rw - cifs //nas/media rw", 0xFE534D42, "cifs", NonLocal},
		"a virtual machine's 9p share":     {"30 20 0:40 / DIR/media rw - 9p media rw,trans=virtio", 0xEF53, "9p", NonLocal},
		"a mergerfs pool":                  {"30 20 0:40 / DIR/media rw - fuse.mergerfs disk1:disk2 rw", 0x65735546, "fuse.mergerfs", Undetermined},
		"an NTFS disk through a FUSE tool": {"30 20 8:1 / DIR/media rw - fuseblk /dev/sda1 rw", 0x65735546, "fuseblk", Undetermined},
		"a folder in memory":               {"30 20 0:40 / DIR/media rw - tmpfs tmpfs rw", 0x01021994, "tmpfs", Undetermined},
	} {
		if typ, class := typeOf(c.mounts, c.number); typ != c.typ || class != c.class {
			t.Errorf("%s: %q, %s, want %q, %s", name, typ, class, c.typ, c.class)
		}
	}
}

// The table cannot call storage local that statfs finds to be something else. A share may have
// been mounted after the table was read, or hide the mount the table names.
func TestSystemFSType_ALocalTypeCountsOnlyWhereStatfsFindsItToo(t *testing.T) {
	typeOf := mediaFolder(t)
	numbers := map[string]int64{"ext2": 0xEF53, "ext3": 0xEF53, "ext4": 0xEF53, "btrfs": 0x9123683E,
		"f2fs": 0xF2F52010, "jfs": 0x3153464A, "xfs": 0x58465342, "zfs": 0x2FC12FC1}
	for _, typ := range fsclass.RecognisedLocalTypes() {
		mount := "30 20 8:1 / DIR/media rw - " + typ + " /dev/sda1 rw"
		if got, class := typeOf(mount, numbers[typ]); got != typ || class != Local {
			t.Errorf("%s: %q, %s, want %s, local", typ, got, class, typ)
		}
		for number, want := range map[int64]string{0x6969: "nfs", 0xFE534D42: "smb2", 0x65735546: "fuse", 0x1234: "unknown(0x1234)"} {
			if got, class := typeOf(mount, number); got != want || class == Local {
				t.Errorf("%s in the table and 0x%X from statfs: %q, %s, want %s", typ, number, got, class, want)
			}
		}
	}
}

// Some network filesystems, 9p among them, pass on the number of the server's own.
func TestSystemFSType_ATypeThatIsNotLocalStands(t *testing.T) {
	typeOf := mediaFolder(t)
	for _, typ := range append(fsclass.NetworkBackedTypes(), "overlay", "fuse.mergerfs", "autofs") {
		if got, class := typeOf("30 20 0:40 / DIR/media rw - "+typ+" media rw", 0xEF53); got != typ || class == Local {
			t.Errorf("%s with the number of ext4: %q, %s", typ, got, class)
		}
	}
}

func TestSystemFSType_StatfsAnswersWhereTheTableCannot(t *testing.T) {
	dir := t.TempDir()
	for table, unknown := range map[string]string{"damaged": "", "50 49 0:31 / /elsewhere rw - overlay overlay rw": "unknown(0x1234)"} {
		for number, want := range map[int64]string{0xEF53: "ext4", 0x6969: "nfs", 0xFE534D42: "smb2", 0x1234: unknown} {
			layTable(t, table, func(string) int64 { return number })
			if got, err := System(nil, nil).FSType(dir); got != want || errors.Is(err, ErrMountInfoUnavailable) != (want == "") {
				t.Errorf("table %q, 0x%X from statfs: %q (%v), want %q", table, number, got, err, want)
			}
		}
	}
}

// startOver lays two mounts over a library: lower on the folder srv/media, and later upper on
// srv, which hides it. It returns both folders, and what a start on a root of one's choice says.
func startOver(t *testing.T, lower, upper string, statfs func(above string) func(string) int64) (above, media string,
	start func(root string, declarations ...string) Result) {
	t.Helper()
	dir := realTempDir(t)
	above, media = filepath.Join(dir, "srv"), filepath.Join(dir, "srv", "media")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "Film.mkv"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	layTable(t, strings.Replace(systemMounts, "overlay overlay", "ext4 /dev/sda1", 1)+
		"30 20 0:40 / "+escapeMountField(media)+" rw - "+lower+" rw\n"+
		"31 20 0:41 / "+escapeMountField(above)+" rw - "+upper+" rw", statfs(above))
	return above, media, func(root string, declarations ...string) Result {
		return Run(Check{Roots: []string{root}, StateDir: filepath.Join(dir, "state"), Declarations: declarations,
			IsMediaFile: mediaByExt, Platform: System(nil, nil)})
	}
}

// The disk is still listed, and what the path leads to is a plain folder of the share.
func TestStart_AShareThatHidesADiskNeedsItsDeclaration(t *testing.T) {
	above, media, start := startOver(t, "ext4 /dev/sdb1", "nfs4 nas:/srv", shareAt)
	res := start(media)
	if causes := causesOf(res, CauseNotLocal); res.Start || len(causes) != 1 ||
		causes[0].Detail != "non-local (nfs4)" || causes[0].Declaration != media {
		t.Errorf("started: %v, causes %+v; want one that names the share and the declaration %s", res.Start, res.Causes, media)
	}
	if res := start(media, media); !res.Start || len(noticesOf(res, NoticeReducedGuarantee)) != 1 {
		t.Errorf("with the declaration: started %v, causes %+v, notices %+v", res.Start, res.Causes, res.Notices)
	}
	// With the share as the library, the hidden disk is not a path that is checked.
	res = start(above, above)
	if rec, ok := recordFor(res, media); !res.Start || ok {
		t.Errorf("started %v, and the hidden disk has the record %+v", res.Start, rec)
	}
}

func TestStart_ADiskThatHidesAShareNeedsNoDeclaration(t *testing.T) {
	_, media, start := startOver(t, "nfs4 nas:/media", "ext4 /dev/sdb1", func(string) func(string) int64 {
		return func(string) int64 { return 0xEF53 }
	})
	res := start(media)
	if rec, _ := recordFor(res, media); !res.Start || rec.Class != Local || rec.Type != "ext4" {
		t.Errorf("started %v, causes %+v, record %+v; want the disk", res.Start, res.Causes, rec)
	}
	if res := start(media, media); !res.Start || len(noticesOf(res, NoticeUnnecessary)) != 1 {
		t.Errorf("with the entry the share needed: started %v, notices %+v", res.Start, res.Notices)
	}
}
