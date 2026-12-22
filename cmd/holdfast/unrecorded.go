package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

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
	var freeable int
	var free int64
	for _, u := range found {
		if u.Unsure != "" {
			unsure = append(unsure, u)
			continue
		}
		sure = append(sure, u)
		if u.At == engine.AtOutput && u.Links < 2 {
			freeable++
			free += u.Bytes
		}
	}
	if len(found) == 0 {
		fmt.Fprintln(w, "every original found in a "+engine.UndoDirName+" folder has a live undo record, or there is none.")
		return
	}
	if len(sure) > 0 {
		fmt.Fprintf(w, "%d original(s) with no undo record in %s. holdfast will not restore or release them.\n", len(sure), dbPath)
		if freeable > 0 {
			fmt.Fprintf(w, "holdfast's own output is in place of %d of them, which hold %d byte(s).\n", freeable, free)
		}
		fmt.Fprintln(w, "If a second holdfast works on this library, the originals it holds look unrecorded here: check "+
			"there first.")
		fmt.Fprintln(w, "Before you use any command below: stop holdfast, run this report again, and act only on what it "+
			"still lists here. The commands are for sh or bash. Copy each one whole, from its ( to its ).")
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

// shown is a path as a line of the report carries it: as it is, or quoted where it could forge a
// line. A path is absolute, so one that starts with a quote is a quoted one.
func shown(p string) string {
	if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return fmt.Sprintf("%q", p)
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
	case u.At == engine.AtSame && u.Twin == "":
		fmt.Fprintln(w, "  space: none, it is only a second name (hard link) of the file in place")
	case u.Twin != "":
		fmt.Fprintf(w, "  space: shared with %s, another name of the same data in this report\n", shown(u.Twin))
	case u.Links > 1:
		fmt.Fprintf(w, "  space: shared, the same data has %d other name(s) elsewhere and stays while one is left\n", u.Links-1)
	}
}

// writeSteps prints how to put one original back or, only where it is certain that the original is
// not needed, how to remove it. Each is one guarded command: it looks before it acts, stops at the
// first thing that is not as reported, and says so. A silent no-op would be worse than an error
// here, because what follows a put-back that seemed to work is somebody deleting the original.
// Where no command can be given to put it back, none is given to remove it.
func writeSteps(w io.Writer, u engine.UnrecordedOriginal) {
	why := "Nothing is at the path it came from, so this may be the only copy."
	switch {
	case u.Twin != "":
		why = "This and " + shown(u.Twin) + " are two names of the same data, and removing both could remove the original."
	case u.At == engine.AtOther:
		why = "The ledger does not say what the file now at that path is: a job there was interrupted, or the file was " +
			"replaced since. It may be cut short or somebody else's, so this may be the only whole copy."
	case u.At == engine.AtOutput || u.At == engine.AtSame:
		why = "" // where no command can be given: said below
	}
	if u.At == engine.AtSame {
		fmt.Fprintln(w, "  To put it back: nothing to do, the original is in place.")
		cmd := removeSecondName(u)
		unfit := unfitToPaste(u, cmd)
		if u.Twin == "" && unfit == "" {
			fmt.Fprintln(w, "  To remove the second name (it checks that the file in place is still the same one):")
			writeCommand(w, cmd)
			return
		}
		why = cmp.Or(why, "No command can be given, "+unfit+".")
	} else {
		now, aside := occupant(u), ""
		if now != "" {
			aside = freeName(now + ".replaced")
		}
		cmd := putBack(u, aside)
		if unfit := unfitToPaste(u, cmd); unfit == "" {
			fmt.Fprintln(w, "  To put it back (the next scan may encode it again, unless exclude_paths covers it):")
			writeCommand(w, cmd)
			if u.At == engine.AtOutput && u.Twin == "" {
				fmt.Fprintf(w, "  To remove it for good INSTEAD, once you have checked that %s plays as it should "+
					"(it asks first, answer y):\n", shown(u.Output))
				writeCommand(w, removeOriginal(u, aside))
				return
			}
		} else {
			fmt.Fprintln(w, "  To put it back: no command can be given, "+unfit+". "+
				"By other means, and without overwriting anything:")
			why = cmp.Or(why, "No command can be given to put it back, so none is given to remove it.")
			if now != "" {
				fmt.Fprintf(w, "  - move %s\n    to   %s\n", shown(now), shown(aside))
			}
			fmt.Fprintf(w, "  - move %s\n    to   %s\n", shown(u.Path), shown(u.From))
		}
	}
	fmt.Fprintln(w, "  To remove it: no steps are given. "+why)
}

