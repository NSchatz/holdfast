package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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
	if err := st.DropRetained(context.Background(), r.SourcePath); err != nil {
		t.Fatal(err)
	}
	unrecordedNow = func() time.Time { return time.Now().Add(2 * engine.UnrecordedSettle) }
	t.Cleanup(func() { unrecordedNow = time.Now })
	return cfgPath, lib, state, src, r, st
}

// steps are the commands a report prints, in order.
func steps(out string) []string {
	var cmds []string
	for _, m := range regexp.MustCompile(`(?m)^    (\S.*)$`).FindAllStringSubmatch(out, -1) {
		cmds = append(cmds, m[1])
	}
	return cmds
}

func sh(t *testing.T, cmd string) {
	t.Helper()
	if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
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
	for _, want := range []string{r.RetainedPath, "came from: " + src, "holdfast's own output", "stop holdfast"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report does not say %q:\n%s", want, out)
		}
	}
	cmds := steps(out)
	if len(cmds) != 3 || !strings.HasPrefix(cmds[2], "rm -- ") {
		t.Fatalf("got steps %q, want two moves and a removal", cmds)
	}
	sh(t, cmds[0])
	sh(t, cmds[1])
	if sha256File(t, src) != original {
		t.Error("the steps did not put the original back")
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

func TestRestoreUnrecorded_GivesNoRemovalStepsForWhatMayBeTheOnlyCopy(t *testing.T) {
	cfgPath, _, _, src, r, _ := strandedOriginal(t)
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	_, out, _ := cli(t, "restore", "--config", cfgPath, "--unrecorded")
	if got := steps(out); len(got) != 1 || strings.Contains(out, "rm -- ") || !strings.Contains(out, "only copy") {
		t.Errorf("got steps %q, want the one move:\n%s", got, out)
	}
	sh(t, steps(out)[0])
	if !fileExists(src) || fileExists(r.RetainedPath) {
		t.Error("the step did not put the original back")
	}
}

// The second name goes only while the file in place is still the same one.
func TestRestoreUnrecorded_RemovesASecondNameOnlyWhileItIsOne(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's here")
	from, kept := filepath.Join(dir, "film.mkv"), filepath.Join(dir, "kept")
	var b strings.Builder
	writeSteps(&b, engine.UnrecordedOriginal{Path: kept, From: from, At: engine.AtSame, Links: 2})
	cmds := steps(b.String())
	if len(cmds) != 1 {
		t.Fatalf("got steps %q, want one", cmds)
	}
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write(from)
	write(kept)
	_ = exec.Command("sh", "-c", cmds[0]).Run()
	if !fileExists(kept) {
		t.Fatal("it removed a file that is not a second name")
	}
	if err := os.Remove(kept); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(from, kept); err != nil {
		t.Fatal(err)
	}
	sh(t, cmds[0])
	if fileExists(kept) || !fileExists(from) {
		t.Error("it did not remove the second name alone")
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
