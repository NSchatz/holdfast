//go:build linux

package startup

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/NSchatz/holdfast/internal/diskfree"
	"github.com/NSchatz/holdfast/internal/fsclass"
)

// System returns a Platform that reads the real host.
//
// Both substitutable seams are parameters rather than globals, because the gate
// this repo is tested on has neither a network mount nor a second real
// filesystem: typeLookup replaces the filesystem-type lookup and mountLookup
// replaces the mount-point test. Production passes nil for both.
func System(typeLookup func(string) (string, error), mountLookup func(string) (bool, error)) Platform {
	return &system{typeLookup: typeLookup, mountLookup: mountLookup}
}

// system reads the real host. One instance serves ONE start: the mount table it
// reads and the filesystem identities it derives are cached for the duration of
// that startup and never across starts, so every start classifies afresh.
type system struct {
	typeLookup  func(string) (string, error)
	mountLookup func(string) (bool, error)

	once   sync.Once
	mounts *mountTable
	mErr   error

	mu    sync.Mutex
	fsIDs map[uint64]string // st_dev -> the filesystem identity used in a Region
}

func (s *system) Inspect(path string) (Info, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Info{}, err
	}
	return s.identify(path, fi, func(st *syscall.Statfs_t) error { return syscall.Statfs(path, st) })
}

// identify turns one stat of a path, or of an open directory, into an Info. statfs asks about
// that same path or directory.
func (s *system) identify(path string, fi os.FileInfo, statfs func(*syscall.Statfs_t) error) (Info, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return Info{}, fmt.Errorf("stat %s: the platform returned no storage identity", path)
	}
	return Info{
		IsDir:  fi.IsDir(),
		DevID:  "dev:" + strconv.FormatUint(uint64(st.Dev), 10),
		Region: Region{FS: s.filesystemID(statfs, uint64(st.Dev)), Node: strconv.FormatUint(st.Ino, 10)},
	}, nil
}

// filesystemID derives the FILESYSTEM half of a Region key, and it is where the
// "one filesystem mounted twice" hazard is answered.
//
// The obvious key is st_dev, and it is wrong on its own: two mounts of one
// filesystem need not share a superblock, st_dev then differs, the walk would
// treat the two mount points as two regions, walk both, and enumerate one source
// twice - which on the default in-place path queues a second swap against a
// source the first already replaced. So the key prefers f_fsid, which Linux
// derives from the BACKING DEVICE (bd_dev) rather than from the per-mount
// anonymous device number when a filesystem does not publish one of its own:
// mount /dev/sdb1 twice, with or without a shared superblock, and both mounts
// answer with the same f_fsid, so both mount points collapse to one region.
//
// Residual, stated rather than hidden: a filesystem with NO backing block device
// (NFS, CIFS, FUSE) mounted twice with separate superblocks can still answer
// with two identities, and those two mount points are then two regions. That
// case cannot start unnoticed - such storage classifies `non-local` or
// `undetermined`, so the run is refused unless the operator opts in for EACH
// mount point by name, and both mount points carry their own record naming both
// spellings.
//
// The fallback is st_dev, and the direction of the fallback is the fail-safe
// one: two regions wrongly collapsed cost coverage and are REPORTED (the walk
// says which path it did not descend and why), while two regions wrongly split
// cost a second swap.
func (s *system) filesystemID(statfs func(*syscall.Statfs_t) error, dev uint64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fsIDs == nil {
		s.fsIDs = make(map[uint64]string)
	}
	if id, ok := s.fsIDs[dev]; ok {
		return id
	}
	var st syscall.Statfs_t
	fsid0, fsid1, ok := int32(0), int32(0), false
	if err := statfs(&st); err == nil {
		fsid0, fsid1, ok = st.Fsid.X__val[0], st.Fsid.X__val[1], true
	}
	id := regionFSKey(fsid0, fsid1, ok, dev)
	s.fsIDs[dev] = id
	return id
}

// regionFSKey is the choice itself, kept pure so it can be tested: a published
// filesystem id wins over the per-mount device number, and only an absent one
// falls back to it.
func regionFSKey(fsid0, fsid1 int32, haveFsid bool, dev uint64) string {
	if haveFsid && (fsid0 != 0 || fsid1 != 0) {
		return fmt.Sprintf("fsid:%d:%d", fsid0, fsid1)
	}
	return "dev:" + strconv.FormatUint(dev, 10)
}

