package engine

// The undo window (UNDO-6): a bounded period in which the one irreversible act this
// tool performs can be walked back.
//
// The swap is a rename over the source, so the original is destroyed by the swap
// itself and nothing keeps it. Every gate in front of that rename is an ESTIMATE -
// a very good one, measured against the source, but still a verdict taken by a
// machine about whether a file looks the same. The delete is not an estimate.
//
// What closes the gap is `link(2)`: a second name for the SAME data, taken before
// the rename. It costs no additional space (there is one inode either way) and it
// keeps the original's bytes alive after the rename has taken its only other name
// away. `unlink(2)` then frees that data when - and only when - the last name for it
// goes, which is what the release below reports honestly rather than assuming.
//
// Two properties of a link bound the design and are not negotiable:
//
//   - A link cannot cross a mount point (`link(2)` fails with EXDEV when the two
//     paths "are not on the same mounted filesystem"), so the retention area is a
//     directory INSIDE the source's own directory. Same directory, same filesystem,
//     by construction - the identical argument the same-directory temp already rests
//     on.
//   - A link raises the source's link count, and this tool SKIPS a file with more
//     than one link (an *arr import that is also an active seed). A retention left
//     behind by an interrupted run would therefore park the file it was protecting.
//     The hardlink guard discounts links this tool itself holds; a foreign link still
//     skips exactly as it did before.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// UndoMarker is the fixed infix in a retained original's name, so a retained file is
// always identifiable from its NAME alone - which is what the scan and the startup
// walk both need, since they decide what to enumerate without opening anything. It
// mirrors TempMarker and serves the same purpose: this tool's own working files are
// never mistaken for library media, whatever extension they carry.
const UndoMarker = "__undo__"

// UndoSuffix is the final extension of a retained original's name (S0177), the
// counterpart of TempSuffix: a retained original is a complete, playable copy of a film
// sitting in a library folder for the whole window, and a media server or an *arr app
// scanning by extension would otherwise offer it as a duplicate. Whether one of them skips
// a dot-directory is that app's behaviour, and not something holdfast controls.
const UndoSuffix = ".holdfast-undo"

// UndoDirName is the per-directory retention area. It lives INSIDE the source's own
// directory because a hard link cannot cross a filesystem boundary, and a directory
// beside the file is the only location guaranteed to be on the same one.
const UndoDirName = ".holdfast-undo"

// isUndoName reports whether a basename is a retained original, of either generation
// (retainedPathFor, legacyRetainedPathFor): both carry the marker.
func isUndoName(base string) bool { return strings.Contains(base, "."+UndoMarker) }

// undoDirFor returns the retention area for files in dir.
func undoDirFor(dir string) string { return filepath.Join(dir, UndoDirName) }

// retainedPathFor is the retained original's full path:
// `<stem>.<fingerprint>.__undo__.<ext>.holdfast-undo`, in the retention area beside the
// source.
//
// It ends in UndoSuffix rather than in the source's extension, so no scan of a library
// folder that goes by extension - holdfast's own included, whatever video_exts says - takes
// it for a film. The source's extension is still IN the name, ahead of the suffix, so the
// name says what the file is and an operator who wants to look at it before deciding can
// see what to open it as; a restore does not read it at all, but renames the file back to
// the path its record names. And the scan's exclusion does not rest on the suffix: the
// marker is what keeps a retained original out (Eligibility.Name), with any extension
// configured, as it is for a retention an earlier build named `.mkv`.
//
// The fingerprint is in the name so two retentions of the same path (a swap, a
// restore, a later swap) can never collide, and so a caller can compute the name a
// given source WOULD get without consulting the ledger - which is how a retained link
// left by a run that died before its ledger write is still recognised as ours.
//
// Where the suffix would take the name past NAME_MAX, or the path past PATH_MAX, the
// earlier name (legacyRetainedPathFor) is the retained name instead, for the reason
// tempPath gives: a source whose retention fitted before this suffix existed must still
// be retainable, and every reader of a retained name accepts both generations.
func retainedPathFor(src, fingerprint string) string {
	earlier := legacyRetainedPathFor(src, fingerprint)
	if p := earlier + UndoSuffix; nameFits(p) {
		return p
	}
	return earlier
}

// legacyRetainedPathFor is the name every build before S0177 gave a retained original,
// `<stem>.<fingerprint>.__undo__.<ext>`: retainedPathFor without UndoSuffix. Retentions
// already on disk keep it. Their records name it, so a restore and a release act on it as
// they always did, and the hardlink guard and the retention both still recognise it as
// holdfast's own (heldLinksIn, retain).
func legacyRetainedPathFor(src, fingerprint string) string {
	base := filepath.Base(src)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	safe := strings.NewReplacer(":", "-", "/", "-").Replace(fingerprint)
	return filepath.Join(undoDirFor(filepath.Dir(src)), stem+"."+safe+"."+UndoMarker+ext)
}

// errRetentionExists is returned when the retention area already holds a DIFFERENT
// file at the name this retention wants. It is a refusal, not a collision to resolve:
// the tool does not know what those other bytes are, and overwriting them would be
// destroying something to make room for a safety net.
var errRetentionExists = errors.New("a different file already occupies the retained name")

// errEarlierRetentionRecorded is returned when a live retention record, one an earlier
// build wrote, names the link that build took for this same original. That retention keeps
// its name and its expiry and is released on its own schedule; a second retention of the
// same bytes taken beside it would outlive the record the swap then rewrites, holding the
// space for good. So this one waits, as any retention that cannot be taken does, and the
// file is taken on the first scan after that record's window has closed. ProcessFile asks for
// such a record before it encodes (undo_live.go), so this is the retention's own last line.
var errEarlierRetentionRecorded = errors.New("a retention an earlier build recorded still holds this original under its earlier name")

// UndoWindow is the retention/restore/release surface, over the same store the engine
// writes through. It is deliberately separable from Engine: a restore needs the config
// and the ledger and nothing else - no ffmpeg, no encoder capability check, no probe -
// so `holdfast restore` can be a cheap local command rather than a daemon start.
type UndoWindow struct {
	Cfg   config.Config
	Store store.Store
	Log   *slog.Logger

	// now is a test seam for the clock. Production leaves it nil and uses time.Now;
	// a test uses it to place a retention's expiry in the past without sleeping.
	now func() time.Time

	// afterArea, when non-nil, is called with the retention area immediately after retain
	// has created it and before it links into it - the window in which a sibling's prune
	// can remove it. Production leaves it nil.
	afterArea func(area string)

	// freeBytes and fsID are test seams for the free-space floor (undo_retain.go): the free
	// space on the filesystem holding a path, and that filesystem's identity. Production leaves
	// them nil and reads internal/diskfree.
	freeBytes func(path string) (uint64, error)
	fsID      func(path string) (string, error)

	// storage is the engine's guard (storage.go): what tells an original that is gone from one
	// whose storage is away. nil outside an engine, where nothing recorded the storage at a
	// start to compare with.
	storage *storageGuard

	// links is the system's rule about who may link a file.
	links linkRule

	// beforeLastLook, when non-nil, is called by Restore between finding the swapped file in
	// place and looking for the retained original again. Production leaves it nil.
	beforeLastLook func()

	// sameName is the records ReleaseExpired listed, by the name of their retained file
	// (promisedByAnother).
	sameName map[string][]store.Retained

	// renameFn, when non-nil, replaces the move a Restore makes. Production leaves it nil.
	renameFn func(oldpath, newpath string) error

	// reads answers for the ledger where nothing is written: a plan, and a dry run. nil asks Store.
	reads LedgerReader
}

