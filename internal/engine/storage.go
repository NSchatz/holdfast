package engine

// Missing storage: absence is evidence only while the storage is the same storage.
//
// Two deletes read "the file is not there" as "the file is gone": the retention pass prunes a
// ledger row (rowIsSpent) and the undo window drops the record of a retained original
// (releaseOne). When the storage under a library goes away while the daemon runs, its bare
// mountpoint still lists, empty, and every file on it is "not there". Acting on that encodes
// the library again when the mount returns, and orphans originals that still exist.
//
// So both ask the guard here first. It holds what the startup walk saw at each library root
// and each mount beneath one, and draws no conclusion about a path while any of those above it
// is missing, cannot be listed, has become empty or is another directory.
//
// A path where TWO storages have been seen in this process proves nothing from then on: which
// of them a missing file was on is unknown. That is a mount that appeared over a directory the
// walk listed, a mountpoint that was bare at the start, and one library put in place of
// another. The one exception is what an ordinary outage looks like: storage that held files,
// then something that lists nothing, then the first again.
//
// Storage is told apart by device, filesystem id and inode. A FUSE or network filesystem, or a
// device number used again, can repeat all three, and then nothing here sees the difference.
//
// A start knows nothing of a drive that was away when it happened: a bare mountpoint beneath a
// root is then an ordinary folder, and a bare root is a root that is empty. So whatever is known
// of the storage, a folder with nothing in it proves nothing (emptyAbove): the nearest folder
// that is still there above a missing file has to hold something. An ordinary folder deleted from
// among others stays evidence.

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/NSchatz/holdfast/internal/startup"
)

// The reasons a path is no evidence, where the reason is fixed text.
const (
	storageMissing      = "it is not there"
	storageOther        = "it is not the storage that was there at the start"
	storageChanged      = "other storage has been there since the start, so which one a missing file was on is unknown"
	storageEmptied      = "it is empty and was not before"
	storageUnidentified = "its storage could not be identified: "
	storageUnlisted     = "it could not be listed: "
	storageDangling     = "it is a link that leads nowhere: the storage it led to is away, or the folder was deleted"
	storageUncovered    = "it is excluded, or the startup walk could not read it or declined it"
	storageUnchecked    = "this run was started for one file, and did not check this library root"
	folderEmpty         = "the folder is empty: its files were deleted, or a drive that belongs there is not mounted"
)

// errStorageMoved is a directory that changed while it was being looked at.
var errStorageMoved = errors.New("it changed while it was being looked at")

// storagePoint is a library root, a mount beneath one, or where a mount appeared later.
type storagePoint struct {
	// was is the directory at the start, or as a later walk accepted it: its device, filesystem
	// and inode. The zero value, which is a mount that appeared later, matches nothing.
	was startup.Info
	// hadEntries is whether it has ever listed anything as was, which is what makes an empty
	// listing now a change.
	hadEntries bool
	// changed is whether other storage has been seen here that a missing file may have been on.
	changed bool
	// only is, for a mount that appeared later, the one storage seen there: nothing else was
	// there that a missing file may have been on, so a walk may still accept it (accepted).
	only startup.Info
}

// storageGuard is what one engine knows of its storage. No lock is held across a filesystem
// call, so a mount that has stopped answering blocks only the pass that asked about it.
type storageGuard struct {
	// Set once, before the first question.
	exts     []string         // the video extensions, for a source whose name begins with a dot
	walk     *startup.Storage // nil without a startup check
	excluded func(dir string) bool
	unread   map[string]bool // what the walk could not read, of what it did not cover

	mu       sync.Mutex
	declined map[string]string       // what the startup walk did not cover, and why
	mounted  map[string]bool         // every mount a walk met, covered or not
	points   map[string]storagePoint // by cleaned path
	away     map[string]string       // what has been reported, and why
	warned   map[string]bool         // what this pass has warned of
	plain    map[string]startup.Info // folders made since the start, as they were found not to be mounts
	empty    map[string]string       // folders reported as no evidence by emptyAbove, and why

	// host builds a view of the host with nothing cached in it. Production leaves it nil; a
	// test cannot mount, so it substitutes one.
	host func() startup.Platform
}