func (s *system) ReadDir(path string) (Info, []Entry, error) {
	// O_DIRECTORY, so that something else put at the path meanwhile fails here: opening a
	// named pipe would wait for a writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return Info{}, nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return Info{}, nil, err
	}
	info, err := s.identify(path, fi, func(st *syscall.Statfs_t) error { return syscall.Fstatfs(int(f.Fd()), st) })
	if err != nil {
		return Info{}, nil, err
	}
	// File.ReadDir returns the entries it read BEFORE a mid-listing failure
	// together with the error, which is exactly the partial listing the walk has
	// to be able to see and refuse to trust.
	ents, err := f.ReadDir(-1)
	slices.SortFunc(ents, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	out := make([]Entry, 0, len(ents))
	for _, e := range ents {
		out = append(out, Entry{
			Name:   e.Name(),
			IsDir:  e.IsDir(),
			IsLink: e.Type()&os.ModeSymlink != 0,
		})
	}
	return info, out, err
}

func (s *system) Resolve(path string) (string, error) { return filepath.EvalSymlinks(path) }

func (s *system) FreeBytes(path string) (uint64, error) { return diskfree.Bytes(path) }

// ProbeWritable creates and removes one zero-length file, which is the only way
// to establish what it claims to establish: a directory this process may not
// write to reports that at open(), not in its mode bits, and the commonest causes
// - a read-only remount, a full filesystem, an export that squashes the writing
// uid, an SELinux denial - are each invisible to a stat.
//
// The name carries this build's own marker so a probe file glimpsed by anything
// else is identifiable as holdfast's, and the pid keeps two holdfast processes
// probing one directory at the same instant from colliding on it. It is removed
// whether the write succeeded or not, and a removal that FAILS is reported as a
// failure: "I can create a file here but not remove one" is not a directory this
// tool may use as a working area, because every working file it left would be
// permanent.
func (s *system) ProbeWritable(dir string) error {
	name := filepath.Join(dir, fmt.Sprintf(".holdfast-scratch-probe.%d", os.Getpid()))
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

// FSType names the filesystem type at path.
//
// Two sources answer, and neither is enough alone. statfs is asked about the path
// itself and cannot be out of date, but several types share one number, some have
// none this build knows, and a 9p share passes on the number of its SERVER's
// filesystem. The mount table spells every name, a FUSE type's too, but it is read
// once and matched by path. So the table gives the NAME, and one that is not local
// always stands. A LOCAL one counts only where statfs finds the same type: a share
// can be mounted after the table was read, and without usable parent ids the table
// can answer with a mount that another one hides (mountOf). Where the two differ,
// and where the table is unreadable or does not list the path, statfs answers. A
// path whose type ONLY the table could have settled reports ErrMountInfoUnavailable
// when the table cannot be read - which classifies it `undetermined` and refuses
// the run unless opted in, rather than guessing.
//
// THE TABLE IS KEYED BY THE PATH THE KERNEL WOULD ACT ON, never by the path's
// spelling. /proc/self/mountinfo lists no symbolic link - the kernel resolves a
// path before it mounts anything - so a LEXICAL lookup of a path reached through
// a link matches no mount point of its own but its textual ancestors', and
// answers with a filesystem the path is not on. The direction of that error is
// the fail-open one this whole package exists to close: a library root or state
// directory symlinked onto a NAS share would report `local`, name the local
// filesystem's type, demand no opt-in and start. Every other operation here
// follows the link - os.Stat, syscall.Statfs, and every byte holdfast later
// writes and renames through that path - so this must too. What is classified is
// the STORAGE (Definitions/Classification); the spelling the report and any
// declaration use is a separate field the walk carries (Record.Path, AC2b).
func (s *system) FSType(path string) (string, error) {
	if s.typeLookup != nil {
		return s.typeLookup(path)
	}
	magic, err := statfsMagic(path)
	if err != nil {
		return "", err
	}
	found, known := magicNames[magic]
	table, tErr := s.mountInfo()
	resolved, rErr := s.Resolve(path)
	if tErr == nil && rErr == nil {
		name := table.typeFor(resolved)
		// ext2, ext3 and ext4 share one number.
		same := name == found || strings.HasPrefix(name, "ext") && found == "ext4"
		if name != "" && (same || !fsclass.IsRecognisedLocal(name)) {
			return name, nil
		}
	}
	// The magic number came from a statfs that already followed the link, so it
	// describes the real storage and is safe to fall back to when the table
	// cannot be read, names another local type, OR the path cannot be resolved.
	if known {
		return found, nil
	}
	if tErr != nil {
		return "", ErrMountInfoUnavailable
	}
	if rErr != nil {
		return "", rErr
	}
	return fmt.Sprintf("unknown(0x%x)", magic), nil
}

// statfsMagic returns the number statfs gives the filesystem path is on: the low 32 bits, as
// in fsclass, because a 32-bit build has the field signed. It is a variable so that a test can
// lay a mount table over a folder of its own.
var statfsMagic = func(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(uint32(st.Type)), nil
}

// MountPoint reports whether path is itself the root of a mounted filesystem.
// The mount table is the only thing that can see a bind mount (which shares its
// device number with the filesystem it exposes), so this is where the walk
// consults it - and where its absence is reported rather than silently answered
// "no".
//
// It is keyed by the RESOLVED path for the same reason FSType is, and the stake
// is AC2d1's record: a bind mount reached through a symlinked root would match
// no entry of a table that lists resolved kernel paths, so the walk would not
// see a mount point there at all, emit no classification record for it, and
// demand no opt-in for storage the operator was never told about. It asks the
// same lookup as FSType, so that both answer about one mount.
func (s *system) MountPoint(path string) (bool, error) {
	if s.mountLookup != nil {
		return s.mountLookup(path)
	}
	table, err := s.mountInfo()
	if err != nil {
		return false, ErrMountInfoUnavailable
	}
	resolved, rErr := s.Resolve(path)
	if rErr != nil {
		return false, rErr
	}
	return table.isMountPoint(resolved), nil
}

func (s *system) mountInfo() (*mountTable, error) {
	s.once.Do(func() { s.mounts, s.mErr = readMountInfo(mountInfoPath) })
	return s.mounts, s.mErr
}

// mountInfoPath is the kernel's per-process mount table. It is a variable so the
// unparseable-and-absent paths have a test.
var mountInfoPath = "/proc/self/mountinfo"

// mountTable is the parsed mount table, in the file's own order.
type mountTable struct {
	points []mountEntry
	set    map[string]bool // every mount point listed, hidden or not
	root   mountEntry      // the mount a path lookup of this process starts in
	tree   bool            // the parent ids can be followed from there
}

type mountEntry struct {
	id, parent int
	point      string
	fsType     string
}

// readMountInfo parses /proc/self/mountinfo. Its fields are, in order: mount id,
// parent id, major:minor, root, MOUNT POINT, mount options, zero or more
// optional fields, a "-" separator, FILESYSTEM TYPE, source, super options. One
// ASCII space stands between two of them, and the kernel escapes no other kind of
// space than that one, a tab and a newline: any other, a no-break space say, is
// part of a name, which strings.Fields would split. An empty source is an empty
// field. An unparseable file is an error rather than a short list, because a
// half-read mount table would silently answer "not a mount point" for everything
// after the damage. A line that lacks a field, whose ids are no numbers or whose
// mount point is no absolute path is such damage: the kernel writes none of them.
func readMountInfo(path string) (*mountTable, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	t := &mountTable{set: map[string]bool{}}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, " ")
		sep := -1
		for i, f := range fields {
			if f == "-" {
				sep = i
				break
			}
		}
		if sep < 6 || len(fields) < sep+4 || !strings.HasPrefix(fields[4], "/") {
			return nil, fmt.Errorf("mount table %s: unparseable line %q", path, line)
		}
		id, idErr := strconv.Atoi(fields[0])
		parent, parentErr := strconv.Atoi(fields[1])
		if idErr != nil || parentErr != nil {
			return nil, fmt.Errorf("mount table %s: unparseable line %q", path, line)
		}
		if parent == id {
			parent = -1 // none: the first mount of a system is written as its own parent
		}
		point := unescapeMountField(fields[4])
		t.points = append(t.points, mountEntry{id, parent, point, fields[sep+1]})
		t.set[point] = true
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	t.findRoot()
	return t, nil
}