// reader is what this window reads the ledger through, nil where there is none.
func (u *UndoWindow) reader() LedgerReader {
	switch {
	case u.reads != nil:
		return u.reads
	case u.Store != nil:
		return u.Store
	}
	return nil
}

// NewUndoWindow builds the undo surface over a store.
func NewUndoWindow(cfg config.Config, st store.Store, log *slog.Logger) *UndoWindow {
	if log == nil {
		log = slog.Default()
	}
	return &UndoWindow{Cfg: cfg, Store: st, Log: log}
}

// undo returns the engine's own view of the window, so ProcessFile and RunOneshot use
// exactly the code path `holdfast restore` does.
func (e *Engine) undo() *UndoWindow {
	u := NewUndoWindow(e.Cfg, e.Store, e.Log)
	u.now = e.undoNow
	u.afterArea = e.hookUndoArea
	u.storage = e.storageGuard()
	u.links = e.linkRule
	if once := e.dryRecords.Load(); once != nil {
		u.reads = once
	}
	return u
}

// retainedLinks is how many of f's hard links this tool holds through the undo
// window.
//
// It asks the same question whether or not undo_window_hours is still non-zero,
// because the question is WHOSE link this is, and a link this tool took does not
// become a foreign seed when a setting changes. Gating it on the setting is how an
// operator who turns the window off parks the very file it was protecting, under a
// guard token that is factually wrong about the extra link, and permanently, since
// what would clear that token is the link going away and the link is this tool's own.
//
// The cost is bounded by the caller, not by the setting: the hardlink guard asks only
// about a file that ALREADY has more than one link, which is rare, and a library that
// never used the window answers it from an empty table.
func (e *Engine) retainedLinks(ctx context.Context, f, fingerprint string) uint64 {
	return e.undo().heldLinks(ctx, f, fingerprint)
}

func (u *UndoWindow) clock() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

// Enabled reports whether the window is open at all.
func (u *UndoWindow) Enabled() bool { return u.Cfg.UndoEnabled() }

// retain takes the second reference to src's data and records it, returning the
// retained path. It runs BEFORE the rename, and its failure is the reason a file is
// skipped rather than swapped: a swap this tool cannot undo is not one it takes while
// the operator has asked for a window in which to undo it.
//
// It is idempotent against its own leftovers. An interrupted run can leave a retained
// link on disk (and a record beside it) for a source that was never swapped; retaining
// again must then REUSE that link rather than fail on `os.Link`'s EEXIST, or the very
// first crash would park the file for as long as the record lived. A leftover an earlier
// build left under the earlier name is carried to this build's name first (carryEarlierLink),
// so the swap ends with one retained name for the original, not two.
//
// The area is SHARED by every job whose source sits in the same directory, and a job that
// abandons or releases its retention prunes the area when that leaves it empty
// (pruneUndoDir). A sibling's prune landing between this job creating the area and linking
// into it removes the directory the link names, so a link that fails for want of the area -
// the area gone, not the source - creates it again and links again (S0163). That is bounded:
// each retry needs another sibling to empty the area in the same instant, and a retention
// that still cannot be taken is the ordinary skip.
func (u *UndoWindow) retain(ctx context.Context, src, fingerprint string) (string, error) {
	for attempt := 1; ; attempt++ {
		dst, err := u.takeLink(ctx, src, fingerprint)
		if err != nil {
			return "", err
		}
		if err := u.renewRecordsOf(ctx, src, dst); err != nil {
			u.discard(ctx, src, dst)
			return "", err
		}
		// No sweep removes the link from here on, but one may have finished just before.
		source, serr := os.Stat(src)
		link, lerr := os.Stat(dst)
		switch {
		case serr == nil && lerr == nil && os.SameFile(source, link):
			return dst, nil
		case errors.Is(lerr, os.ErrNotExist): // taken again below
		case lerr != nil:
			return "", fmt.Errorf("%w: %w", errLinkUnproven, lerr)
		case serr != nil && !notThere(serr):
			return "", fmt.Errorf("%w: %w", errLinkUnproven, serr)
		default:
			u.discard(ctx, src, dst) // keeps it, and says where it is
			return "", fmt.Errorf("%w (%s)", errSourceReplaced, dst)
		}
		if attempt == retainAttempts {
			return "", fmt.Errorf("link the original: %s was released each time it was taken", dst)
		}
	}
}

// renewRecordsOf keeps every release sweep, in this process or another, away from the link at dst,
// which a swap is about to make the original's only name. A record an interrupted run left may
// name it, and may have expired: a sweep that read that record would delete the link after the
// rename. Giving the record a new window first settles it in the ledger. A sweep removes a link
// only once it has claimed the record it read (claimRelease), so either that record is no longer
// the one it read, or the claim came first and this swap waits.
//
// This job's own record, under src, is written anew after the swap, so it need only last until then.
// One that knows the file by another name stays beside the new record, and the first of the two to
// expire takes the link they share. So that one gets a whole window, whatever is left of its own.
//
// A job that gives up afterwards leaves a record its new window. A file whose jobs keep failing can
// so renew it again and again until max_failures parks the file. That holds no space: the
// source is still there, and the link is a second name for it. Once another file takes its place,
// no job asks for this link again and the record runs out.
func (u *UndoWindow) renewRecordsOf(ctx context.Context, src, dst string) error {
	if u.Store == nil {
		return nil // no ledger holds no record, and a sweep has nothing to go by
	}
	named, doubt, err := u.recordsOf(ctx, dst)
	if err != nil {
		return fmt.Errorf("could not establish whether %s is being released: %w", dst, err)
	}
	if doubt != nil {
		return doubt
	}
	for _, r := range named {
		need := releaseClaimFor
		if r.SourcePath != src {
			need = u.Cfg.UndoWindow()
		}
		switch ok, err := u.outlastSweeps(ctx, &r, need, u.Cfg.UndoWindow()); {
		case err != nil:
			return err
		case !ok:
			return fmt.Errorf("%w (%s)", errReleaseUnderWay, dst)
		}
	}
	return nil
}

// outlastSweeps makes sure that no sweep takes r's file for as long as a job or a restore needs it:
// a record that does not outlast need gets a window of d from now. False says a
// sweep has claimed the record, or that it is not the one that was read any more.
func (u *UndoWindow) outlastSweeps(ctx context.Context, r *store.Retained, need, d time.Duration) (bool, error) {
	now := u.clock()
	if r.BeingReleased() {
		return false, nil
	}
	if r.Kept() == "" && r.ExpiresAt > now.Add(need).Unix() {
		return true, nil
	}
	expires := now.Add(d).Unix()
	ok, err := u.Store.SetRetentionExpiry(ctx, *r, expires)
	if ok {
		r.ExpiresAt = expires
	}
	return ok, err
}

// errReleaseUnderWay is a retained original a release sweep has claimed: its link is about to go,
// so no swap may count on it. The file is taken on a later scan, once the sweep is done.
var errReleaseUnderWay = errors.New("a release of this retained original is under way")