// recordStorage takes the storage the startup walk saw, and is the start every later question
// is compared with, so only an engine's first walk records any. It reads nothing: the walk's
// own answers are what the coverage was decided on, and storage that went away since then is
// seen as gone.
func (e *Engine) recordStorage(res startup.Result) {
	if res.Storage == nil {
		return
	}
	e.storageOnce.Do(func() {
		g := &e.storage
		g.walk, g.excluded, g.exts = res.Storage, e.Cfg.DirectoryExcluded(), e.Cfg.VideoExts
		g.declined, g.points = map[string]string{}, map[string]storagePoint{}
		for _, dir := range res.Uncovered {
			g.declined[dir] = storageUncovered
		}
		for _, dir := range slices.Concat(e.Cfg.LibraryRoots, res.Mounts) {
			dir = filepath.Clean(dir)
			if was, covered := res.Storage.Directory(dir); covered {
				g.points[dir] = storagePoint{was: was, hadEntries: len(res.Entries[dir]) > 0}
			}
		}
		g.mounted = map[string]bool{}
		for _, dir := range res.Mounts {
			g.mounted[filepath.Clean(dir)] = true
		}
		g.unread = map[string]bool{}
		for _, n := range res.Notices {
			switch n.Kind {
			case startup.NoticeExcluded, startup.NoticeRegionExcluded, startup.NoticeRegionWalked, startup.NoticeLinkLeavesRoots:
			default:
				if dir := filepath.Clean(n.Path); g.declined[dir] == storageUncovered {
					g.unread[dir] = true
				}
			}
		}
		for _, root := range res.Unclassified {
			g.declined[filepath.Clean(root)] = storageUnchecked
		}
	})
}

// storageGuard returns the engine's guard. An engine given no startup walk takes its library
// roots as they are at first use.
func (e *Engine) storageGuard() *storageGuard {
	e.storageOnce.Do(func() {
		g := &e.storage
		g.excluded, g.exts, g.points = e.Cfg.DirectoryExcluded(), e.Cfg.VideoExts, map[string]storagePoint{}
		for _, root := range e.Cfg.LibraryRoots {
			was, empty, why := lookIn(g.platform(), root)
			g.points[filepath.Clean(root)] = storagePoint{was: was, hadEntries: why == "" && !empty}
		}
	})
	return &e.storage
}

func (g *storageGuard) platform() startup.Platform {
	if g.host != nil {
		return g.host()
	}
	return startup.System(nil, nil)
}

func (g *storageGuard) point(dir string) (storagePoint, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.points[dir]
	return p, ok
}

// isMount reports whether dir is a root, or a mount that a walk or a check has met.
func (g *storageGuard) isMount(dir string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, point := g.points[dir]
	return point || g.mounted[dir]
}

// otherMounts remembers the mounts that a later walk read under another name, as the start's are.
func (g *storageGuard) otherMounts(dirs []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, dir := range dirs {
		if g.mounted == nil {
			g.mounted = map[string]bool{}
		}
		g.mounted[dir] = true
	}
}

// known is every root and mount there is a point for, in order.
func (g *storageGuard) known() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Sorted(maps.Keys(g.points))
}

// unreadAtStart reports whether dir itself is one the startup walk could not read. One it
// declined, as a second path to a folder it read, or as excluded, is not.
func (g *storageGuard) unreadAtStart(dir string) bool { return g.unread[dir] && !g.excluded(dir) }

// unidentified reports whether check's answer is about an ordinary folder that could not be
// looked at. Storage is known by its root and its mounts, and those were looked at first.
func (g *storageGuard) unidentified(at, why string) bool {
	_, point := g.point(at)
	return !point && strings.HasPrefix(why, storageUnidentified)
}

// update changes the point at dir, making one where there is none.
func (g *storageGuard) update(dir string, change func(*storagePoint)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.points[dir]
	change(&p)
	g.points[dir] = p
}