// findRoot finds the mount a path lookup of this process starts in, and whether the parent ids
// can be followed from there. That mount is the only line whose parent is not listed, where that
// is a line for "/". A process whose root is a plain folder has no such line: its lookups start
// in a mount the table leaves out, the parent of every line whose parent is not listed.
//
// The ids can be followed where every line leads to that root, and at least one of them through
// another mount. A system that imitates this file for Linux programs may write one parent for
// all, 0 under FreeBSD and the root in an illumos LX zone, which does not say what is on what.
func (t *mountTable) findRoot() {
	parent := map[int]int{}
	for _, e := range t.points {
		parent[e.id] = e.parent
	}
	var tops []mountEntry
	for _, e := range t.points {
		if _, listed := parent[e.parent]; !listed {
			tops = append(tops, e)
			if e.parent != tops[0].parent {
				return
			}
		}
	}
	if len(tops) == 0 || len(parent) != len(t.points) {
		return
	}
	t.root = mountEntry{id: tops[0].parent}
	if len(tops) == 1 && tops[0].point == "/" {
		t.root = tops[0]
	}
	nested := false
	for _, e := range t.points {
		steps := 0
		for id := e.id; id != t.root.id; id = parent[id] {
			if steps++; steps > len(t.points) {
				return // the parents go round in a circle
			}
		}
		nested = nested || steps > 1
	}
	t.tree = nested
}

