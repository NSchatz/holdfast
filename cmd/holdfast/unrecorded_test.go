package main

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/store"
)

// strandedOriginal is a library after a real swap whose undo record is then lost, seen two hours
// later, with the ledger still open as a running daemon has it.
func strandedOriginal(t *testing.T) (cfgPath, lib, state, src string, r store.Retained, st *store.SQLite) {
	t.Helper()
	cfgPath, lib, state, src = undoLibrary(t, 24, "")
	if code, _, errOut := cli(t, "run", "--config", cfgPath); code != 0 {
		t.Fatalf("run exited %d: %s", code, errOut)
	}
	st = openStore(t, state)
	r = onlyRetention(t, st)
	db, err := sql.Open("sqlite", filepath.Join(state, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`DELETE FROM retained_originals`); err != nil {
		t.Fatal(err)
	}
	unrecordedNow = func() time.Time { return time.Now().Add(2 * engine.UnrecordedSettle) }
	t.Cleanup(func() { unrecordedNow = time.Now })
	return cfgPath, lib, state, src, r, st
}

// steps are the commands a report prints, in order, with their indentation as they are copied.
func steps(out string) []string {
	return regexp.MustCompile(`(?ms)^    \($.*?\)$`).FindAllString(out, -1)
}

// shell runs what was printed with stdin as its input, and returns what it said.
func shell(t *testing.T, cmds, stdin string, env ...string) (ok bool, out string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", cmds)
	cmd.Stdin, cmd.Env = strings.NewReader(stdin), append(os.Environ(), env...)
	b, err := cmd.CombinedOutput()
	return err == nil, string(b)
}

func TestRestoreUnrecorded_ReportsAStrandedOriginalWithStepsThatWork(t *testing.T) {
	cfgPath, lib, _, src, r, st := strandedOriginal(t)
	original, before := sha256File(t, r.RetainedPath), treeHashes(t, lib)

	code, out, errOut := cli(t, "restore", "--config", cfgPath, "--unrecorded")
	if code != 0 {
		t.Fatalf("exited %d: %s", code, errOut)
	}
	assertTreeUnchanged(t, lib, before)
	if rows, err := st.ListRetained(context.Background()); err != nil || len(rows) != 0 {
		t.Errorf("the report wrote a record: %+v, %v", rows, err)
	}
	size := "which hold " + strconv.FormatInt(r.SourceBytes, 10) + " byte(s)"
	for _, want := range []string{r.RetainedPath, "came from: " + src, "holdfast's own output", "stop holdfast", "second holdfast", size} {
		if !strings.Contains(out, want) {
			t.Errorf("the report does not say %q:\n%s", want, out)
		}
	}
	cmds := steps(out)
	if len(cmds) != 2 {
		t.Fatalf("got steps %q, want one to put it back and one to remove it", cmds)
	}
	if ok, said := shell(t, cmds[0], ""); !ok || !strings.Contains(said, "put back: "+src) || sha256File(t, src) != original {
		t.Errorf("the step did not put the original back: %s", said)
	}
}

func TestRestoreUnrecorded_PrintsNoStepsForWhatItCannotTell(t *testing.T) {
	cfgPath, _, state, _, r, st := strandedOriginal(t)
	unrecordedNow = time.Now
	check := func(name, says string, wantCode int) {
		t.Helper()
		code, out, _ := cli(t, "restore", "--config", cfgPath, "--unrecorded")
		if code != wantCode || !strings.Contains(out, "cannot tell: ") || !strings.Contains(out, says) || !strings.Contains(out, r.RetainedPath) {
			t.Errorf("%s: exited %d, want %d and %q:\n%s", name, code, wantCode, says, out)
		}
		if got := steps(out); len(got) != 0 || strings.Contains(out, "rm ") {
			t.Errorf("%s: it prints steps %q", name, got)
		}
	}
	check("a swap a moment ago", "less than", 0)

	_ = st.Close()
	unrecordedNow = func() time.Time { return time.Now().Add(2 * engine.UnrecordedSettle) }
	if err := os.Rename(state, state+".away"); err != nil {
		t.Fatal(err)
	}
	check("no ledger", "the ledger could not be read", 1)
	if fileExists(filepath.Join(state, "jobs.db")) {
		t.Error("the report created a ledger")
	}
}

// stepsFixture is one original and what is at the path it came from, under names a shell would
// trip over, as the report describes them.
type stepsFixture struct {
	t    *testing.T
	u    engine.UnrecordedOriginal
	cmds []string
	text string
}

func (f *stepsFixture) write(p, body string) {
	f.t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *stepsFixture) want(p, body string) {
	f.t.Helper()
	if b, err := os.ReadFile(p); err != nil || string(b) != body {
		f.t.Errorf("%s holds %q (%v), want %q", p, b, err, body)
	}
}

// report renders the steps for the fixture as it is now.
func (f *stepsFixture) report() {
	var b strings.Builder
	writeSteps(&b, f.u)
	f.text = b.String()
	f.cmds = steps(f.text)
}

func newStepsFixture(t *testing.T, at engine.AtSource, container bool) *stepsFixture {
	t.Helper()
	return newStepsFixtureIn(t, `it's "$HOME" & %s \n; touch x`, at, container)
}

func newStepsFixtureIn(t *testing.T, folder string, at engine.AtSource, container bool) *stepsFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), folder)
	area := filepath.Join(dir, engine.UndoDirName)
	if err := os.MkdirAll(area, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &stepsFixture{t: t, u: engine.UnrecordedOriginal{At: at, Links: 1,
		Path: filepath.Join(area, "-it's kept"), From: filepath.Join(dir, "it's a film; (2001).avi")}}
	f.write(f.u.Path, "original")
	switch at {
	case engine.AtOutput:
		f.u.Output = f.u.From
		if container {
			f.u.Output = strings.TrimSuffix(f.u.From, ".avi") + ".mkv"
		}
		f.write(f.u.Output, "encode")
		f.u.OutputBytes = int64(len("encode"))
	case engine.AtOther:
		f.write(f.u.From, "encode")
	case engine.AtSame:
		f.u.Links = 2
		if err := os.Link(f.u.Path, f.u.From); err != nil {
			t.Fatal(err)
		}
	}
	f.report()
	return f
}

