package engine

// Originals no record names (docs/undo.md#originals-with-no-record).
//
// The undo window writes its record after the swap, so a run that ends in between leaves an
// original in the retention area that nothing lists, restores or releases. FindUnrecorded finds
// them. It only reads: it opens no media file, and changes nothing on disk or in the ledger.
// RestoreUnrecorded puts one back.
//
// What the first says can lead somebody to delete the last copy of a film, so everything here leans
// one way: an original is called unrecorded only when every question below had an answer, and each
// one that did not is given as the reason (UnrecordedOriginal.Unsure).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// UnrecordedSettle is how long an original's inode must have been left alone before it can be
// called unrecorded. Taking the undo link and swapping both change it, so this covers a daemon
// between its swap and its record whose ledger is not the one being read. The ledger's own rows
// cover the one whose ledger it is, however long it takes.
const UnrecordedSettle = time.Hour

// AtSource is what is now at the path an original came from.
type AtSource string

const (
	AtUnknown AtSource = "unknown" // the path is not certain, or could not be read
	AtNothing AtSource = "nothing"
	AtSame    AtSource = "same"   // the original itself: the retained name is only a second one
	AtOutput  AtSource = "output" // what holdfast made from this very original
	AtOther   AtSource = "other"  // a file that is not known to be either
)

// UnrecordedOriginal is one file in a retention area that no live record names.
type UnrecordedOriginal struct {
	Path  string
	Bytes int64
	Links uint64 // how many names the file has, this one included
	// Modified is when the file was last written: it tells two originals of one path apart. Like Bytes
	// and Links it is zero where the file could not be looked at.
	Modified time.Time
	// From is the path it came from, "" where that is not certain.
	From string
	At   AtSource
	// Output is where the file holdfast made from it is, with AtOutput, and OutputFingerprint is
	// what the ledger knows that file by. It is not at From after a swap that changed the container.
	Output            string
	OutputFingerprint string
	// Unsure is why it cannot be told whether anything still needs this file, "" when it can.
	// With it set nothing here licenses moving or removing the file.
	Unsure string
}

// UndoLedger reads the ledger's side, for the stems of the paths the originals came from.
type UndoLedger func(ctx context.Context, stems []string) (store.UndoEvidence, error)

// FindUnrecorded reports the files in the retention areas a startup walk covered that no live
// record names, in walk order. The ledger is read AFTER the walk listed them, and each file is
// looked at again after that: an original recorded, released or restored meanwhile is left out.
//
// The error is the ledger's. The files are reported all the same, every one of them Unsure.
func FindUnrecorded(ctx context.Context, walk startup.Result, ledger UndoLedger, now time.Time) ([]UnrecordedOriginal, error) {
	mounts := map[string]bool{}
	for _, m := range walk.Mounts {
		mounts[filepath.Clean(m)] = true
	}
	var paths, stems []string
	for _, dir := range walk.Coverage {
		if !IsRetentionDir(dir) {
			continue
		}
		for _, ent := range walk.Entries[dir] {
			p := filepath.Join(dir, ent.Name)
			paths = append(paths, p)
			if from, _, ok := originOf(p); ok {
				stems = append(stems, stemOf(from))
			}
		}
	}
	if len(paths) == 0 {
		// Nothing to ask the ledger about, and an install that never ran has none.
		return nil, nil
	}
	slices.Sort(stems)
	ev, err := ledger(ctx, slices.Compact(stems))

	live := map[string]bool{}
	for _, r := range ev.Retained {
		if r.RestoredAt == nil {
			live[filepath.Clean(r.RetainedPath)] = true
		}
	}
	jobs := map[string][]store.UndoJob{}
	for _, j := range ev.Jobs {
		jobs[stemOf(j.Path)] = append(jobs[stemOf(j.Path)], j)
	}

	var out []UnrecordedOriginal
	for _, p := range paths {
		if live[p] || slices.ContainsFunc(ev.Retained, func(r store.Retained) bool { return r.RestoredAt == nil && sameEntry(r.RetainedPath, p) }) {
			continue // by this name, or by another one of its folder
		}
		fi, statErr := os.Lstat(p)
		if notThere(statErr) {
			continue
		}
		u := UnrecordedOriginal{Path: p, At: AtUnknown}
		if statErr != nil {
			u.Unsure = "it could not be read: " + statErr.Error()
			out = append(out, u)
			continue
		}
		u.Bytes, u.Links, u.Modified = fi.Size(), probe.NLinkOf(fi), fi.ModTime()
		why := u.identify(fi, mounts[filepath.Dir(p)])
		var rows []store.UndoJob
		if u.From != "" {
			rows = jobs[stemOf(u.From)]
			if w := u.look(fi, rows); why == "" {
				why = w
			}
		}
		if err != nil {
			why = "the ledger could not be read, so a record may name it"
		}
		if why == "" {
			why = u.claimed(fi, ev, rows)
		}
		if why == "" {
			why = unsettled(fi, now)
		}
		u.Unsure = why
		out = append(out, u)
	}
	return out, err
}

