package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/logging"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// `holdfast restore --unrecorded` - the originals in the retention areas that no live record
// names (docs/undo.md#originals-with-no-record).
//
// It is part of `restore` because it is the other half of what `restore` does: that works on what
// the ledger knows is held, this on what is held and the ledger does not know. With no path it
// reports and changes nothing. With one it puts that original back, through the code that
// `restore` uses. It removes none: what the report knows of each is there to decide that by.
//
// It reads through store.OpenReadOnly and not the snapshot `plan` uses: a snapshot does not see
// what a running daemon wrote last, and an original it has just recorded would look unrecorded.

// unrecordedNow is the clock, which a test moves: nothing can set an inode's change time.
var unrecordedNow = time.Now

// restoreUnrecorded reports the originals no record names, or puts the one at path back.
func restoreUnrecorded(cfg *config.Config, path string, stdout, stderr io.Writer) int {
	// The same walk a scan is bounded by, so the same links are followed and the same folders left
	// out. Without the scratch directories: they are not library, and checking one writes to it.
	check := startupCheckOf(cfg, classifyScope{})
	check.ScratchDirs = nil
	walk := startup.Run(check)

	dbPath := filepath.Join(stateDirPath(cfg), "jobs.db")
	found, err := engine.FindUnrecorded(context.Background(), walk, func(ctx context.Context, stems []string) (store.UndoEvidence, error) {
		if _, err := os.Stat(dbPath); err != nil {
			return store.UndoEvidence{}, err
		}
		st, err := store.OpenReadOnly(dbPath)
		if err != nil {
			return store.UndoEvidence{}, err
		}
		ev, err := st.UndoEvidence(ctx, stems)
		return ev, errors.Join(err, st.Close())
	}, unrecordedNow())
	if err != nil {
		fmt.Fprintf(stderr, "holdfast: the ledger %q could not be read: %v\n", dbPath, err)
	}
	if path != "" {
		if err != nil {
			return exitError
		}
		return restoreFound(cfg, found, absoluteLedgerPath(path), dbPath, stdout, stderr)
	}
	unread, leftOut := notLookedIn(walk)
	if len(unread) > 0 {
		fmt.Fprintf(stdout, "this list is not complete: %d folder(s) could not be read, and an original there is not in it:\n", len(unread))
		writePlaces(stdout, unread)
		fmt.Fprintln(stdout)
	}
	for _, root := range walk.EmptyRoots {
		fmt.Fprintf(stdout, "the library root %s holds no media file. If its storage is not mounted, mount it and run this again.\n\n", shown(root))
	}
	if len(found) == 0 {
		looked := 0
		for _, dir := range walk.Coverage {
			if engine.IsRetentionDir(dir) {
				looked++
			}
		}
		fmt.Fprintf(stdout, "no original without an undo record in the %d %s folder(s) it looked in.\n", looked, engine.UndoDirName)
	}
	writeUnrecorded(stdout, found, dbPath)
	if len(leftOut) > 0 {
		fmt.Fprintf(stdout, "\nit did not look in %d folder(s) that a scan leaves out too:\n", len(leftOut))
		writePlaces(stdout, leftOut[:min(len(leftOut), leftOutShown)])
		if more := len(leftOut) - leftOutShown; more > 0 {
			fmt.Fprintf(stdout, "  and %d more\n", more)
		}
	}
	if err != nil || len(unread) > 0 || slices.ContainsFunc(found, unreadable) {
		return exitError
	}
	return exitOK
}

// unreadable reports whether the original itself could not be looked at.
func unreadable(u engine.UnrecordedOriginal) bool { return u.Modified.IsZero() }

// restoreFound puts back the one of found that path names: by its own path, by the path it came
// from, or by that of the file holdfast made from it.
func restoreFound(cfg *config.Config, found []engine.UnrecordedOriginal, path, dbPath string, stdout, stderr io.Writer) int {
	found = slices.DeleteFunc(found, func(u engine.UnrecordedOriginal) bool {
		return path != u.Path && path != u.From && path != u.Output
	})
	switch len(found) {
	case 0:
		fmt.Fprintf(stderr, "holdfast: cannot restore %s: no original without an undo record was found for that path. "+
			"The same command without a path lists those it found, and the folders it did not look in\n", path)
		return exitError
	case 1:
	default:
		fmt.Fprintf(stderr, "holdfast: cannot restore %s: %d originals came from there. Name the one you mean by its own path:\n", path, len(found))
		for _, u := range found {
			fmt.Fprintf(stderr, "  %s\n", shown(u.Path))
		}
		return exitError
	}
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "holdfast: opening job store: %v\n", err)
		return exitError
	}
	defer func() { _ = st.Close() }()
	res, err := engine.NewUndoWindow(*cfg, st, logging.New(cfg.LogLevel)).RestoreUnrecorded(context.Background(), found[0])
	return reportRestore(path, res, err, stdout, stderr)
}