// stepShapes is every state in which there is something to put back.
var stepShapes = map[string]struct {
	at        engine.AtSource
	container bool
}{
	"nothing":                   {engine.AtNothing, false},
	"another file":              {engine.AtOther, false},
	"output":                    {engine.AtOutput, false},
	"output, another container": {engine.AtOutput, true},
}

func TestRestoreUnrecordedSteps_PutTheOriginalBack(t *testing.T) {
	for name, tc := range stepShapes {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, tc.at, tc.container)
			now := occupant(f.u)
			if ok, said := shell(t, f.cmds[0], ""); !ok || !strings.Contains(said, "put back: "+f.u.From) {
				t.Errorf("it failed: %s", said)
			}
			f.want(f.u.From, "original")
			if now != "" {
				f.want(now+".replaced", "encode")
			}
			if fileExists(f.u.Path) {
				t.Error("the original is still in the folder")
			}
		})
	}
}

// Whatever is in the way, the original survives every line of the report pasted at once, and the
// put-back says that it did not happen.
func TestRestoreUnrecordedSteps_AnObstacleNeverCostsTheOriginal(t *testing.T) {
	obstacles := map[string]func(p string) error{
		"file":          func(p string) error { return os.WriteFile(p, []byte("in the way"), 0o600) },
		"folder":        func(p string) error { return os.Mkdir(p, 0o700) },
		"dangling link": func(p string) error { return os.Symlink("nowhere", p) },
	}
	for shape, tc := range stepShapes {
		for kind, put := range obstacles {
			for _, where := range []string{"aside", "source"} {
				f := newStepsFixture(t, tc.at, tc.container)
				now, at := occupant(f.u), f.u.From
				if where == "aside" {
					at = now + ".replaced"
				}
				if (where == "aside" && now == "") || (where == "source" && now == f.u.From) {
					continue // this shape writes to no such path
				}
				t.Run(shape+"/"+kind+" at the "+where, func(t *testing.T) {
					if err := put(at); err != nil {
						t.Fatal(err)
					}
					ok, said := shell(t, f.cmds[0], "")
					if ok || !strings.Contains(said, "NOTHING WAS PUT BACK") {
						t.Errorf("it does not say that it failed: %v, %s", ok, said)
					}
					_, _ = shell(t, strings.Join(f.cmds, "\n"), "y\ny\n")
					f.want(f.u.Path, "original")
					if now != "" {
						f.want(now, "encode")
					}
				})
			}
		}
	}
}