// takeLink is retain without the record: the link alone.
func (u *UndoWindow) takeLink(ctx context.Context, src, fingerprint string) (string, error) {
	dst := retainedPathFor(src, fingerprint)
	area := filepath.Dir(dst)
	var err error
	for attempt := 1; ; attempt++ {
		if err := os.MkdirAll(area, 0o755); err != nil {
			return "", fmt.Errorf("create the retention area: %w", err)
		}
		if u.afterArea != nil {
			u.afterArea(area)
		}
		if err := u.carryEarlierLink(ctx, src, fingerprint, dst); err != nil {
			return "", err
		}
		err = os.Link(src, dst)
		if err == nil {
			return dst, nil
		}
		if attempt < retainAttempts && errors.Is(err, fs.ErrNotExist) && areaGone(area) {
			continue
		}
		break
	}
	if !errors.Is(err, os.ErrExist) {
		// EXDEV lands here when the retention area is not on the source's filesystem,
		// which the same-directory layout makes impossible - but a bind mount over
		// the retention directory would do it, and the honest answer is the same as
		// for a permission failure: this file cannot be retained, so it is not
		// swapped.
		return "", fmt.Errorf("link the original: %w", err)
	}
	// Something is already at the retained name. If it is the SAME data (our own
	// link, from a run that was interrupted between the link and the rename) the
	// retention is already taken and there is nothing to do. If it is anything else,
	// refuse - see errRetentionExists.
	if sameFile(src, dst) {
		return dst, nil
	}
	return "", fmt.Errorf("%w (%s)", errRetentionExists, dst)
}

// errNoLedgerAnswer is a leftover link the ledger could not speak for: no verdict on the file.
var errNoLedgerAnswer = errors.New("the ledger could not say whether an undo record names the link")

// errSourceReplaced is a link whose source is no longer the file it holds.
var errSourceReplaced = errors.New("the source is no longer the file the link holds, so the link may be the last copy of it")

// errLinkUnproven is a link that was taken, and then it or its source could not be read.
var errLinkUnproven = errors.New("the source or the link to it could not be read, so nothing shows that the link still holds it")

// earlierOriginalAt is the file at src's retained name, where that is another original: the name is
// made of the path and the size and time, and a file with all three was here before.
func earlierOriginalAt(src, fingerprint string) (path string, ok bool) {
	path = retainedPathFor(src, fingerprint)
	fi, err := os.Lstat(path)
	return path, err == nil && fi.Mode().IsRegular() && probe.AttributesOf(fi).String() == fingerprint && !sameFile(src, path)
}

// cannotRetain is why retain will fail for src, where that can be seen before an encode is spent on
// it, or nil. It changes nothing, and it is not the answer: retain is, right before the swap.
func (u *UndoWindow) cannotRetain(ctx context.Context, src, fingerprint string) error {
	dst := retainedPathFor(src, fingerprint)
	area := filepath.Dir(dst)
	if u.reader() != nil {
		if _, doubt, err := u.recordsOf(ctx, dst); err == nil && doubt != nil {
			return doubt
		}
	}
	earlier := legacyRetainedPathFor(src, fingerprint)
	if _, err := os.Lstat(dst); notThere(err) && (earlier == dst || !sameRegularFile(src, earlier)) {
		if err := u.links.refuses(src); err != nil {
			return err // no link is there to use again, and none can be made
		}
	}
	fi, err := os.Stat(area)
	switch {
	case err != nil:
		return nil // there is none yet, or nobody can say
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", area)
	}
	if err := writableDir(area); err != nil && !sameFile(src, dst) {
		return err
	}
	if _, err := os.Lstat(dst); err == nil && !sameFile(src, dst) {
		return fmt.Errorf("%w (%s)", errRetentionExists, dst)
	}
	if earlier != dst && sameRegularFile(src, earlier) {
		return u.earlierLinkStays(ctx, earlier)
	}
	return nil
}

// leftoverStuck reports whether an interrupted run's link of src lies in a directory this process
// may not write to, so removeLeftover is known to fail.
func (u *UndoWindow) leftoverStuck(src, fingerprint string) bool {
	for _, p := range retainedNames(src, fingerprint) {
		if sameRegularFile(src, p) && writableDir(filepath.Dir(p)) != nil {
			return true
		}
	}
	return false
}

// writableDir asks the system whether this process may add and remove names in dir.
func writableDir(dir string) error {
	const writeAndSearch = 0x2 | 0x1 // W_OK | X_OK
	if err := syscall.Access(dir, writeAndSearch); err != nil {
		return &os.PathError{Op: "write to", Path: dir, Err: err}
	}
	return nil
}

// removeLeftover removes the link an interrupted run left of src, for a swap with the window OFF.
// That swap retains nothing and records nothing, so after it the leftover would be the original's
// only name, and no record would ever lead there: space nothing gives back, for an original nobody
// asked to keep. While src is still at its path the link is only a second name for it, so
// removing it loses nothing. A link a live record names is that record's, and refuses the swap.
func (u *UndoWindow) removeLeftover(ctx context.Context, src, fingerprint string) error {
	for _, p := range retainedNames(src, fingerprint) {
		if !sameRegularFile(src, p) {
			continue
		}
		recorded, err := u.recordNames(ctx, p)
		if err != nil {
			return fmt.Errorf("%w (%s): %w", errNoLedgerAnswer, p, err)
		}
		if recorded {
			return fmt.Errorf("%w (%s)", errEarlierRetentionRecorded, p)
		}
		if !sameRegularFile(src, p) { // again: the ledger was asked in between
			if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
				continue // another job removed it, which is all this one wanted
			}
			return fmt.Errorf("%w (%s)", errSourceReplaced, p)
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		pruneUndoDir(filepath.Dir(p))
	}
	return nil
}

// retainedNames is every name the undo window may hold src's original under: this build's, and an
// earlier build's.
func retainedNames(src, fingerprint string) []string {
	return []string{retainedPathFor(src, fingerprint), legacyRetainedPathFor(src, fingerprint)}
}