// writeUnrecorded prints the certain ones first, and then the others.
func writeUnrecorded(w io.Writer, found []engine.UnrecordedOriginal, dbPath string) {
	var sure, unsure []engine.UnrecordedOriginal
	var replaced int
	var held int64
	for _, u := range found {
		if u.Unsure != "" {
			unsure = append(unsure, u)
			continue
		}
		sure = append(sure, u)
		if u.At == engine.AtOutput && u.Links < 2 {
			replaced++
			held += u.Bytes
		}
	}
	if len(sure) > 0 {
		fmt.Fprintf(w, "%d original(s) with no undo record in %s, so nothing releases them:\n", len(sure), dbPath)
		for _, u := range sure {
			writeFound(w, u)
		}
		if replaced > 0 {
			fmt.Fprintf(w, "\nthe file holdfast made is in place of %d of them, which hold %d byte(s).\n", replaced, held)
		}
		fmt.Fprintln(w, "\nput one back with: holdfast restore --config <file> --unrecorded <path>")
		fmt.Fprintln(w, "holdfast removes none of them. Delete one by hand only once you have seen that the film plays without it.")
	}
	if len(unsure) > 0 {
		if len(sure) > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%d file(s) with no undo record that holdfast cannot tell about. Leave them where they are: "+
			"one may be the only copy, or still in use.\n", len(unsure))
		for _, u := range unsure {
			writeFound(w, u)
			fmt.Fprintf(w, "  cannot tell: %s\n", oneLine(u.Unsure))
		}
	}
}

// shown is a path as a line of the report carries it: as it is, or quoted where it could forge a
// line. A path is absolute, so one that starts with a quote is a quoted one.
func shown(p string) string {
	if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return fmt.Sprintf("%q", p)
	}
	return p
}

// oneLine is text that may quote a path or an error as one line of the report.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

func writeFound(w io.Writer, u engine.UnrecordedOriginal) {
	fmt.Fprintf(w, "\n%s\n", shown(u.Path))
	if !unreadable(u) {
		fmt.Fprintf(w, "  size: %d bytes, last written %s\n", u.Bytes, u.Modified.Format("2006-01-02 15:04"))
	}
	if u.From == "" {
		fmt.Fprintln(w, "  came from: cannot tell")
	} else {
		there := map[engine.AtSource]string{
			engine.AtUnknown: "cannot tell",
			engine.AtNothing: "nothing, so this may be the only copy",
			engine.AtSame:    "this same file. This is only a second name (hard link) for it",
			engine.AtOther:   "another file. The ledger does not say what it is, so this may be the only whole copy",
			engine.AtOutput:  "the file holdfast made from this one",
		}[u.At]
		if u.At == engine.AtOther && u.Unsure == "" { // or the film is moved away for a put-back that is refused
			there += ". To put this back, move that file away first, and keep it"
		}
		if u.At == engine.AtOutput && u.Output != u.From {
			there = "nothing. The file holdfast made from this one is " + shown(u.Output)
		}
		fmt.Fprintf(w, "  came from: %s\n  there now: %s\n", shown(u.From), there)
	}
	if u.Links > 1 && u.At != engine.AtSame {
		fmt.Fprintf(w, "  space: the same data has %d other name(s), and comes back only once they are all gone\n", u.Links-1)
	}
}

// leftOutShown is how many of the folders a scan leaves out are named before they are only counted.
const leftOutShown = 20

type place struct{ path, why string }

func writePlaces(w io.Writer, places []place) {
	for _, p := range places {
		fmt.Fprintf(w, "  %s: %s\n", shown(p.path), oneLine(p.why))
	}
}

// notLookedIn sorts the folders the report knows nothing about, because "none found" is no answer
// for those: unread is what could not be read, and leftOut what the configuration keeps a scan out
// of, folders of originals first.
func notLookedIn(walk startup.Result) (unread, leftOut []place) {
	said := map[string]bool{}
	add := func(to *[]place, path, why string) {
		if !said[path] {
			said[path] = true
			*to = append(*to, place{path, why})
		}
	}
	for _, c := range walk.Causes {
		if c.Row == 2 || c.Row == 3 { // a root that is missing, or cannot be inspected or listed
			add(&unread, c.Path, c.Detail)
		}
	}
	for _, n := range walk.Notices {
		switch n.Kind {
		case startup.NoticeUnreadable, startup.NoticeListingFailed, startup.NoticeUnresolvable:
			// A link that leads nowhere hides no other folder. What it led to is looked at under its own
			// name, or is outside the library.
			if _, err := os.Stat(n.Path); errors.Is(err, os.ErrNotExist) && !engine.IsRetentionDir(n.Path) {
				said[n.Path] = true
			}
			add(&unread, n.Path, n.Detail)
		case startup.NoticeRegionWalked: // under another name, which is in unread itself where it could not be read
			said[n.Path] = true
		}
	}
	for _, originals := range []bool{true, false} {
		for _, n := range walk.Notices {
			if notTraversed[n.Kind] && engine.IsRetentionDir(n.Path) == originals {
				add(&leftOut, n.Path, n.Detail)
			}
		}
	}
	return unread, leftOut
}