// A name already taken when the report is made is not offered.
func TestRestoreUnrecordedSteps_UseAFreeName(t *testing.T) {
	f := newStepsFixture(t, engine.AtOther, false)
	f.write(f.u.From+".replaced", "earlier")
	if err := os.Symlink("nowhere", f.u.From+".replaced.2"); err != nil {
		t.Fatal(err)
	}
	f.report()
	if ok, said := shell(t, f.cmds[0], ""); !ok {
		t.Errorf("it failed: %s", said)
	}
	f.want(f.u.From, "original")
	f.want(f.u.From+".replaced", "earlier")
	f.want(f.u.From+".replaced.3", "encode")
}

// An mv may decline and still report success, or fail on the second of the two moves.
func TestRestoreUnrecordedSteps_TrustWhatHappenedAndNotWhatMvReports(t *testing.T) {
	realMv, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ mv, says string }{
		"it declines":            {"exit 0", "NOTHING WAS PUT BACK"},
		"it fails":               {"exit 1", "NOTHING WAS PUT BACK"},
		"it declines the second": {`case "$4" in *.replaced) exec ` + realMv + ` "$@";; esac; exit 0`, "NOT EVERYTHING WAS PUT BACK"},
		"the disk fills up during the second": {`case "$4" in *.replaced) exec ` + realMv + ` "$@";; esac; printf par >"$4"; exit 1`,
			"NOT EVERYTHING WAS PUT BACK"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, engine.AtOutput, false)
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "mv"), []byte("#!/bin/sh\n"+tc.mv+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			path := "PATH=" + bin + ":" + os.Getenv("PATH")
			if ok, said := shell(t, f.cmds[0], "", path); ok || !strings.Contains(said, tc.says) {
				t.Errorf("got %v, %s; want it to say %s", ok, said, tc.says)
			} else if strings.HasPrefix(tc.says, "NOT EV") && !strings.Contains(said, "at "+f.u.From+" now, it may be an incomplete copy") {
				t.Errorf("it does not say what a failed copy leaves: %s", said)
			}
			if _, said := shell(t, f.cmds[1], "y\n", path); strings.HasPrefix(tc.says, "NOT EV") && !strings.Contains(said, "NOT REMOVED") {
				t.Errorf("the removal goes ahead after half a put-back: %s", said)
			}
			if strings.HasPrefix(tc.says, "NOT EV") {
				f.want(f.u.Path, "original")
			}
		})
	}
}