// sighted looks at the storage under a directory a pass has just listed, so that a mount which
// appeared there is known before it goes away again. The pass lists every directory above it
// too, so only dir itself is asked about: a stat and a statfs, and the mount table once more
// when its inode is not one already known (isOther).
func (g *storageGuard) sighted(log *slog.Logger, dir string) {
	dir = filepath.Clean(dir)
	host := g.platform()
	live, err := host.Inspect(dir)
	if err != nil {
		return
	}
	for d := dir; ; d = filepath.Dir(d) {
		if p, ok := g.point(d); ok {
			if d != dir {
				if other, err := g.isOther(host, dir, live, p.was); err == nil && !other {
					return
				}
			}
			break
		}
		if d == filepath.Dir(d) {
			return
		}
	}
	if at, why := g.check(dir); why != "" {
		g.report(log, at, why)
	}
}

// check reports where what holds dir is no evidence about a missing file, and why; why is ""
// when it all is. dir itself need not exist: a directory deleted from storage that is present
// is an ordinary deletion.
func (g *storageGuard) check(dir string) (at, why string) {
	dir = filepath.Clean(dir)
	var chain []string // the points at or above dir, nearest first
	for d := dir; ; d = filepath.Dir(d) {
		if why, ok := g.isDeclined(d); ok {
			return d, why
		}
		if g.excluded(d) {
			return d, storageUncovered
		}
		if _, ok := g.point(d); ok {
			chain = append(chain, d)
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	if len(chain) == 0 {
		return dir, storageUncovered
	}
	host := g.platform()
	for _, d := range slices.Backward(chain) {
		if why := g.checkPoint(host, d); why != "" {
			return d, why
		}
	}
	// Between the nearest point and dir, a directory on other storage is a mount that appeared.
	// The topmost is the mount itself, so one mount is one point and one report.
	// One that could not be told is no evidence now, and nothing to remember.
	nearest, _ := g.point(chain[0])
	var mount startup.Info
	unknownAt, unknown := "", ""
	for d := dir; d != chain[0]; d = filepath.Dir(d) {
		other := false
		live, err := host.Inspect(d)
		if err == nil {
			other, err = g.isOther(host, d, live, nearest.was)
		}
		switch {
		case notThere(err):
			// A link that is still there says that what it led to was not deleted through it.
			if _, err := os.Lstat(d); err == nil {
				unknownAt, unknown = d, storageDangling
			}
		case err != nil:
			unknownAt, unknown = d, storageUnidentified+err.Error()
		case other:
			at, mount = d, live
		}
	}
	if at == "" {
		return unknownAt, unknown
	}
	g.update(at, func(p *storagePoint) {
		if !p.changed {
			p.only = mount
		}
		p.changed = true
	})
	return at, storageOther
}

// accepted makes a mount that a later walk accepted a point like the start's, so that a file
// missing there is judged as on any other. It stays one that proves nothing where a missing file
// may have been on something else: other storage was seen there, or a folder that it now hides.
func (g *storageGuard) accepted(dir string, live startup.Info, hasEntries bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, known := g.points[dir]; known && (p.was != (startup.Info{}) || p.only != live) {
		return
	}
	for seen := range g.plain {
		if seen == dir || strings.HasPrefix(seen, dir+string(filepath.Separator)) {
			g.points[dir] = storagePoint{changed: true}
			return
		}
	}
	g.points[dir] = storagePoint{was: live, hadEntries: hasEntries}
}

// nowRead ends what the start said of directories that it read under another name, which is gone
// since. One it could not look at stays declined: what was there is not known.
func (g *storageGuard) nowRead(renamed []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, dir := range renamed {
		if g.declined[dir] == storageUncovered {
			delete(g.declined, dir)
		}
	}
}

// isOther reports whether dir, beneath a point that was above, is on a mount of its own. A
// mount of the SAME filesystem shows only as another inode, and so does a folder deleted and
// made again; the mount table tells those two apart, and is asked once for each such folder.
// Where it cannot be read there is no answer, which is an error; nor is there where dir changed
// before the table was read, since the answer is then about something else.
func (g *storageGuard) isOther(host startup.Platform, dir string, live, above startup.Info) (bool, error) {
	if live.DevID != above.DevID || live.Region.FS != above.Region.FS {
		return true, nil
	}
	if g.walk == nil {
		return false, nil
	}
	if was, covered := g.walk.Directory(dir); covered && was == live {
		return false, nil
	}
	g.mu.Lock()
	known := g.plain[dir] == live
	g.mu.Unlock()
	if known {
		return false, nil
	}
	mounted, err := host.MountPoint(dir)
	if err != nil || mounted {
		return mounted, err
	}
	if again, err := host.Inspect(dir); err != nil || again != live {
		return false, errStorageMoved
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.plain == nil {
		g.plain = map[string]startup.Info{}
	}
	g.plain[dir] = live
	return false, nil
}

// checkPoint is check for one point.
func (g *storageGuard) checkPoint(host startup.Platform, dir string) string {
	p, _ := g.point(dir)
	if p.changed && p.was == (startup.Info{}) && p.only == (startup.Info{}) {
		return storageOther // whatever is there now, and it may be a mount that no longer answers
	}
	live, empty, why := lookIn(host, dir)
	switch {
	case live == (startup.Info{}):
		return why
	case live != p.was:
		// A start that held nothing was a bare mountpoint, and this is what it was waiting for.
		// Other storage that lists something is another library.
		if !p.hadEntries || (why == "" && !empty) {
			g.update(dir, func(p *storagePoint) {
				p.changed = true
				if live != p.only && !(why == "" && empty) {
					p.only = startup.Info{}
				}
			})
		}
		return storageOther
	case p.changed:
		return storageChanged
	case why != "":
		return why
	case !empty:
		g.update(dir, func(p *storagePoint) { p.hadEntries = true })
	case p.hadEntries:
		return storageEmptied
	}
	return ""
}

// confirmGone reports whether a file under dir is gone from storage that is present. The caller
// has already looked and not found it; gone looks again, between two checks of the storage and of
// the nearest folder that is there. So a mount that was away for the caller's look and is back by
// the first check is caught, and so is one that goes away after that check and is still away at
// the second. One that goes away AND comes back between the two checks is not: nothing here can
// see that.
func (g *storageGuard) confirmGone(log *slog.Logger, dir string, gone func() bool) bool {
	present := func() bool {
		if at, why := g.check(dir); why != "" {
			g.report(log, at, why)
			return false
		}
		if at, why := g.emptyAbove(dir); why != "" {
			g.reportEmpty(log, at, why)
			return false
		}
		return true
	}
	return present() && gone() && present()
}

// nameGone reports whether name, which was not there a moment ago, is gone from storage that is
// present: the nearest folder above it that is there holds something, is on the storage of the
// start, and no mount was between the two. Of a folder the walk declined check draws no conclusion,
// so where that is another name of one that is read, which now says, the read name is asked about
// instead. A root this run did not check has only its content to show that it is there.
func (g *storageGuard) nameGone(now *startup.Storage, name string) bool {
	top := filepath.Clean(name)
	for {
		if g.isMount(top) {
			return false
		}
		above := filepath.Dir(top)
		if _, err := os.Lstat(above); err == nil {
			break
		} else if !notThere(err) || above == top {
			return false
		}
		top = above
	}
	folder := filepath.Dir(top)
	present := func() bool {
		_, why := g.check(folder)
		if why == storageUncovered && now != nil {
			names, _ := now.OtherNames(filepath.Join(folder, "x"))
			for _, name := range names {
				if covered := filepath.Dir(name); why != "" && sameFile(folder, covered) {
					_, why = g.check(covered)
				}
			}
		}
		_, empty := g.emptyAbove(folder)
		return (why == "" || why == storageUnchecked) && empty == ""
	}
	if !present() {
		return false
	}
	_, err := os.Lstat(top)
	return notThere(err) && present()
}

// emptyAbove finds the nearest folder at or above dir that is there, and reports it, and why it
// is no evidence, where nothing in it shows that it is more than a bare mountpoint. why is ""
// where something does. It remembers no storage, so it holds for a start made while a drive was
// away. It looks no higher than the nearest root or mount, which check has just found present.
func (g *storageGuard) emptyAbove(dir string) (at, why string) {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		held, err := g.holdsSomething(d)
		_, point := g.point(d)
		switch {
		case notThere(err) && (point || d == filepath.Dir(d)):
			return d, storageMissing
		case notThere(err):
		case err != nil:
			return d, storageUnlisted + err.Error()
		case !held:
			return d, folderEmpty
		}
		g.mu.Lock()
		delete(g.empty, d) // reported again if it empties again
		g.mu.Unlock()
		if err == nil {
			return "", ""
		}
	}
}

// holdsSomething reports whether dir lists anything that counts (countsAsContent).
func (g *storageGuard) holdsSomething(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	for {
		names, err := f.Readdirnames(64)
		if slices.ContainsFunc(names, func(name string) bool { return g.countsAsContent(dir, name) }) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// litter is what systems and file managers leave in a folder nobody put anything in, in lower
// case. Names that begin with a dot are litter without being listed.
var litter = map[string]bool{
	"lost+found": true, "thumbs.db": true, "desktop.ini": true, "$recycle.bin": true,
	"system volume information": true, "@eadir": true, "#recycle": true, "@recycle": true, "#snapshot": true,
	"aquota.user": true, "aquota.group": true,
}

// countsAsContent reports whether an entry shows that somebody's files are in its folder. What
// holdfast, an operating system or a file manager leaves by itself does not: any of it can be in
// a bare mountpoint, and on a drive that was just formatted. Leaving out too much keeps a record
// too long, leaving out too little loses one.
//
// A film always counts, whatever its name begins with: a record can make the file at its path
// wait, and that file has to be able to end it. A scan takes "._film.mkv" for a film by its name,
// and so may a record; but that is also what a Mac calls the file it keeps beside film.mkv, and
// leaves behind. Only what is in it tells those two apart.
func (g *storageGuard) countsAsContent(dir, name string) bool {
	switch {
	case isTempName(name), IsRetainedReplacementName(name), litter[strings.ToLower(name)]:
		return false
	case strings.HasPrefix(name, "._"):
		return IsSourceName(name, g.exts) && !maybeAppleDouble(filepath.Join(dir, name))
	case strings.HasPrefix(name, "."):
		return IsSourceName(name, g.exts)
	}
	return true
}

// maybeAppleDouble reports whether path is a Mac's companion file, by the number one begins with,
// or could not be told from one. Only a regular file is opened: a pipe would hold the pass up.
func maybeAppleDouble(path string) bool {
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer func() { _ = f.Close() }()
	var magic [4]byte
	_, err = io.ReadFull(f, magic[:])
	return err != nil || magic == [4]byte{0x00, 0x05, 0x16, 0x07}
}

// reportEmpty says that nothing is concluded from a folder, once until it holds something, and
// again where the reason changes. Of an empty folder it cannot tell a deletion from a drive that
// is away, so it claims neither, and asks for nothing where it was a deletion. A folder that
// cannot be read needs somebody to act, so that is a warning.
func (g *storageGuard) reportEmpty(log *slog.Logger, at, why string) {
	g.mu.Lock()
	known := g.empty[at] == why
	if g.empty == nil {
		g.empty = map[string]string{}
	}
	g.empty[at] = why
	g.mu.Unlock()
	if known {
		return
	}
	if why != folderEmpty {
		log.Warn("a folder could not be read, so the ledger rows and undo records of files missing from it are kept",
			"folder", at, "why", why,
			"next", "let holdfast list the folder, and mount the drive if one belongs there: this ends on the first pass that can read it")
		return
	}
	log.Info("the ledger rows and undo records of files missing from a folder are kept, because nothing there shows whether they were deleted",
		"folder", at, "why", why,
		"next", "if a drive belongs there, mount it; if the files were deleted, there is nothing to do: "+
			"this ends when the folder holds a file again, or is deleted from a folder that holds something")
}

// report says that a path is no evidence, once until it clears (beginPass), and once more where
// it turns out that it never will.
func (g *storageGuard) report(log *slog.Logger, at, why string) {
	g.mu.Lock()
	was, known := g.away[at]
	known = known && (why != storageChanged || was == storageChanged)
	if !known {
		if g.away == nil {
			g.away = map[string]string{}
		}
		g.away[at] = why
		if g.warned == nil {
			g.warned = map[string]bool{}
		}
		g.warned[at] = why != storageUncovered && why != storageUnchecked
	}
	g.mu.Unlock()
	switch {
	case known:
	case why == storageUncovered || why == storageUnchecked:
		log.Info("the undo record of a missing original is kept: this run does not read the folder it was in, "+
			"so it cannot tell a deleted file from missing storage", "path", at, "why", why)
	default:
		log.Warn("library storage is not what it was at the start, so a file missing there is not taken as deleted: "+
			"no ledger row is pruned and no undo record is dropped for it",
			"path", at, "why", why,
			"next", "put the storage back as it was at the start; if the change is meant, or this does not clear, "+
				"restart holdfast with the storage mounted")
	}
}

// leftOutAtStart reports whether the startup walk itself did not cover dir, and said so.
func (g *storageGuard) leftOutAtStart(dir string) bool {
	why, _ := g.isDeclined(dir)
	return why == storageUncovered
}

func (g *storageGuard) isDeclined(dir string) (why string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	why, ok = g.declined[dir]
	return why, ok
}

// warnedThisPass reports whether the guard has warned of dir since the pass began.
func (g *storageGuard) warnedThisPass(dir string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.warned[dir]
}

// otherSeen takes a walk's word that other storage is at dir than was recorded of it, for a
// folder the pass will not list and sighted is not asked about. It is remembered without
// looking again, because by now it can be gone. A root or a mount has a point, and its own
// rule for what an outage looks like.
func (g *storageGuard) otherSeen(log *slog.Logger, dir string) {
	if _, ok := g.point(dir); !ok {
		g.update(dir, func(p *storagePoint) { p.changed = true })
	}
	if at, why := g.check(dir); why != "" {
		g.report(log, at, why)
	}
}

// awaitsWalk reports whether the mount at dir appeared since the start and is still the only
// storage seen there. The walk of this pass is about to accept it or to say why not, and until
// then a row or a record that is held for it is reported where it is decided.
func (g *storageGuard) awaitsWalk(dir string) bool {
	p, _ := g.point(dir)
	if p.only == (startup.Info{}) || p.was != (startup.Info{}) {
		return false
	}
	live, err := g.platform().Inspect(dir)
	return err == nil && live == p.only
}

// beginPass reports, once per change and not once per pass, each root and mount whose storage
// went away or came back since the last pass.
func (g *storageGuard) beginPass(log *slog.Logger) {
	g.mu.Lock()
	g.warned = nil
	dirs := make([]string, 0, len(g.points))
	for d := range g.points {
		dirs = append(dirs, d)
	}
	for d := range g.away {
		if _, ok := g.points[d]; !ok {
			dirs = append(dirs, d)
		}
	}
	g.mu.Unlock()
	slices.Sort(dirs)
	for _, d := range dirs {
		at, why := g.check(d)
		if why == storageOther && at == d && g.awaitsWalk(d) {
			continue
		}
		if why != "" {
			g.report(log, at, why) // at is d, or the point above it that hides d
			continue
		}
		g.mu.Lock()
		was, cleared := g.away[d]
		delete(g.away, d)
		g.mu.Unlock()
		if cleared {
			log.Info("library storage is back: a file missing there is taken as deleted again", "path", d, "was", was)
		}
	}
}

// lookIn reports what dir is and whether it lists nothing, both of the one directory it opens:
// by path, storage that comes back between the two questions would answer one each. Opening
// comes first because it is what mounts an automount; a stat of an idle one describes only its
// trigger. why is "" when both questions were answered. live is the zero value when dir could
// not be identified; a directory that cannot be opened is still identified by its path.
func lookIn(host startup.Platform, dir string) (live startup.Info, empty bool, why string) {
	f, err := os.Open(dir)
	switch {
	case notThere(err):
		return live, false, storageMissing
	case err != nil:
		live, _ = host.Inspect(dir)
		return live, false, storageUnlisted + err.Error()
	}
	defer func() { _ = f.Close() }()
	// The descriptor's own name in /proc leads to the open directory, whatever dir names by now.
	if live, err = host.Inspect(fmt.Sprintf("/proc/self/fd/%d", f.Fd())); err != nil {
		return startup.Info{}, false, storageUnidentified + err.Error()
	}
	if _, err = f.Readdirnames(1); err != nil && err != io.EOF {
		return live, false, storageUnlisted + err.Error()
	}
	return live, err == io.EOF, ""
}