// freeName is a name nothing is at now: want, or want with a number. The command checks again.
func freeName(want string) string {
	name := want
	for n := 2; n < 1000; n++ {
		if _, err := os.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			break
		}
		name = fmt.Sprintf("%s.%d", want, n)
	}
	return name
}

// The commands. They keep to POSIX sh, and to `mv -n` as every mv has it: one that declines to
// overwrite can still report success, so what it did is looked at and not its status.
//
// They are made to be pasted at a prompt, which can lose a part. BusyBox drops what is past about
// 1,023 bytes of a line, so each path has a line of its own and a longer one is refused. And each
// command is one ( ... ) in which every line opens one { that only the last line closes: without
// any of its lines, or without the end of any, the braces do not match, so the shell has a syntax
// error or waits for more, and runs nothing. No other { is in a line, or its end could be lost
// after that one. A loss inside a line can leave its brace. So each path is given twice and
// compared, each mv has a line of its own, and what is said of them is looked up on another. No && is
// after an mv: it could become an &, and the rest go on beside the mv. No line but a path's has a
// single quote in it, so that a quote lost with a path stays open.

// typedLine is the longest line of a command, in bytes, with its indentation.
const typedLine = 1000

const indent = "    "

// unfitToPaste says why cmd cannot be offered for pasting, "" when it can.
func unfitToPaste(u engine.UnrecordedOriginal, cmd []string) string {
	for _, p := range []string{u.Path, u.From, u.Output} {
		for _, runs := range []string{"$(", "`", "<(", ">("} {
			if strings.Contains(p, runs) {
				return "because a path has " + runs + " in it, which a shell could run if a quote were lost on the way"
			}
		}
	}
	if slices.ContainsFunc(cmd, func(line string) bool { return len(indent+line) > typedLine }) {
		return "because a path is too long for a line that a terminal is sure to take whole"
	}
	return ""
}

func writeCommand(w io.Writer, cmd []string) {
	for _, line := range cmd {
		fmt.Fprintln(w, indent+line)
	}
}

// pathVar is a shell variable of a command that holds a path.
type pathVar struct{ name, path string }

// command is the whole of one: the paths, then the steps in order, each a line that opens a brace,
// and the last thing it does.
func command(paths []pathVar, steps []string, last string) []string {
	cmd := []string{"("}
	for _, p := range paths {
		cmd = append(cmd, p.name+"="+shellWord(p.path)+"; {")
	}
	cmd = append(cmd, steps...)
	for _, line := range slices.Backward(cmd[1:]) {
		last += "; }"
		if strings.HasSuffix(line, "else {") {
			last += "; fi"
		}
	}
	return append(cmd, last+"; )")
}

// inCase is one case of a command.
func inCase(test, act string) string { return "if " + test + "; then " + act + "; else {" }

// refuse says msg on stderr and leaves a failing status.
func refuse(msg string) string { return say(msg) + " >&2; false" }

// say prints msg, in which the shell fills in the variables.
func say(msg string) string { return `printf "%s\n" "` + msg + `"` }

// present is a test that holds when anything is at the path in v, a link that leads nowhere included.
func present(v string) string { return `[ -e "$` + v + `" ] || [ -L "$` + v + `" ]` }

// notPlain is a test that holds unless the path in v is a regular file by its own name.
func notPlain(v string) string { return `[ ! -f "$` + v + `" ] || [ -L "$` + v + `" ]` }

// occupant is the file a put-back moves aside, "" when there is none.
func occupant(u engine.UnrecordedOriginal) string {
	switch u.At {
	case engine.AtOutput:
		return u.Output
	case engine.AtOther:
		return u.From
	}
	return ""
}

// asReported gives the paths a put-back works on, the name of the variable that holds what is
// moved aside ("" for nothing), and a test that holds unless the original is there, what it is
// about to replace is too, nothing is at a path a put-back writes to, and no path was damaged.
func asReported(u engine.UnrecordedOriginal, aside string) (paths []pathVar, now, changed string) {
	var tests []string
	twice := func(name, path string) {
		paths = append(paths, pathVar{name, path}, pathVar{name + "_again", path})
		tests = append(tests, `[ "$`+name+`" != "$`+name+`_again" ]`)
	}
	twice("original", u.Path)
	twice("from", u.From)
	tests = append(tests, notPlain("original"))
	switch occupant(u) {
	case "":
		return paths, "", strings.Join(append(tests, present("from")), " || ")
	case u.From:
		now = "from"
	default:
		now = "now"
		twice("now", u.Output)
		tests = append(tests, present("from"))
	}
	twice("aside", aside)
	return paths, now, strings.Join(append(tests, notPlain(now), present("aside")), " || ")
}