// An mv can report an error although it moved the file. What is said then is where the files are, and
// never that the only copy may be an incomplete one.
func TestRestoreUnrecordedSteps_SayWhereAFileIsWhenMvMovedItAndFailed(t *testing.T) {
	realMv, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	const aside, back = `*.replaced)`, `*)`
	for name, tc := range map[string]struct {
		shape, which, then, says string
		original, encode         string // the path each is at afterwards, as a suffix of its own
	}{
		"the first move":                 {"output", aside, "exit 1", "is at %f.replaced now. Do not delete it", "kept", ".replaced"},
		"the first, another container":   {"output, another container", aside, "exit 1", "is at %f.replaced now. Do not delete it", "kept", ".replaced"},
		"the second move":                {"output", back, "exit 1", "Do not delete that file", "from", ".replaced"},
		"the second, another container":  {"output, another container", back, "exit 1", "Do not delete that file", "from", ".replaced"},
		"the only move, nothing there":   {"nothing", back, "exit 1", "Do not delete that file", "from", ""},
		"the first, and it is not there": {"output", aside, `exec ` + realMv + ` "$4" "$4.gone"`, "NOT CONFIRMED that", "kept", ".replaced.gone"},
		"the last, and it is not there":  {"output", back, `exec ` + realMv + ` "$4" "$4.gone"`, "NOT CONFIRMED that", "from.gone", ".replaced"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, stepShapes[tc.shape].at, stepShapes[tc.shape].container)
			now, bin := occupant(f.u), t.TempDir()
			script := "#!/bin/sh\n" + realMv + ` "$@"` + "\ncase \"$4\" in " + tc.which + " " + tc.then + ";; esac\n"
			if tc.which == back {
				script = "#!/bin/sh\n" + realMv + ` "$@"` + "\ncase \"$4\" in *.replaced) ;; *) " + tc.then + ";; esac\n"
			}
			if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ok, said := shell(t, f.cmds[0], "", "PATH="+bin+":"+os.Getenv("PATH"))
			if says := strings.ReplaceAll(tc.says, "%f", now); ok || !strings.Contains(said, says) ||
				strings.Contains(said, "put back: ") || strings.Contains(said, "incomplete") || strings.Contains(said, "NOTHING") {
				t.Errorf("got %v, %s; want it to say %s", ok, said, says)
			}
			f.want(map[string]string{"kept": f.u.Path, "from": f.u.From, "from.gone": f.u.From + ".gone"}[tc.original], "original")
			if now != "" {
				f.want(now+tc.encode, "encode")
			}
		})
	}
}

// Where find is missing, or has no -size, nothing is known to be wrong with what is on disk.
func TestRestoreUnrecordedSteps_NoRemovalWhenTheSizeCannotBeChecked(t *testing.T) {
	f, bin := newStepsFixture(t, engine.AtOutput, false), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "find"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, said := shell(t, f.cmds[1], "y\n", "PATH="+bin+":"+os.Getenv("PATH")); ok || !strings.Contains(said, "or its size could not be checked") {
		t.Errorf("got %v, %s", ok, said)
	}
	f.want(f.u.Path, "original")
}

// A shell would run what is in such a name if a paste lost the quote before it.
func TestRestoreUnrecordedSteps_WordsForANameAShellCouldRun(t *testing.T) {
	for _, name := range []string{"a $(touch x)", "a `touch x`", "a <(touch x)", "a >(touch x)"} {
		for shape, tc := range stepShapes {
			f := newStepsFixtureIn(t, `it's "x\y" `+name, tc.at, tc.container)
			// The paths are given as they are, for somebody who copies them into something else.
			if len(f.cmds) != 0 || strings.Contains(f.text, "rm ") || !strings.Contains(f.text, "which a shell could run") ||
				!strings.Contains(f.text, "move "+f.u.Path+"\n") || !strings.Contains(f.text, "to   "+f.u.From+"\n") {
				t.Errorf("%s, %s: it says:\n%s", name, shape, f.text)
			}
		}
		if f := newStepsFixtureIn(t, name, engine.AtSame, false); len(f.cmds) != 0 || !strings.Contains(f.text, "which a shell could run") {
			t.Errorf("%s, the same file: it says:\n%s", name, f.text)
		}
	}
}