// unescapeMountField undoes the octal escaping the kernel applies to the space,
// tab, newline and backslash characters in a mount point.
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isMountPoint reports whether path is the root of the mount it is on. One that is listed there
// may be hidden, by a mount over a folder above it.
func (t *mountTable) isMountPoint(path string) bool {
	p := cleanPath(path)
	return t.set[p] && t.mountOf(p).point == p
}

// typeFor returns the type of the mount path is on, or "" where the table does not list it.
func (t *mountTable) typeFor(path string) string { return t.mountOf(cleanPath(path)).fsType }

// mountOf returns the mount that path, a clean one, is on, or the zero value where the table
// does not list it. It goes the way the kernel goes: from the root, along the path, and into
// every mount it meets. So of the mounts on one mount the one nearest the root counts, and what
// that one hides is never met. Nor is a mount put on "/", because a lookup starts beneath it.
// Before Linux 4.11 two mounts can have one parent and one point: the first listed is in front.
//
// Without usable parent ids the deepest mount point above path answers, the last listed of
// several there. That may be a hidden mount, so FSType does not take its word for a local type.
func (t *mountTable) mountOf(path string) mountEntry {
	var at mountEntry
	if !t.tree {
		for _, e := range t.points {
			if withinResolved(path, e.point) && len(e.point) >= len(at.point) {
				at = e
			}
		}
		return at
	}
	at = t.root
	for {
		var next mountEntry
		for _, e := range t.points {
			if e.parent == at.id && e.point != "/" && withinResolved(path, e.point) &&
				(next.point == "" || len(e.point) < len(next.point)) {
				next = e
			}
		}
		if next.point == "" {
			return at
		}
		at = next
	}
}

// magicNames maps the statfs magic numbers this build knows to type names. It is
// the answer when the mount table is unreadable, the reason an ordinary local host
// still starts without one, and what a local type in the table is held against.
//
// ext2, ext3 and ext4 share magic 0xEF53: the mount table distinguishes them and
// is consulted first, and this fallback names the family by its current member.
// All three classify `local`, so only the reported spelling is approximate.
var magicNames = map[int64]string{
	0xEF53:     "ext4",
	0x58465342: "xfs",
	0x9123683E: "btrfs",
	0xF2F52010: "f2fs",
	0x2FC12FC1: "zfs",
	0x3153464A: "jfs",
	0x01021994: "tmpfs",
	0x858458F6: "ramfs",
	0x794C7630: "overlay",
	0x65735546: "fuse",
	0x6969:     "nfs",
	0xFF534D42: "cifs",
	0xFE534D42: "smb2",
	0x01021997: "9p",
	0x00C36400: "ceph",
	0x73717368: "squashfs",
	0x9FA0:     "proc",
	0x62656572: "sysfs",
	0x1CD1:     "devpts",
	0x64626720: "debugfs",
	0x27E0EB:   "cgroup",
	0x63677270: "cgroup2",
}