// retainedFingerprint is a fingerprint as a retained name spells it: probe.Attributes with its
// colon replaced (legacyRetainedPathFor).
var retainedFingerprint = regexp.MustCompile(`^[0-9]+--?[0-9]+$`)

// originOf reads a retained name back into the path the original was taken from and its
// fingerprint, as the name spells it. ok is false unless the name is one holdfast gives, of
// either generation, and can have come from one path only.
func originOf(p string) (from, fingerprint string, ok bool) {
	name := strings.TrimSuffix(filepath.Base(p), UndoSuffix)
	at := strings.LastIndex(name, "."+UndoMarker)
	if at < 0 {
		return "", "", false
	}
	ext := name[at+len("."+UndoMarker):]
	dot := strings.LastIndex(name[:at], ".")
	// No extension is no answer: a scan offers no source without one, and the suffix may then
	// have been the source's own extension, under the name an earlier build gave.
	if ext == "" || dot <= 0 {
		return "", "", false
	}
	fingerprint = name[dot+1 : at]
	from = filepath.Join(filepath.Dir(filepath.Dir(p)), name[:dot]+ext)
	// The name must be the very one holdfast would build from that path.
	ok = retainedFingerprint.MatchString(fingerprint) &&
		(p == retainedPathFor(from, fingerprint) || p == legacyRetainedPathFor(from, fingerprint))
	if !ok {
		return "", "", false
	}
	return from, fingerprint, true
}

// spelled is a fingerprint as a retained name spells it.
func spelled(fingerprint string) string { return strings.ReplaceAll(fingerprint, ":", "-") }

func stemOf(p string) string { return strings.TrimSuffix(p, filepath.Ext(p)) }

// identify establishes which path the file came from, and says why where it cannot.
func (u *UnrecordedOriginal) identify(fi os.FileInfo, mounted bool) (why string) {
	if !fi.Mode().IsRegular() {
		return "it is not a regular file, and holdfast keeps nothing else there"
	}
	area := filepath.Dir(u.Path)
	if ai, err := os.Lstat(area); err != nil {
		return "its folder could not be read: " + err.Error()
	} else if !ai.IsDir() || mounted {
		return "its " + UndoDirName + " folder is a link or a mount, so the folder it came from is not certain"
	}
	from, fingerprint, ok := originOf(u.Path)
	if !ok {
		return "its name is not one holdfast gives, so the path it came from is not certain"
	}
	if spelled(probe.AttributesOf(fi).String()) != fingerprint {
		return "its size or modification time is not the one in its name, so it is not the file holdfast kept, or it was changed"
	}
	u.From = from
	return ""
}

// look establishes what is at the path the original came from.
func (u *UnrecordedOriginal) look(fi os.FileInfo, rows []store.UndoJob) (why string) {
	at, err := os.Lstat(u.From)
	switch {
	case notThere(err):
		u.At = AtNothing
		for _, j := range rows {
			if j.Path != u.From {
				u.lookForOutput(j)
			}
		}
		return ""
	case err != nil:
		return "what is at the path it came from could not be read: " + err.Error()
	case !at.Mode().IsRegular():
		return "what is at the path it came from is a link, a folder or a special file"
	case os.SameFile(at, fi):
		if u.Links < 2 {
			return "the path it came from leads to this very file, which has only one name"
		}
		u.At = AtSame
		return ""
	}
	u.At = AtOther
	for _, j := range rows {
		if j.Path == u.From {
			u.lookForOutput(j)
		}
	}
	return ""
}

// lookForOutput notes the output of j, when j is a finished swap of a source of this original's
// size and its output is still at its path as the swap left it.
func (u *UnrecordedOriginal) lookForOutput(j store.UndoJob) {
	if !u.swappedHere(j) {
		return
	}
	at, err := os.Lstat(j.Path)
	if err == nil && at.Mode().IsRegular() && probe.AttributesOf(at).String() == j.Fingerprint {
		u.At, u.Output, u.OutputFingerprint = AtOutput, j.Path, j.Fingerprint
	}
}

// swappedHere reports whether j is a finished swap of a source of this original's size.
func (u *UnrecordedOriginal) swappedHere(j store.UndoJob) bool {
	return j.Status == store.Done && j.SourceBytes != nil && *j.SourceBytes == u.Bytes
}