// A file that appears after the checks is not overwritten, whichever of the two moves it meets.
func TestRestoreUnrecordedSteps_OverwriteNothingThatAppearsLate(t *testing.T) {
	realMv, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ when, says string }{
		"at the name to move it aside to": {`*.replaced) printf late >"$4";;`, "NOTHING WAS PUT BACK"},
		"at the path it came from":        {`*.replaced) ;; *) printf late >"$4";;`, "NOT EVERYTHING WAS PUT BACK"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, engine.AtOutput, false)
			bin := t.TempDir()
			script := "#!/bin/sh\ncase \"$4\" in " + tc.when + " esac\n" + realMv + " \"$@\"\nexit 0\n" // as an older one does
			if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if ok, said := shell(t, f.cmds[0], "", "PATH="+bin+":"+os.Getenv("PATH")); ok || !strings.Contains(said, tc.says) {
				t.Errorf("got %v, %s; want it to say %s", ok, said, tc.says)
			}
			f.want(f.u.Path, "original")
			late, encode := f.u.From, f.u.From+".replaced"
			if tc.says == "NOTHING WAS PUT BACK" {
				late, encode = encode, late
			}
			f.want(late, "late")
			f.want(encode, "encode")
		})
	}
}

// BusyBox has its own mv, rm and test, and is what a small container image has.
func TestRestoreUnrecordedSteps_WorkWithBusyBox(t *testing.T) {
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		t.Skip("there is no busybox on this host")
	}
	bin := t.TempDir()
	for _, tool := range []string{"sh", "mv", "rm", "find"} {
		if err := os.Symlink(busybox, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(line, stdin string) (bool, string) {
		cmd := exec.Command(filepath.Join(bin, "sh"), "-c", line)
		cmd.Env, cmd.Stdin = []string{"PATH=" + bin}, strings.NewReader(stdin)
		b, err := cmd.CombinedOutput()
		return err == nil, string(b)
	}
	f := newStepsFixture(t, engine.AtOutput, true)
	if ok, said := run(f.cmds[0], ""); !ok {
		t.Errorf("it failed: %s", said)
	}
	f.want(f.u.From, "original")

	f = newStepsFixture(t, engine.AtOutput, true)
	f.write(f.u.Output+".replaced", "in the way")
	if ok, said := run(f.cmds[0], ""); ok || !strings.Contains(said, "NOTHING WAS PUT BACK") {
		t.Errorf("it does not say that it failed: %s", said)
	}
	f.want(f.u.Path, "original")

	f = newStepsFixture(t, engine.AtSame, false)
	if ok, said := run(f.cmds[0], ""); !ok || fileExists(f.u.Path) {
		t.Errorf("it did not remove the second name: %s", said)
	}
	f.want(f.u.From, "original")
}

func TestRestoreUnrecordedSteps_RemovalAsksFirst(t *testing.T) {
	f := newStepsFixture(t, engine.AtOutput, false)
	if len(f.cmds) != 2 || strings.Contains(f.cmds[0], "rm ") {
		t.Fatalf("got steps %q, want a put-back with no rm in it, and a removal", f.cmds)
	}
	_, _ = shell(t, f.cmds[1], "")
	f.want(f.u.Path, "original")
	if _, said := shell(t, f.cmds[1], "y\n"); fileExists(f.u.Path) {
		t.Errorf("answered y, it did not remove the original: %s", said)
	}
	f.want(f.u.Output, "encode")
}

// An output that was emptied or cut short since the report is not a reason to let the original go.
func TestRestoreUnrecordedSteps_NoRemovalOnceTheOutputHasAnotherSize(t *testing.T) {
	for _, container := range []bool{false, true} {
		for _, now := range []string{"", "enc", "encode and more"} {
			f := newStepsFixture(t, engine.AtOutput, container)
			f.write(f.u.Output, now)
			if ok, said := shell(t, f.cmds[1], "y\n"); ok || !strings.Contains(said, "NOT REMOVED") {
				t.Errorf("with %q in place: got %v, %s", now, ok, said)
			}
			f.want(f.u.Path, "original")
		}
	}
}

func TestRestoreUnrecordedSteps_NoRemovalWhereTheOriginalMayBeNeeded(t *testing.T) {
	for name, tc := range map[string]struct {
		at   engine.AtSource
		twin string
		cmds int
		says string
	}{
		"nothing is there":         {engine.AtNothing, "", 1, "may be the only copy"},
		"another file is there":    {engine.AtOther, "", 1, "does not say what the file"},
		"output, two of its names": {engine.AtOutput, "/l/twin", 1, "two names of the same data"},
		"same, two second names":   {engine.AtSame, "/l/twin", 0, "two names of the same data"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, tc.at, false)
			f.u.Twin = tc.twin
			f.report()
			if len(f.cmds) != tc.cmds || strings.Contains(f.text, "rm ") || !strings.Contains(f.text, tc.says) {
				t.Errorf("want %d step(s), no rm, and %q:\n%s", tc.cmds, tc.says, f.text)
			}
		})
	}
}