// RetainedLink is the link the undo window took of the file at source, whose fingerprint was key,
// where one is on disk: under this build's name, or an earlier build's. For a swap that ended
// without an undo record, the name is the only thing that leads to it.
func RetainedLink(source, key string) (path string, ok bool) {
	for _, p := range retainedNames(source, key) {
		if _, err := os.Lstat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// retainAttempts bounds how many times a retention creates its area and links into it,
// when a sibling's prune removed the area in between (retain).
const retainAttempts = 3

// areaGone reports whether the retention area no longer exists, which is what tells a link
// that failed because a sibling pruned the area from one that failed because the SOURCE
// went away: the second is not retried, it is the ordinary failure.
func areaGone(area string) bool {
	_, err := os.Lstat(area)
	return errors.Is(err, fs.ErrNotExist)
}

// carryEarlierLink moves the link an earlier build took for this same original - at its
// earlier name, legacyRetainedPathFor - to this build's name, dst, when no record names
// it: the state a run interrupted between the link and the swap leaves, and the one a
// retention most often meets. A same-directory rename is the whole move. Afterwards the
// original has one retained name, this build's, which the swap then records.
//
// It touches nothing it cannot prove is that leftover. A file at the earlier name that is
// NOT this original (another inode, a symbolic link, or nothing at all) is left exactly as
// it is, and the retention goes ahead under this build's name beside it. A leftover a live
// record names is an earlier build's retention and keeps its name and its expiry, so the
// retention waits (errEarlierRetentionRecorded); so it does where the ledger cannot say
// whether one does, because an unanswered question is not a licence to move a retained
// original.
func (u *UndoWindow) carryEarlierLink(ctx context.Context, src, fingerprint, dst string) error {
	earlier := legacyRetainedPathFor(src, fingerprint)
	if earlier == dst {
		// This build's name IS the earlier one here (retainedPathFor: the suffix did not
		// fit), so there is nothing to carry; the link below reuses a leftover as it always has.
		return nil
	}
	if !sameRegularFile(src, earlier) {
		return nil
	}
	if err := u.earlierLinkStays(ctx, earlier); err != nil {
		return err
	}
	switch _, err := os.Lstat(dst); {
	case errors.Is(err, os.ErrNotExist):
		if err := os.Rename(earlier, dst); err != nil {
			return fmt.Errorf("move the link an earlier build took for this original from %s to %s: %w", earlier, dst, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("inspect %s before moving the link an earlier build took for this original: %w", dst, err)
	case sameRegularFile(src, dst):
		// Both names already hold the original. rename(2) does nothing at all when its
		// two paths are links to one file, so the earlier name is removed instead: the
		// original keeps this build's name, and loses nothing.
		if err := os.Remove(earlier); err != nil {
			return fmt.Errorf("remove %s, a second retained name for this original: %w", earlier, err)
		}
		return nil
	default:
		// This build's name holds something else. The earlier name stays exactly as it
		// is, and the link below decides on what is there.
		return nil
	}
}

// earlierLinkStays is why earlier, the link an earlier build took, may not be moved, or nil.
func (u *UndoWindow) earlierLinkStays(ctx context.Context, earlier string) error {
	recorded, err := u.recordNames(ctx, earlier)
	if err != nil {
		return fmt.Errorf("could not establish whether a retention record names %s, the link an earlier build "+
			"took for this original, so it is left where it is: %w", earlier, err)
	}
	if recorded {
		return fmt.Errorf("%w (%s): it is released at its recorded expiry, and this file is taken on the scan after that",
			errEarlierRetentionRecorded, earlier)
	}
	return nil
}

// sameRegularFile is sameFile for a path b that is itself a regular file: a hard link to
// a's inode, never a symbolic link that resolves to it. It is what licenses moving or
// removing b as a second name for a's bytes.
func sameRegularFile(a, b string) bool {
	fi, err := os.Lstat(b)
	return err == nil && fi.Mode().IsRegular() && sameFile(a, b)
}

// recordNames reports whether a live retention record names path as its retained file (recordsOf). A
// record that may, and cannot be compared, is an error, unless another one does.
func (u *UndoWindow) recordNames(ctx context.Context, path string) (bool, error) {
	if u.reader() == nil {
		return false, errors.New("there is no ledger to ask")
	}
	named, doubt, err := u.recordsOf(ctx, path)
	if err != nil || len(named) > 0 {
		return err == nil, err
	}
	return false, doubt
}

// recordsOf is every live retention record that names path as its retained file, under whatever name
// the record knows its folder by. doubt is why one more, which may, cannot be compared.
func (u *UndoWindow) recordsOf(ctx context.Context, path string) (named []store.Retained, doubt, err error) {
	rows, err := u.reader().ListRetained(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		if sameEntry(r.RetainedPath, path) {
			named = append(named, r)
		} else if doubt == nil && strings.EqualFold(filepath.Base(r.RetainedPath), filepath.Base(path)) {
			doubt = folderOutOfSight(r)
		}
	}
	return named, doubt, nil
}

// folderOutOfSight is why nobody can say which folder r's retained original is in, or nil. The path
// may go through a link that has since been removed, to a folder that is still there under another
// name. Such a record is dropped on the first scan after its window has closed, except under no
// configured root: there it stays, and holds the file back, until `holdfast reroot` moves it.
func folderOutOfSight(r store.Retained) error {
	area := filepath.Dir(r.RetainedPath)
	_, err := os.Stat(area)
	if errors.Is(err, os.ErrNotExist) {
		// Without its retention area the media folder says enough: nothing is retained there.
		_, err = os.Stat(filepath.Dir(area))
	}
	if err != nil && r.Kept() != "" {
		return fmt.Errorf("the undo record of %s may be this link's, and its folder cannot be looked at (%w): the record is kept, "+
			"because the copy that original was swapped for is gone too; `holdfast reroot` carries it if the library moved", r.SourcePath, err)
	}
	if err != nil && r.BeingReleased() {
		return fmt.Errorf("the undo record of %s may be this link's, and its folder cannot be looked at (%w): the record is being "+
			"released, and goes on a later scan", r.SourcePath, err)
	}
	if err != nil {
		return fmt.Errorf("the undo record of %s may be this link's, and its folder cannot be looked at (%w): the record goes "+
			"on the first scan after its undo window closes at %s; if it is under no configured root, only `holdfast reroot` ends this", r.SourcePath, err, utc(r.ExpiresAt))
	}
	return nil
}

// sameEntry reports whether a and b are one name in one folder, however each path is spelled: a
// folder can be reached through a link, and storage can ignore case. The same data is not enough:
// a hard-linked copy of a film has a retained link of its own, which is not this one.
func sameEntry(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	nameA, nameB := filepath.Base(a), filepath.Base(b)
	return strings.EqualFold(nameA, nameB) && sameFile(filepath.Dir(a), filepath.Dir(b)) &&
		(nameA == nameB || sameFile(a, b))
}

// foldName is one spelling for all the names strings.EqualFold takes for one, for use as a key.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, name)
}

// discard removes a retained link this run took of src but will not use, because the swap it
// was protecting did not happen. Best effort and logged.
//
// It does so only while src is still the very file the link holds, looked at last of all: the link
// is then a second name for it. Once src is another file or gone, the link may be the last copy,
// and it may not be this job's alone: a job that reached the same file by another name reuses the
// link (retain), and may have swapped the file and be about to record it. So it stays, and the log
// names it. It gets no record from here. Nothing was swapped by this job, and a record says that
// something was: it would hold back the file now at src, and could stand in the way of the record
// the other job is about to write.
//
// The link may be one an interrupted run took AND recorded, which retain reused. The record then
// still promises that original, and where the swap was given up because the source changed, the
// link is the last copy of it. So a link a live record names stays, as it was before this job,
// and so does one the ledger cannot speak for.
func (u *UndoWindow) discard(ctx context.Context, src, path string) {
	if path == "" {
		return
	}
	// Asked even for a cancelled job: the answer decides what is deleted.
	recorded, err := u.recordNames(context.WithoutCancel(ctx), path)
	if err != nil {
		u.Log.Warn("could not establish whether an undo record names this link to the original, so it is left where it is",
			"retained", path, "err", err)
		return
	}
	if recorded {
		return
	}
	switch _, err := os.Lstat(path); {
	case errors.Is(err, os.ErrNotExist): // gone already
		pruneUndoDir(filepath.Dir(path))
		return
	case err != nil:
		u.Log.Warn("this job's swap was given up, and its link to the original cannot be looked at, so it is left where it is",
			"file", src, "retained", path, "err", err)
		return
	case !sameRegularFile(src, path):
		u.Log.Warn("this job's swap was given up, and its source is no longer the file its link holds, so the link to that "+
			"original is kept: it may be the last copy. If another job swapped the file, that job records the original. "+
			"Otherwise nothing restores or releases it: move it back or remove it by hand", "file", src, "retained", path)
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		u.Log.Warn("could not remove the retained original after abandoning the swap it was for",
			"retained", path, "err", err)
	}
	pruneUndoDir(filepath.Dir(path))
}

// pruneUndoDir removes the retention area when it is empty. rmdir(2) fails unless it is an empty
// directory, which is exactly the test wanted: os.Remove would also take away a symbolic link an
// operator put there, and with it the way to every original behind it. So this needs no
// listing and cannot race a concurrent worker's retention into deletion. It CAN land
// between a concurrent worker creating the area and linking into it, which is why retain
// creates it again when its link finds the area gone.
func pruneUndoDir(dir string) {
	if filepath.Base(dir) != UndoDirName {
		return
	}
	_ = syscall.Rmdir(dir)
}

// sameFile reports whether two paths name the same inode on the same device - the
// question "is this retained file another name for that source", which is the whole
// of what distinguishes a link this tool holds from a foreign one.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// record writes the retention to the ledger once the swap has happened, stamping the
// fingerprint of what the swap left behind so a later restore can refuse to overwrite
// content this tool did not write.
func (u *UndoWindow) record(ctx context.Context, sourcePath, swappedPath, retainedPath string, sourceBytes int64) error {
	nowT := u.clock()
	if u.storage != nil {
		// Remembers a mount that appeared here or above, which no pass may have listed; the next
		// pass reports it.
		_, _ = u.storage.check(filepath.Dir(sourcePath))
	}
	r := store.Retained{
		SourcePath:         sourcePath,
		SwappedPath:        swappedPath,
		RetainedPath:       retainedPath,
		SourceBytes:        sourceBytes,
		SwappedFingerprint: probe.Fingerprint(swappedPath),
		RetainedAt:         nowT.Unix(),
		ExpiresAt:          nowT.Add(u.Cfg.UndoWindow()).Unix(),
	}
	var err error
	afterSwap(ctx, func(ctx context.Context) { err = u.Store.Retain(ctx, r) })
	return err
}

// heldLinks counts how many of f's hard links are retained originals THIS TOOL holds:
// a live retention record whose retained file is another name for f itself.
//
// It is what keeps the undo window from tripping the hardlink guard. A retention taken
// before a rename that then never happened (an interrupted run) leaves the source at
// two links, and without this the next scan would skip it as "an active seed" - the
// window would have parked the file it exists to protect. Discounting only links this
// tool can PROVE are its own (same inode, live record) means a foreign link still
// skips exactly as it did before.
func (u *UndoWindow) heldLinks(ctx context.Context, f string, fingerprint string) uint64 {
	return heldLinksIn(ctx, f, fingerprint, u.Store, u.Log)
}

// heldLinksIn is heldLinks over whatever can READ the retention records, which is the
// whole of what the count needs. The undo window asks it through the engine's own store;
// the read-only plan pass asks it through a handle that cannot write, and a caller with no
// ledger at all (a fresh install) passes nil and gets the name-based proof alone.
func heldLinksIn(ctx context.Context, f, fingerprint string, r LedgerReader, log *slog.Logger) uint64 {
	seen := make(map[string]bool, 2)
	var n uint64
	count := func(path string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		if sameFile(f, path) {
			n++
		}
	}

	// The link this tool WOULD have taken for this exact source. It is checked without
	// consulting the ledger at all, because the record is written after the swap and a
	// run killed between the link and that write leaves a real retained link with no
	// row behind it. The name is proof enough on its own: it carries this tool's
	// marker and the source's own fingerprint, and it is only counted when it is
	// literally another name for this inode. Both generations of that name are asked,
	// because the run that was killed may have been an earlier build's.
	count(retainedPathFor(f, fingerprint))
	count(legacyRetainedPathFor(f, fingerprint))

	if r == nil {
		// No ledger to ask: discount only what the name proved, which is the same
		// fail-safe direction an unreadable one takes.
		return n
	}
	rows, err := r.ListRetained(ctx)
	if err != nil {
		// Fail safe: with the ledger unreadable, discount only what the name proved.
		// Anything else is treated as foreign, which is the pre-undo-window behaviour
		// and never a swap this tool could not undo.
		log.Warn("could not read the retained originals (treating every unproven extra link as foreign)", "file", f, "err", err)
		return n
	}
	for _, r := range rows {
		count(r.RetainedPath)
	}
	return n
}

// ReleaseReport is what one release sweep did: how many retentions it released, how
// many bytes that ACTUALLY returned to the filesystem, and how many records named a
// retained original that was no longer there.
//
// Released and BytesReturned are separate figures and neither implies the other.
// Removing a name frees the data only when it was the last name for it (`unlink(2)`:
// "if that name was the last link to a file ... the space it was using is made
// available for reuse"), so a retention whose data survives under a third link is
// released and returns nothing - and says so, rather than reporting a reclaim that
// did not happen.
type ReleaseReport struct {
	Released      int
	BytesReturned int64
	Unrestorable  int

	// Unrooted counts the expired retentions whose retained original was not on disk AND
	// lies under no configured library root. Their records are KEPT, and UnrootedExample
	// names one of them. A path under no root is not evidence that the file is gone: the
	// commonest way to get one is to mount the same library at a new path and edit
	// library_roots to match, and a record dropped then is an original nothing can ever
	// restore or release again - the scan never enumerates a retention area. `holdfast
	// reroot` carries such records to the new path.
	Unrooted        int
	UnrootedExample string

	// StorageAway counts the expired retentions whose retained original was not found while its
	// storage was not what it was at the start. Their records are KEPT: the original may still
	// be on the storage that is away (storage.go, which also logs it, once and not per pass).
	StorageAway int

	// KeptWithoutCopy counts the originals this pass kept past their window because the copy they
	// were swapped for is missing or damaged (release_copy.go). kept is those originals.
	KeptWithoutCopy int
	kept            []store.Retained

	// The retention past the window (undo_retain.go), all zero while it is off. HeldPastWindow
	// and HeldPastWindowBytes are the originals whose window has closed and that this pass KEPT;
	// ReleasedPlayed, ReleasedCeiling and ReleasedFloor split Released by why each of those
	// originals went: a recorded playback past the fraction, the ceiling, or the free-space floor.
	HeldPastWindow      int
	HeldPastWindowBytes int64
	ReleasedPlayed      int
	ReleasedCeiling     int
	ReleasedFloor       int
	// EvidenceUnread says why the playback evidence could not be read this pass, "" when it
	// could. Every original past its window is then held to the ceiling.
	EvidenceUnread string
}

// ReleaseExpired releases every retention whose window has closed. It runs at the
// start of each scan pass, which is what makes the window self-closing: nothing else
// has to be scheduled, and a daemon that is never asked to scan is also never
// reclaiming, so there is nothing to release.
func (u *UndoWindow) ReleaseExpired(ctx context.Context) ReleaseReport {
	var rep ReleaseReport
	rows, err := u.Store.ListRetained(ctx)
	if err != nil {
		u.Log.Warn("could not read the retained originals (nothing released this pass)", "err", err)
		return rep
	}
	nowUnix := u.clock().Unix()
	// With undo_retain_until_played written, an original whose window has closed is released
	// only on the evidence's say-so or at the ceiling (undo_retain.go); nil leaves the window
	// exactly as it always was.
	hold := u.retentionHold(ctx, nowUnix)
	u.sameName = byRetainedName(rows)
	var held []store.Retained
	for _, r := range rows {
		if ctx.Err() != nil {
			break
		}
		if r.Kept() != "" {
			u.settle(ctx, r, releaseWindowClosed, &rep) // looks for the copy again
			continue
		}
		if r.ExpiresAt > nowUnix {
			continue
		}
		if r.BeingReleased() {
			// Claimed by a sweep. One that is still at it finishes by itself; one that died is
			// finished here, on the decision it had made.
			if nowUnix+r.ExpiresAt >= int64(releaseClaimFor.Seconds()) {
				u.settle(ctx, r, releaseWindowClosed, &rep)
			}
			continue
		}
		why := releaseWindowClosed
		if hold != nil {
			if why = hold.decide(r); why == releaseNotYet {
				held = append(held, r)
				continue
			}
		}
		u.settle(ctx, r, why, &rep)
	}
	if hold != nil {
		held = u.enforceFloor(ctx, held, &rep)
		u.reportFloorUnmet(rep.kept)
		hold.report(u.Log, held, &rep)
	}
	if rep.Released > 0 || rep.Unrestorable > 0 {
		u.Log.Info("undo window: released retained original(s)",
			"released", rep.Released, "bytes_returned", rep.BytesReturned, "unrestorable", rep.Unrestorable)
	}
	if rep.Unrooted > 0 {
		u.Log.Warn("undo window: kept the records of expired retained original(s) that lie under no configured library root",
			"records", rep.Unrooted,
			"example", rep.UnrootedExample,
			"tried", "releasing each expired retention at the path its record names",
			"next", "the records are kept and released on a later pass once their path is reachable; "+
				"if that library root moved, `holdfast reroot --from <old root> --to <new root>` carries them to it")
	}
	return rep
}

// releaseClaimFor is how long a sweep's claim on a record is taken for a live one's. A claim is
// held for one removal and one ledger write.
const releaseClaimFor = 10 * time.Minute

// claimRelease marks the record r, still exactly as this sweep read it, as being released, ahead of
// removing its file, and updates r to match. The mark is a negative expiry: the time of the claim,
// so that a claim whose process died can be told from one in progress. The record stays live, and
// leads to the file until the file is gone. False says the record is no longer the one that was
// read, because a swap renewed it, a restore used it or another sweep has it: its file is not this
// sweep's to remove.
func (u *UndoWindow) claimRelease(ctx context.Context, r *store.Retained) (bool, error) {
	mark := -u.clock().Unix()
	ok, err := u.Store.SetRetentionExpiry(ctx, *r, mark)
	if ok {
		r.ExpiresAt = mark
	}
	return ok, err
}

// dropReleased drops the record r of an original that is gone, unless the record has changed since.
// The file is gone either way, so a shutdown does not stop the write.
func (u *UndoWindow) dropReleased(ctx context.Context, r store.Retained) error {
	var err error
	afterSwap(ctx, func(ctx context.Context) { _, err = u.Store.DropRetentionAsRead(ctx, r) })
	return err
}

// settle releases one retention whose time has come, for the reason why, and records what that
// did in rep: a released original's record is dropped, as is the record of one no longer on disk
// under a configured root whose storage is present; every other outcome keeps the record for the
// next pass. It reports what the release did.
func (u *UndoWindow) settle(ctx context.Context, r store.Retained, why releaseReason, rep *ReleaseReport) releaseKind {
	bytes, kind := u.releaseOne(ctx, &r)
	switch kind {
	case releasedFreed, releasedShared:
		rep.Released++
		rep.BytesReturned += bytes
		rep.count(why)
		if why == releasePlayed || why == releaseCeiling {
			u.Log.Info("undo retention: released an original held past its undo window",
				"path", r.SourcePath, "reason", why.String(), "bytes_returned", bytes)
		}
		if err := u.dropReleased(ctx, r); err != nil {
			u.Log.Warn("released the retained original but could not drop its record", "path", r.SourcePath, "err", err)
		}
	case releasedMissing:
		rep.Unrestorable++
		if err := u.dropReleased(ctx, r); err != nil {
			u.Log.Warn("could not drop the record of a retained original that is no longer on disk", "path", r.SourcePath, "err", err)
		}
	case releasedUnrooted:
		// Kept, deliberately: see ReleaseReport.Unrooted.
		rep.Unrooted++
		if rep.UnrootedExample == "" {
			rep.UnrootedExample = r.RetainedPath
		}
	case releasedStorageAway:
		// Kept, deliberately: see ReleaseReport.StorageAway.
		rep.StorageAway++
	case releasedKept:
		rep.KeptWithoutCopy++
		rep.kept = append(rep.kept, r)
	case releasedNotYet:
		// Left for a later pass, and quietly: nobody has to do anything.
	case releasedElsewhere:
		// Not this sweep's any more: whoever changed the record looks after it.
		u.Log.Info("undo window: the record of a retained original changed since this pass listed it, so the original is left",
			"path", r.SourcePath, "retained", r.RetainedPath)
	case releasedFailed:
		// Left in place deliberately: the record still describes a real retained
		// original, so the next pass tries again rather than forgetting a file the
		// operator can still restore.
	}
	return kind
}

// the outcomes of releasing one retention.
type releaseKind int

const (
	releasedFreed       releaseKind = iota // the last name went; the space came back
	releasedShared                         // the name went; the data survives elsewhere, so nothing came back
	releasedMissing                        // there was nothing there to release
	releasedUnrooted                       // not there, and under no configured root; the record stays
	releasedStorageAway                    // not there, and neither is its storage; the record stays
	releasedElsewhere                      // the record is not the one this sweep read, or a restore took the file
	releasedKept                           // the copy it was swapped for is missing or damaged; everything stays
	releasedNotYet                         // another record still needs the file, or the one at the copy's path is too new to judge; everything stays
	releasedFailed                         // the name could not be removed; the record stays
)

// releaseOne removes one retained name and reports what that actually returned.
//
// The link count is read BEFORE the removal, because afterwards there is nothing left
// to ask. More than one link means the data survives under another name and the
// removal returned NOTHING - the figure this reports is the space the filesystem got
// back, not the size of the file whose name was removed. (`unlink(2)` also holds the
// space while any process still has the file open; that is not observable from here,
// so a returned figure is an upper bound on space available immediately, and the tool
// never claims otherwise.)
//
// r is the record as the sweep listed it, which may be a while ago. The removal is preceded by a
// claim on that very record (claimRelease), and a claim that fails removes nothing.
func (u *UndoWindow) releaseOne(ctx context.Context, r *store.Retained) (int64, releaseKind) {
	fi, err := os.Stat(r.RetainedPath)
	if err != nil {
		// Only an answer that the file is NOT THERE licenses dropping the record. A stat
		// that failed for any other reason (a permission, an I/O error, a stale handle) is
		// no finding about the file at all, and the record stays for the next pass.
		if !notThere(err) {
			u.Log.Warn("could not read the retained original (will retry next pass)",
				"path", r.SourcePath, "retained", r.RetainedPath, "err", err)
			return 0, releasedFailed
		}
		if !u.underARoot(r.RetainedPath) {
			return 0, releasedUnrooted
		}
		if u.storage != nil && !u.storage.confirmGone(u.Log, areaParent(*r), func() bool { return isGone(r.RetainedPath) }) {
			return 0, releasedStorageAway
		}
		u.Log.Warn("the retained original is no longer on disk - nothing to release",
			"path", r.SourcePath, "retained", r.RetainedPath)
		return 0, releasedMissing
	}
	if kind, ok := u.mayRelease(ctx, r, fi); !ok {
		return 0, kind
	}
	links := probe.NLink(r.RetainedPath)
	size := fi.Size()
	was := max(r.ExpiresAt, r.RetainedAt) // for a claim a dead sweep left, any time already past
	claimed, err := u.claimRelease(ctx, r)
	if err != nil {
		u.Log.Warn("could not claim the retained original for its release (will retry next pass)",
			"path", r.SourcePath, "retained", r.RetainedPath, "err", err)
		return 0, releasedFailed
	}
	if !claimed {
		return 0, releasedElsewhere
	}
	// Not removed here, the claim is given back. Where that fails too, it runs out.
	giveBack := func() {
		afterSwap(ctx, func(ctx context.Context) {
			if _, uerr := u.Store.SetRetentionExpiry(ctx, *r, was); uerr != nil {
				u.Log.Warn("could not give back the claim on a retained original", "path", r.SourcePath, "err", uerr)
			}
		})
	}
	// The copy again, last of all: the claim is a ledger write, and can take its time.
	if kind, ok := u.mayRelease(ctx, r, fi); !ok {
		if r.BeingReleased() {
			giveBack()
		}
		return 0, kind
	}
	if err := os.Remove(r.RetainedPath); err != nil {
		giveBack()
		if errors.Is(err, os.ErrNotExist) {
			return 0, releasedElsewhere // a restore moved it back first; if not, the next pass finds it missing
		}
		u.Log.Warn("could not release the retained original (will retry next pass)",
			"path", r.SourcePath, "retained", r.RetainedPath, "err", err)
		return 0, releasedFailed
	}
	pruneUndoDir(filepath.Dir(r.RetainedPath))
	if links > 1 {
		u.Log.Info("undo window: released a retained original whose data survives under another link - no space returned",
			"path", r.SourcePath, "links", links)
		return 0, releasedShared
	}
	return size, releasedFreed
}

// RestoreResult is what a restore did, so the CLI can report it and a test can assert
// on it without parsing prose.
type RestoreResult struct {
	// Record is the retention that was acted on (zero-valued when none was found).
	Record store.Retained
	// RestoredAt is the unix second stamped on the ledger, 0 when nothing was restored.
	RestoredAt int64
	// Removed is the file the swap had produced and the restore took away, "" when the
	// restore was an in-place rename over it.
	Removed string
}

// Restore-refusal sentinels. Each is a REFUSAL, never a partial action: on every one
// of them the filesystem is exactly as it was.
var (
	// ErrNothingRetained means there is no live retention for that path: never one,
	// or one already released when its window closed, or one already restored.
	ErrNothingRetained = errors.New("no retained original for that path")
	// ErrUnrestorable means the record's retained original is no longer on disk.
	ErrUnrestorable = errors.New("the retained original is no longer on disk")
	// ErrSwappedFileMoved means the file at the restore target has changed since the
	// swap, so putting the original back would destroy content this tool never wrote.
	ErrSwappedFileMoved = errors.New("the file at that path is not the one holdfast swapped in")
	// ErrOriginalPathOccupied means a file has appeared at the original's own path
	// since a container-changing swap removed it.
	ErrOriginalPathOccupied = errors.New("a file already exists at the original's path")
	// ErrRetentionUnrooted means the record's retained original is not on disk and lies
	// under no configured library root, so its absence says nothing about the file. The
	// record is KEPT (see ReleaseReport.Unrooted): `holdfast reroot` carries it to the
	// root's new path, where it can be restored.
	ErrRetentionUnrooted = errors.New("the retained original lies under no configured library root")
	// ErrRetentionUnreadable means the retained original could not be read for a reason
	// other than its absence (a permission, an I/O error, a stale handle). The record is
	// KEPT: that is no finding about the file.
	ErrRetentionUnreadable = errors.New("the retained original could not be read")
	// ErrRetentionStorageAway means the retained original is not there and neither is anything
	// that shows its storage is, which is what storage that is not mounted looks like. The
	// record is KEPT: a restore runs on its own, with nothing recorded at a start to compare
	// with, so the very file the swap left is its only evidence (swappedInPlace).
	ErrRetentionStorageAway = errors.New("the retained original is not on disk, and nothing shows that its storage is there")
)

// notThere reports whether a stat error says the path does not exist: no entry at it, or a
// component of it that is not a directory. Every other error leaves that open.
func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// isGone reports whether path is not there now. A stat that fails otherwise is not an answer.
func isGone(path string) bool {
	_, err := os.Stat(path)
	return notThere(err)
}

// nothingAt reports whether there is no entry at path, not even a link that leads nowhere.
func nothingAt(path string) bool {
	_, err := os.Lstat(path)
	return notThere(err)
}

// swappedInPlace reports whether the file the swap left is at its path, with the fingerprint
// recorded for it. A stat that fails for any reason, and another file at that path, show
// nothing about the storage.
func swappedInPlace(r store.Retained) bool {
	fi, err := os.Stat(r.SwappedPath)
	return err == nil && probe.AttributesOf(fi).String() == r.SwappedFingerprint
}

// underARoot reports whether p lies under one of the configured library roots: the test
// that tells a retained original that is gone from one whose record names a tree this
// configuration no longer mounts.
func (u *UndoWindow) underARoot(p string) bool {
	_, ok := u.Cfg.RootFor(p)
	return ok
}

// List returns the live retentions, oldest expiry first - what `holdfast restore`
// with no argument prints. HeldBack then answers for them.
func (u *UndoWindow) List(ctx context.Context) ([]store.Retained, error) {
	rows, err := u.Store.ListRetained(ctx)
	u.sameName = byRetainedName(rows)
	return rows, err
}

// Restore puts a retained original back at its own path and records the restore.
//
// Every refusal below happens BEFORE anything is moved, and each names what it
// refused. The order is not arbitrary: nothing-retained first (the common miss), then
// the retained original's own existence (there is no restore to do without it), then
// what is at the destination - because overwriting a file this tool did not write is
// the one failure mode a restore can have that costs an operator data.
func (u *UndoWindow) Restore(ctx context.Context, path string) (RestoreResult, error) {
	var res RestoreResult
	r, ok, err := u.Store.GetRetained(ctx, path)
	if err != nil {
		return res, err
	}
	if !ok || r.RestoredAt != nil {
		return res, fmt.Errorf("%w: %s", ErrNothingRetained, path)
	}
	res.Record = r

	kept, err := os.Stat(r.RetainedPath)
	if err != nil {
		// A stat that failed for any reason but the file not being there says nothing
		// about the file, so the record is kept (see releaseOne).
		if !notThere(err) {
			return res, fmt.Errorf("%w: %s (%v); the record is kept", ErrRetentionUnreadable, r.RetainedPath, err)
		}
		// Under no configured root, the absence is not a finding about the file: the
		// record is kept and the refusal names the command that carries it.
		if !u.underARoot(r.RetainedPath) {
			return res, fmt.Errorf("%w: %s is not on disk under that path (recorded for %s); the record is kept - "+
				"if that library root moved, `holdfast reroot --from <old root> --to <new root>` carries it to the new path",
				ErrRetentionUnrooted, r.RetainedPath, r.SourcePath)
		}
		// The swapped file is asked for BEFORE the second look at the retained original, so
		// storage that comes back in between is seen rather than taken for a deletion.
		proven := swappedInPlace(r)
		if u.beforeLastLook != nil {
			u.beforeLastLook()
		}
		if !proven || !isGone(r.RetainedPath) {
			return res, fmt.Errorf("%w: %s (recorded for %s) is missing, and the file holdfast swapped in at %s is not there as "+
				"it was left; the record is kept - if that storage is not mounted, mount it and restore again; if the original was "+
				"deleted, the running daemon drops the record once its undo window has closed",
				ErrRetentionStorageAway, r.RetainedPath, r.SourcePath, r.SwappedPath)
		}
		// AC13: report it, drop the record, return nothing. A record promising a
		// restore it cannot perform is worse than no record: it is the ledger lying
		// about what is recoverable.
		if derr := u.dropReleased(ctx, r); derr != nil {
			u.Log.Warn("could not drop the record of a retained original that is no longer on disk",
				"path", r.SourcePath, "err", derr)
		}
		return res, fmt.Errorf("%w: %s (recorded at %s; the record has been dropped and 0 bytes were returned)",
			ErrUnrestorable, r.RetainedPath, r.SourcePath)
	}

	// The file at the restore target must be the one the swap left there. A moved
	// size:mtime means something else wrote it - a re-download, an *arr upgrade, a
	// human - and putting the original back would silently destroy that newer content
	// exactly as a swap over a rewritten source would. Both fingerprints are named,
	// because "it changed" without saying from what to what is not something an
	// operator can act on.
	//
	// Nothing at all there is nothing to destroy, and the case a restore matters most in.
	//
	// A container-changing swap removed the original's own path. If something has
	// since appeared there, that is a file nobody asked to replace either - the same
	// refusal the swap's own collision guard takes, for the same reason.
	switch at := InTheWay(r); {
	case at == "":
	case at == r.SwappedPath:
		cur := probe.Fingerprint(at)
		if isGone(at) {
			cur = "a link that leads nowhere"
		}
		return res, fmt.Errorf("%w: %s (holdfast swapped in fingerprint %s, it is now %s) - refusing to overwrite the newer content",
			ErrSwappedFileMoved, at, r.SwappedFingerprint, cur)
	default:
		return res, fmt.Errorf("%w: %s", ErrOriginalPathOccupied, at)
	}

	// A window that closes about now must not take the original away from under the restore. Where a
	// sweep has claimed it already, the rename settles it: one of the two finds the file gone.
	if !r.BeingReleased() {
		switch ok, err := u.outlastSweeps(ctx, &r, releaseClaimFor, releaseClaimFor); {
		case err != nil:
			return res, fmt.Errorf("the ledger could not hold back the release of %s, so nothing was moved - "+
				"restore it again once the ledger can be written: %w", r.RetainedPath, err)
		case !ok:
			return res, fmt.Errorf("the undo record of %s changed while it was being restored, so nothing was moved - "+
				"restore it again", r.SourcePath)
		}
	}

	// THE JOB ROW FIRST. A scan takes the original for new work from the moment it is back at its
	// path, and the gates that passed the encode the operator just rejected would pass it again.
	// The daemon that scans is another process than the one a restore runs in, so no lock of this
	// one can close that stretch; a row that is there before the file is does. Without that row
	// the restore would not last, so where it cannot be written nothing is moved.
	key := probe.AttributesOf(kept).String()
	if err := u.Store.RecordRestored(ctx, r.SourcePath, key); err != nil {
		return res, fmt.Errorf("the ledger could not record the restore, so the next scan would encode the original again - "+
			"nothing was moved, restore it again once the ledger can be written: %w", err)
	}

	// The restore itself. os.Rename is atomic and same-filesystem (the retention area
	// is a directory inside the original's own), so a reader sees either the encode or
	// the original and never nothing. For an in-place swap this single call also
	// unlinks the encode; for a container-changing one the original lands first and
	// the encode is removed after, so the failure mode is a duplicate and never a
	// loss.
	//
	// It takes the place of the encode alone, and that is looked at once more: the ledger
	// writes above can take their time. Anywhere else the name has to be free.
	move := moveToFreeName
	if r.SourcePath == r.SwappedPath && swappedInPlace(r) {
		move = os.Rename
	}
	if u.renameFn != nil {
		move = u.renameFn
	}
	if err := move(r.RetainedPath, r.SourcePath); err != nil {
		// The row is taken back only where the original is seen to be where it was, and not at its
		// own path too: a network client can go on showing a name for a moment after it is gone. A
		// rename there can take effect and still report an error, and a path that cannot be read
		// says nothing: the row then stays, since without it a restored file is encoded again.
		// What the row replaced is not put back. It spoke of a file that is not at that path, so
		// no scan would have met it, and a copy put there later is judged like any new file.
		if fi, serr := os.Lstat(r.RetainedPath); serr == nil && probe.AttributesOf(fi).String() == key &&
			probe.Fingerprint(r.SourcePath) != key {
			if derr := u.Store.ClearSkip(ctx, r.SourcePath, key, SkipRestoredOriginal); derr != nil {
				u.Log.Warn("a restore failed, and the row that says it happened could not be removed",
					"path", r.SourcePath, "fingerprint", key, "err", derr)
			}
		}
		return res, fmt.Errorf("restore %s: %w", r.SourcePath, err)
	}
	dir := filepath.Dir(r.SourcePath)
	if err := fsyncPath(dir); err != nil {
		u.Log.Warn("restored the original but could not fsync its directory (durability across a power loss is not guaranteed)",
			"path", r.SourcePath, "err", err)
	}
	pruneUndoDir(undoDirFor(dir))

	if r.SourcePath != r.SwappedPath && !nothingAt(r.SwappedPath) { // lost before the restore, which is why there was one
		if !swappedInPlace(r) {
			u.Log.Warn("restored the original, and left what is at the path of the encode it replaced: it is not the file holdfast swapped in",
				"path", r.SwappedPath)
		} else if err := os.Remove(r.SwappedPath); err != nil {
			u.Log.Warn("restored the original but could not remove the encode it replaced (a duplicate, never a loss)",
				"path", r.SwappedPath, "err", err)
		} else {
			res.Removed = r.SwappedPath
			if err := fsyncPath(dir); err != nil {
				u.Log.Warn("could not fsync the directory after removing the encode", "path", r.SwappedPath, "err", err)
			}
		}
	}

	res.RestoredAt = u.clock().Unix()
	if err := u.Store.MarkRestored(ctx, r.SourcePath, res.RestoredAt); err != nil {
		// The bytes are already back, which is the operator's actual goal; the ledger
		// is behind. Say so loudly rather than reporting a failure that would send
		// them looking for a file that is already restored.
		u.Log.Warn("restored the original but could not record the restore in the ledger",
			"path", r.SourcePath, "err", err)
	}
	if err := u.Store.Delete(ctx, r.SwappedPath, r.SwappedFingerprint); err != nil {
		u.Log.Warn("could not prune the done row of the encode a restore removed", "path", r.SwappedPath, "err", err)
	}
	u.Log.Info("undo window: restored the original",
		"path", r.SourcePath, "from", r.RetainedPath, "bytes", r.SourceBytes)
	return res, nil
}