// claimed says what in the ledger speaks for the file although no live record names it, or why
// the ledger cannot answer for it at all. "" is the ledger's word that nothing does.
func (u *UnrecordedOriginal) claimed(fi os.FileInfo, ev store.UndoEvidence, rows []store.UndoJob) (why string) {
	for _, r := range ev.Retained {
		if filepath.Clean(r.RetainedPath) == u.Path {
			// Only a restored one: a live one was left out before this.
			return "the ledger says this original was restored, and yet it is here"
		}
		if r.RestoredAt != nil || filepath.Base(r.RetainedPath) != filepath.Base(u.Path) {
			continue
		}
		// The name carries size and time, so a live record with the same one is about this file
		// unless its own is there too. Its folder may have moved, or be reached another way.
		if at, err := os.Stat(r.RetainedPath); err != nil || os.SameFile(at, fi) {
			return "a live record names a file with this very name at " + r.RetainedPath +
				": the folder may have moved (see `holdfast reroot`), or be reached by another path"
		}
	}
	for _, r := range ev.Retained {
		if r.RestoredAt != nil {
			continue
		}
		// Moving anything at either path would break the restore that record promises.
		for _, p := range []string{r.SourcePath, r.SwappedPath} {
			if sameEntry(p, u.From) || sameEntry(p, u.Output) {
				return "a live record holds another original for " + p + ", at " + r.RetainedPath +
					". Ask again once that one is restored or released"
			}
		}
	}
	key := probe.AttributesOf(fi).String()
	settled := ""
	for _, s := range ev.Unclear {
		if s.SourcePath != u.From || s.SourceFingerprint != key {
			continue
		}
		if s.Resolution == "" {
			return unclearSwap(s.SourcePath)
		}
		settled = "a swap of it had no clear outcome and was settled with `holdfast resolve` as " + string(s.Resolution) +
			", which does not say whether this original is still needed"
	}
	known, failed := false, false
	for _, j := range rows {
		switch j.Status {
		case store.Probing, store.Encoding, store.Verifying:
			return "the ledger shows a job at work on " + j.Path + ", which may be about to record it. " +
				"If holdfast was stopped or killed, start it, let one scan finish and ask again"
		case store.Indeterminate:
			return unclearSwap(j.Path)
		}
		// Which rows show that THIS ledger is the one the original was swapped under. Another
		// install's, or a new one, can hold rows for the same path; it has no swap of a file this
		// size, and no interrupted job on this very file.
		thisFile := j.Path == u.From && j.Fingerprint == key
		failed = failed || thisFile && j.Status == store.Failed
		known = known || u.swappedHere(j) ||
			thisFile && (u.At == AtSame || j.Status == store.Pending || j.Status == store.AppliedDespiteError ||
				j.Reason == SkipRestoredOriginal) // the row RestoreUnrecorded writes first, and here it got no further
	}
	switch {
	case known:
		return ""
	case settled != "":
		return settled
	case failed:
		return "the last job on this very file failed, and the ledger shows no swap of it. Another program may have " +
			"replaced or removed the file just before the swap, and then this may be the last copy of it"
	default:
		return "this ledger has no trace of the job that kept it, so it may belong to another ledger, " +
			"such as an earlier state_dir or a second holdfast, or its folder had another path then"
	}
}

func unclearSwap(path string) string {
	return "the outcome of a swap of " + path + " is not known yet: settle that first with `holdfast resolve`"
}

// unsettled says why the file may still be in the middle of a swap, going by its inode alone.
func unsettled(fi os.FileInfo, now time.Time) (why string) {
	at, ok := inodeChanged(fi)
	if !ok {
		return "when it was put there could not be read"
	}
	if now.Sub(at) < UnrecordedSettle {
		return fmt.Sprintf("it was put there or changed less than %s ago, so a swap may still be under way", UnrecordedSettle)
	}
	return ""
}

// ErrCannotTell means it is not certain that nothing else needs the original (Unsure).
var ErrCannotTell = errors.New("holdfast cannot tell whether that original is still needed where it is")

// RestoreUnrecorded puts back an original FindUnrecorded has just found, through the code Restore
// uses for one that has a record: in one rename, with the row that keeps the next scan from encoding
// it again. It overwrites no file but the one holdfast made from that very original.
//
// No record vouches for the original, so whatever the report could not settle is a refusal here.
// Every refusal comes before anything is moved or written.
func (u *UndoWindow) RestoreUnrecorded(ctx context.Context, o UnrecordedOriginal) (RestoreResult, error) {
	switch {
	case o.Unsure != "":
		return RestoreResult{}, fmt.Errorf("%w: %s", ErrCannotTell, o.Unsure)
	case o.At == AtSame:
		return RestoreResult{}, fmt.Errorf("%w: %s is that very original, and nothing needs to be put back", ErrOriginalPathOccupied, o.From)
	case o.At != AtNothing && o.At != AtOutput:
		return RestoreResult{}, fmt.Errorf("%w: %s. Nothing shows that holdfast made that file from this original, so it is not "+
			"overwritten: move it out of the way and restore again", ErrOriginalPathOccupied, o.From)
	}
	kept, err := os.Lstat(o.Path)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("%w: %w", ErrRetentionUnreadable, err)
	}
	// Still the file that was found: one cut short since must not go over a good encode.
	if why := o.identify(kept, false); why != "" {
		return RestoreResult{}, fmt.Errorf("%w: %s", ErrCannotTell, why)
	}
	return u.putBack(ctx, store.Retained{
		SourcePath: o.From, SwappedPath: o.Output, SwappedFingerprint: o.OutputFingerprint,
		RetainedPath: o.Path, SourceBytes: o.Bytes,
	}, kept, false)
}