// The headline counts the space of an original whose output is in place, and no other.
func TestRestoreUnrecorded_TheHeadlineLeavesOutWhatMayBeTheOnlyCopy(t *testing.T) {
	var b strings.Builder
	writeUnrecorded(&b, []engine.UnrecordedOriginal{
		{Path: "/l/a", From: "/l/A", At: engine.AtNothing, Bytes: 1000, Links: 1},
		{Path: "/l/b", From: "/l/B", At: engine.AtOther, Bytes: 200, Links: 1},
		{Path: "/l/c", From: "/l/C", At: engine.AtOutput, Output: "/l/C", Bytes: 30, Links: 1},
		{Path: "/l/d", From: "/l/D", At: engine.AtOutput, Output: "/l/D", Bytes: 4, Links: 2},
	}, "/s/jobs.db")
	if !strings.Contains(b.String(), "in place of 1 of them, which hold 30 byte(s)") {
		t.Errorf("the headline counts something else:\n%s", b.String())
	}
}

// The second name goes only while the source path holds the same file by a name of its own.
func TestRestoreUnrecordedSteps_RemoveASecondNameOnlyWhileItIsOne(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *stepsFixture) error
		goes   bool
	}{
		"it is": {func(*stepsFixture) error { return nil }, true},
		"another file took its place": {func(f *stepsFixture) error {
			_ = os.Remove(f.u.From)
			return os.WriteFile(f.u.From, []byte("other"), 0o600)
		}, false},
		"the source is a link to it": {func(f *stepsFixture) error {
			_ = os.Remove(f.u.From)
			return os.Symlink(f.u.Path, f.u.From)
		}, false},
		"the source is gone": {func(f *stepsFixture) error { return os.Remove(f.u.From) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStepsFixture(t, engine.AtSame, false)
			if err := tc.change(f); err != nil {
				t.Fatal(err)
			}
			ok, said := shell(t, f.cmds[0], "")
			if ok != tc.goes || fileExists(f.u.Path) == tc.goes || strings.Contains(said, "NOT REMOVED") == tc.goes {
				t.Errorf("ok %v, said %q; want it removed: %v", ok, said, tc.goes)
			}
		})
	}
}

