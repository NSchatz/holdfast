package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// `holdfast restore --unrecorded` - the originals in the retention areas that no live record
// names (docs/undo.md#originals-with-no-record).
//
// It is part of `restore` because it is the other half of what `restore` lists: that is what the
// ledger knows is held, this is what is held and the ledger does not know. It restores and
// removes nothing itself. It prints the commands for that, and only for a file every question
// about was answered.
//
// It reads through store.OpenReadOnly and not the snapshot `plan` uses: a snapshot does not see
// what a running daemon wrote last, and an original it has just recorded would look unrecorded.

// unrecordedNow is the clock, which a test moves: nothing can set an inode's change time.
var unrecordedNow = time.Now

func reportUnrecorded(cfg *config.Config, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The same walk a scan is bounded by, so the same links are followed and the same folders left
	// out. Without the scratch directories: they are not library, and checking one writes to it.
	check := startupCheckOf(cfg, classifyScope{})
	check.ScratchDirs = nil
	walk := startup.Run(check)

	dbPath := filepath.Join(stateDirPath(cfg), "jobs.db")
	found, err := engine.FindUnrecorded(ctx, walk, func(ctx context.Context, stems []string) (store.UndoEvidence, error) {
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
	if ctx.Err() != nil {
		fmt.Fprintln(stderr, "holdfast: interrupted - nothing is reported, and nothing was changed")
		return exitError
	}

	code := exitOK
	if err != nil {
		fmt.Fprintf(stderr, "holdfast: the ledger %q could not be read: %v\n", dbPath, err)
		code = exitError
	}
	writeUnrecorded(stdout, found, dbPath)
	if !writeNotLookedIn(stdout, walk) {
		code = exitError
	}
	return code
}

// writeUnrecorded prints the certain ones first, with the steps, and then the others.
func writeUnrecorded(w io.Writer, found []engine.UnrecordedOriginal, dbPath string) {
	var sure, unsure []engine.UnrecordedOriginal
	var held int64
	for _, u := range found {
		if u.Unsure != "" {
			unsure = append(unsure, u)
			continue
		}
		sure = append(sure, u)
		if u.Links < 2 {
			held += u.Bytes
		}
	}
	if len(found) == 0 {
		fmt.Fprintln(w, "every original found in a "+engine.UndoDirName+" folder has a live undo record, or there is none.")
		return
	}
	if len(sure) > 0 {
		fmt.Fprintf(w, "%d original(s) with no undo record in %s. Removing them would free %d byte(s). "+
			"holdfast will not restore or release them.\n", len(sure), dbPath, held)
		fmt.Fprintln(w, "Before you use any command below: stop holdfast, run this report again, and act only on what it "+
			"still lists here.")
		for _, u := range sure {
			writeFound(w, u)
			writeSteps(w, u)
		}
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

// shown is a path as a line of the report carries it. One that could forge a line is quoted.
func shown(p string) string {
	if q := fmt.Sprintf("%q", p); q != `"`+p+`"` {
		return q
	}
	return p
}

// oneLine is text that may quote an error, and with it a path, as one line of the report.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

func writeFound(w io.Writer, u engine.UnrecordedOriginal) {
	fmt.Fprintf(w, "\n%s\n  size: %d bytes\n", shown(u.Path), u.Bytes)
	if u.From == "" {
		fmt.Fprintln(w, "  came from: cannot tell")
	} else {
		fmt.Fprintf(w, "  came from: %s\n", shown(u.From))
		there := map[engine.AtSource]string{
			engine.AtUnknown: "cannot tell",
			engine.AtNothing: "nothing",
			engine.AtSame:    "this same file, still in place",
			engine.AtOther:   "another file, which this ledger does not show holdfast made from this original",
			engine.AtOutput:  "holdfast's own output, made from this original",
		}[u.At]
		if u.At == engine.AtOutput && u.Output != u.From {
			there = "nothing; holdfast's own output, made from this original, is at " + shown(u.Output)
		}
		fmt.Fprintf(w, "  there now: %s\n", there)
	}
	switch {
	case u.At == engine.AtSame:
		fmt.Fprintln(w, "  space: none, it is only a second name (hard link) of the file in place")
	case u.Links > 1:
		fmt.Fprintf(w, "  space: shared, the same data has %d other name(s) elsewhere and stays while one is left\n", u.Links-1)
	}
}

// writeSteps prints how to put one original back or remove it by hand. Every move refuses to
// overwrite (-n), so a step that no longer fits what is there does nothing.
func writeSteps(w io.Writer, u engine.UnrecordedOriginal) {
	kept, from := shellWord(u.Path), shellWord(u.From)
	if u.At == engine.AtSame {
		fmt.Fprintln(w, "  To put it back: nothing to do, the original is in place.")
		fmt.Fprintln(w, "  To remove the second name (only while it is one):")
		fmt.Fprintf(w, "    [ %s -ef %s ] && rm -- %s\n", from, kept, kept)
		return
	}
	fmt.Fprintln(w, "  To put it back (the next scan may encode it again, unless exclude_paths covers it):")
	switch u.At {
	case engine.AtOutput:
		fmt.Fprintf(w, "    mv -n -- %s %s\n", shellWord(u.Output), shellWord(u.Output+".replaced"))
	case engine.AtOther:
		fmt.Fprintf(w, "    mv -n -- %s %s\n", from, shellWord(u.From+".replaced"))
	}
	fmt.Fprintf(w, "    mv -n -- %s %s\n", kept, from)
	switch u.At {
	case engine.AtOutput:
		fmt.Fprintf(w, "  To remove it for good, once you have checked that %s plays as it should:\n", shown(u.Output))
		fmt.Fprintf(w, "    rm -- %s\n", kept)
	case engine.AtOther:
		fmt.Fprintf(w, "  To remove it for good, once you have checked that %s is the same film and plays to its end "+
			"(holdfast has not):\n", shown(u.From))
		fmt.Fprintf(w, "    rm -- %s\n", kept)
	default:
		fmt.Fprintln(w, "  To remove it: no steps are given. Nothing is at the path it came from, so this may be the only copy.")
	}
}

// shellWord quotes a path for a POSIX shell. Every path given to it is absolute.
func shellWord(p string) string { return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'" }

// notLookedInShown is how many folders the report names before it only counts them.
const notLookedInShown = 20

// writeNotLookedIn says which folders the report knows nothing about, because "none found" is
// not an answer for those. It reports whether every library root could be read.
func writeNotLookedIn(w io.Writer, walk startup.Result) bool {
	type place struct{ path, why string }
	var places []place
	said := map[string]bool{}
	add := func(path, why string) {
		if !said[path] {
			said[path] = true
			places = append(places, place{path, why})
		}
	}
	rootsRead := true
	for _, c := range walk.Causes {
		if c.Row == 2 || c.Row == 3 { // a root that is missing, or cannot be inspected or listed
			rootsRead = false
			add(c.Path, c.Detail)
		}
	}
	for _, n := range walk.Notices {
		switch {
		case n.Kind == startup.NoticeEmptyRoot:
			add(n.Path, "it holds no media file. If its storage is not mounted, mount it and run this again")
		case notTraversed[n.Kind]:
			add(n.Path, n.Detail)
		}
	}
	if len(places) == 0 {
		return rootsRead
	}
	fmt.Fprintf(w, "\nThis report says nothing about originals in %d folder(s):\n", len(places))
	for i, p := range places {
		if i == notLookedInShown {
			fmt.Fprintf(w, "  and %d more\n", len(places)-i)
			break
		}
		fmt.Fprintf(w, "  %s: %s\n", shown(p.path), oneLine(p.why))
	}
	return rootsRead
}