// putBack is the one command that moves what is there aside and the original back. Each move is a
// line, and the claim that it worked is another that looks for itself. What it says after a
// failure is what it finds then: an mv can report an error although it moved the file (a rename
// over NFS), and one between two filesystems copies, and can leave what it had copied.
func putBack(u engine.UnrecordedOriginal, aside string) []string {
	const (
		again = " Keep the original, and run the report again."
		after = "mv reported an error, or a part of this command was lost, but "
	)
	paths, now, changed := asReported(u, aside)
	gone := func(v string) string { return `! [ -e "$` + v + `" ] && ! [ -L "$` + v + `" ]` }
	steps := []string{inCase(changed, refuse("NOTHING WAS PUT BACK: what is on disk is not what was reported, "+
		"or a part of a path was lost."+again))}

	if now == "" {
		steps = append(steps,
			`step=2; if mv -n -- "$original" "$from"; then step=3; fi; {`,
			inCase(`[ "$step" = 3 ] && `+gone("original")+` && [ -f "$from" ]`, say("put back: $from")),
			inCase(present("original"), refuse("NOTHING WAS PUT BACK: the original is still at $original. "+
				"If a file is at $from now, it may be an incomplete copy."+again)))
	} else {
		steps = append(steps,
			`step=1; if mv -n -- "$`+now+`" "$aside"; then if `+gone(now)+` && [ -f "$aside" ]; then step=2; fi; fi; {`,
			`if [ "$step" = 2 ] && mv -n -- "$original" "$from"; then step=3; fi; {`,
			inCase(`[ "$step" = 3 ] && `+gone("original")+` && [ -f "$from" ] && [ -f "$aside" ]`,
				say("put back: $from (what was there is now at $aside)")),
			inCase(present(now)+` && [ "$step" = 1 ]`, refuse("NOTHING WAS PUT BACK: $"+now+
				" could not be moved aside. If a file is at $aside now, it may be an incomplete copy."+again)),
			inCase(`[ "$step" = 1 ] && [ -f "$aside" ]`, refuse("NOT EVERYTHING WAS PUT BACK: "+after+"what was at $"+now+
				" is at $aside now. Do not delete it. The original is still at $original."+again)),
			inCase(present("original")+` && [ -f "$aside" ]`, refuse("NOT EVERYTHING WAS PUT BACK: what was there is now at $aside, "+
				"and the original is still at $original. If a file is at $from now, it may be an incomplete copy."+again)))
	}
	steps = append(steps, inCase(gone("original")+` && [ -f "$from" ]`, refuse("NOT CONFIRMED: "+after+
		"the original is no longer at $original, and a file is at $from now. "+
		"Do not delete that file: it may be the only copy of the original. Check that it plays.")))

	look := " The original may be at $from or at $original."
	if now != "" {
		look += " What was at $" + now + " may be there still or at $aside."
	}
	return command(paths, steps, refuse("NOT CONFIRMED that it was put back."+look+
		" Look there, and for new files in the folder you are in, and delete nothing."))
}

// removeOriginal removes an original whose output is in place. It refuses once anything is not as
// reported, which a put-back that stopped half way is, and an output of another size is. It asks
// (-i), so that pasting it together with the put-back removes nothing. The checks and the rm are
// one line, so that no rm can be left without them.
func removeOriginal(u engine.UnrecordedOriginal, aside string) []string {
	paths, now, changed := asReported(u, aside)
	// Not `wc -c`: some read the whole file for it.
	changed += fmt.Sprintf(` || [ -z "$(find "$%s" -size %dc)" ]`, now, u.OutputBytes)
	return command(paths, nil, "if "+changed+"; then "+
		refuse("NOT REMOVED: what is on disk is not what was reported, or its size could not be checked, or a part of a path was lost. Run the report again.")+
		`; else rm -i -- "$original"; fi`)
}

// removeSecondName removes a name only while the source path holds the same file by a name of its
// own: -ef follows links, and a link to the original is not a second copy of anything.
func removeSecondName(u engine.UnrecordedOriginal) []string {
	return command([]pathVar{{"original", u.Path}, {"from", u.From}}, nil,
		"if "+notPlain("from")+" || "+notPlain("original")+` || [ ! "$from" -ef "$original" ]; then `+
			refuse("NOT REMOVED: the file in place is not the same one any more. Run the report again.")+
			`; else rm -- "$original"; fi`)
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