func TestRestoreUnrecorded_NamesTheFoldersItDidNotLookIn(t *testing.T) {
	cfgPath, lib, _, _ := undoLibrary(t, 24, "exclude_paths:\n  - \"**/Kids/**\"\n")
	if err := os.MkdirAll(filepath.Join(lib, "Kids", engine.UndoDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, _ := cli(t, "restore", "--config", cfgPath, "--unrecorded")
	if code != 0 || !strings.Contains(out, filepath.Join(lib, "Kids")+": ") {
		t.Errorf("exited %d and does not name the excluded folder:\n%s", code, out)
	}
	if err := os.RemoveAll(lib); err != nil {
		t.Fatal(err)
	}
	code, out, _ = cli(t, "restore", "--config", cfgPath, "--unrecorded")
	if code != 1 || !strings.Contains(out, lib+": ") {
		t.Errorf("exited %d, want 1 and the missing root named:\n%s", code, out)
	}
}

func TestRestoreUnrecorded_TakesNoPath(t *testing.T) {
	cfgPath, _, _, src := undoLibrary(t, 24, "")
	if code, _, errOut := cli(t, "restore", "--config", cfgPath, "--unrecorded", src); code != 2 || !strings.Contains(errOut, "takes no path") {
		t.Errorf("exited %d: %s", code, errOut)
	}
}

// A prompt can take only so much of a line, in bytes. A path too long for that gets no command, and
// nothing is offered to remove an original that no command is offered to put back.
func TestRestoreUnrecordedSteps_NoLineIsTooLongForAPrompt(t *testing.T) {
	const most = 1000
	shapes := maps.Clone(stepShapes)
	shapes["the same file"] = struct {
		at        engine.AtSource
		container bool
	}{engine.AtSame, false}
	for shape, tc := range shapes {
		for _, name := range []string{"it's ", "a film ", "\u00e9\u96fb\u5f71", "'a"} {
			given, refused := 0, 0
			for n := 1; n*len(name) < 1100; n++ {
				dir := "/l/" + strings.Repeat(name, n)
				u := engine.UnrecordedOriginal{At: tc.at, Links: 2, Path: dir + "/" + engine.UndoDirName + "/kept", From: dir + "/film.avi"}
				if tc.at == engine.AtOutput {
					u.Output = u.From
					if tc.container {
						u.Output = dir + "/film.mkv"
					}
				}
				var b strings.Builder
				writeSteps(&b, u)
				cmds := steps(b.String())
				for _, line := range strings.Split(strings.Join(cmds, "\n"), "\n") {
					if len(line) > most {
						t.Fatalf("%s: a line of %d bytes: %s", shape, len(line), line)
					}
				}
				if len(cmds) > 0 {
					given++
					continue
				}
				refused++
				if out := b.String(); strings.Contains(out, "rm ") || !strings.Contains(out, "too long for a line") ||
					tc.at != engine.AtSame && (!strings.Contains(out, u.Path) || !strings.Contains(out, u.From)) {
					t.Fatalf("%s: with no command it says:\n%s", shape, out)
				}
			}
			if given == 0 || refused == 0 {
				t.Errorf("%s, %q: %d with a command and %d without, want some of each", shape, name, given, refused)
			}
		}
	}
}

// damages are the ways neighbouring lines of a command are lost, or one line loses its end.
func damages(cmd string, every int) (out []string) {
	lines := strings.Split(cmd, "\n")
	for i, line := range lines {
		for j := i + 1; j <= len(lines); j++ {
			out = append(out, strings.Join(slices.Concat(lines[:i], lines[j:]), "\n")+"\n")
		}
		for cut := len(indent) + 1; cut < len(line); cut += every {
			out = append(out, strings.Join(slices.Concat(lines[:i], []string{line[:cut]}, lines[i+1:]), "\n")+"\n")
		}
	}
	return out
}

// everyGap is which of all the gaps are tried: 1 tries every one, and takes minutes.
const everyGap = 29

// A run of bytes can be lost inside a line and leave a command that runs. Whatever it then does, it
// overwrites nothing, and says that something was put back, or was not, only where that is so.
func TestRestoreUnrecordedSteps_AGapInALineOverwritesNothingAndClaimsNothingFalse(t *testing.T) {
	message := regexp.MustCompile(`(?m)^(put back: |NOTHING WAS PUT BACK|NOT EVERYTHING WAS PUT BACK)`)
	for shape, tc := range stepShapes {
		workers := runtime.GOMAXPROCS(0)
		for worker := range workers {
			t.Run(shape+"/"+strconv.Itoa(worker), func(t *testing.T) {
				t.Parallel()
				f := newStepsFixtureIn(t, "it's; a film", tc.at, tc.container)
				mine := strings.Split(f.cmds[0], "\n")
				root, now := filepath.Dir(filepath.Dir(f.u.From)), occupant(f.u)
				cwd := filepath.Join(root, "cwd")
				restore := func() {
					for _, dir := range []string{cwd, filepath.Dir(f.u.From)} {
						if err := os.RemoveAll(dir); err != nil {
							t.Fatal(err)
						}
					}
					for _, dir := range []string{cwd, filepath.Dir(f.u.Path)} {
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					f.write(f.u.Path, "original")
					if now != "" {
						f.write(now, "encode")
					}
				}
				restore()
				holds := func(p, body string) bool {
					b, err := os.ReadFile(p)
					return err == nil && string(b) == body
				}
				n, bad := 0, 0
				for i, line := range mine {
					for from := len(indent); from < len(line); from++ {
						for to := from + 1; to <= len(line); to++ {
							if from%workers != worker {
								continue
							}
							if n++; n%everyGap != 0 {
								continue
							}
							damaged := line[:from] + line[to:]
							cmd := exec.Command("sh", "-c", strings.Join(slices.Concat(mine[:i], []string{damaged}, mine[i+1:]), "\n"))
							cmd.Dir = cwd
							out, _ := cmd.CombinedOutput()
							untouched := holds(f.u.Path, "original") && (now == "" || holds(now, "encode"))
							if untouched && !message.Match(out) {
								continue
							}
							found := map[string]int{}
							_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error {
								b, _ := os.ReadFile(p)
								found[string(b)]++
								return nil
							})
							ok := found["original"] == 1 && (now == "" || found["encode"] == 1)
							for _, m := range message.FindAllString(string(out), -1) {
								switch m {
								case "put back: ":
									ok = ok && holds(f.u.From, "original") && (now == "" || !holds(now, "encode"))
								case "NOTHING WAS PUT BACK":
									ok = ok && untouched
								default:
									ok = ok && holds(f.u.Path, "original") && !holds(now, "encode")
								}
							}
							if !ok {
								t.Errorf("line %d as\n%s\nleft %v, and it said:\n%s", i, damaged, found, out)
								if bad++; bad == 20 {
									return
								}
							}
							restore()
						}
					}
				}
			})
		}
	}
}

// A command that lost any run of its lines, or the end of one, on its way to a prompt does nothing at
// all, also with the rest of the report pasted after it. An interactive shell goes on after a syntax error.
func TestRestoreUnrecordedSteps_DoNothingWhenAPartIsMissing(t *testing.T) {
	for _, name := range []string{"bash", "sh"} {
		bin, err := exec.LookPath(name)
		if err != nil {
			t.Logf("there is no %s on this host", name)
			continue
		}
		for _, container := range []bool{false, true} {
			t.Run(name+"/"+strconv.FormatBool(container), func(t *testing.T) {
				t.Parallel()
				f, home := newStepsFixture(t, engine.AtOutput, container), t.TempDir()
				var pasted []string
				for _, d := range damages(f.cmds[0], 5) {
					pasted = append(pasted, d, d+f.cmds[1]+"\n")
				}
				// The end of the one and the start of the other lost together.
				back, removal := strings.Split(f.cmds[0], "\n"), strings.Split(f.cmds[1], "\n")
				for i := 1; i < len(back); i++ {
					for j := 1; j < len(removal); j++ {
						pasted = append(pasted, strings.Join(slices.Concat(back[:i], removal[j:]), "\n")+"\n")
					}
				}
				for _, d := range damages(f.cmds[1], 5) {
					pasted = append(pasted, d+"y\n")
				}
				for _, p := range pasted {
					cmd := exec.Command(bin, "-i")
					cmd.Dir, cmd.Stdin = home, strings.NewReader(p)
					cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
					cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
					said, _ := cmd.CombinedOutput()
					f.want(f.u.Path, "original")
					f.want(f.u.Output, "encode")
					// Bash repeats what is typed, after a prompt. A message starts its line.
					if t.Failed() || strings.Contains(string(said), "\nNOT") || fileExists(filepath.Join(home, "x")) {
						t.Fatalf("pasted:\n%s\nit said:\n%s", p, said)
					}
				}
			})
		}
	}
}
