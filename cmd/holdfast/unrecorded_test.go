package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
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

// The report changes nothing, the restore puts the original back, and it stays: the next scan does
// not encode it again, with the window off, where that would be the end of it.
func TestRestoreUnrecorded_ReportsAStrandedOriginalAndPutsItBackForGood(t *testing.T) {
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
	for _, want := range []string{r.RetainedPath + "\n", "came from: " + src + "\n", "there now: the file holdfast made from this one\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report does not say %q:\n%s", want, out)
		}
	}

	code, _, errOut = cli(t, "restore", "--config", cfgPath, src)
	if code != 1 || !strings.Contains(errOut, "--unrecorded") {
		t.Errorf("a plain restore of it exited %d and does not name the option: %s", code, errOut)
	}
	code, out, errOut = cli(t, "restore", "--config", cfgPath, "--unrecorded", src)
	if code != 0 || !strings.Contains(out, "restored "+src) {
		t.Fatalf("the restore exited %d: %s%s", code, out, errOut)
	}
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	off := strings.Replace(string(cfg), "undo_window_hours: 24", "undo_window_hours: 0", 1)
	if err := os.WriteFile(cfgPath, []byte(off), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := cli(t, "run", "--config", cfgPath); code != 0 {
		t.Fatalf("run exited %d: %s", code, errOut)
	}
	if left := treeHashes(t, lib); len(left) != 1 || left[src] != original {
		t.Errorf("after the next scan the library holds %v, want the original at %s and nothing else", left, src)
	}
}

func TestRestoreUnrecorded_LeavesAloneWhatItCannotTell(t *testing.T) {
	cfgPath, lib, state, src, r, st := strandedOriginal(t)
	unrecordedNow = time.Now
	before := treeHashes(t, lib)
	check := func(name, says string, wantCode int) {
		t.Helper()
		code, out, _ := cli(t, "restore", "--config", cfgPath, "--unrecorded")
		if code != wantCode || !strings.Contains(out, "cannot tell: ") || !strings.Contains(out, says) || !strings.Contains(out, r.RetainedPath) {
			t.Errorf("%s: exited %d, want %d and %q:\n%s", name, code, wantCode, says, out)
		}
		if code, out, errOut := cli(t, "restore", "--config", cfgPath, "--unrecorded", src); code != 1 || !strings.Contains(errOut, says) {
			t.Errorf("%s: the restore exited %d: %s%s", name, code, out, errOut)
		}
		assertTreeUnchanged(t, lib, before)
	}
	check("a swap a moment ago", "less than", 0)

	_ = st.Close()
	unrecordedNow = func() time.Time { return time.Now().Add(2 * engine.UnrecordedSettle) }
	if err := os.Rename(state, state+".away"); err != nil {
		t.Fatal(err)
	}
	check("no ledger", "could not be read", 1)
	if fileExists(filepath.Join(state, "jobs.db")) {
		t.Error("it created a ledger")
	}
}

// What the report says of each original is what somebody decides by whether to delete it.
func TestRestoreUnrecorded_SaysWhichMayBeTheOnlyCopy(t *testing.T) {
	var b strings.Builder
	writeUnrecorded(&b, []engine.UnrecordedOriginal{
		{Path: "/l/a", From: "/l/A", At: engine.AtNothing, Bytes: 1000, Links: 1},
		{Path: "/l/b", From: "/l/B", At: engine.AtOther, Bytes: 200, Links: 1},
		{Path: "/l/c", From: "/l/C", At: engine.AtOutput, Output: "/l/C", Bytes: 30, Links: 1},
		{Path: "/l/d", From: "/l/D.avi", At: engine.AtOutput, Output: "/l/D.mkv", Bytes: 4, Links: 2},
		{Path: "/l/e", From: "/l/E", At: engine.AtSame, Bytes: 5, Links: 2},
		{Path: "/l/f\nput one back", From: "/l/F", At: engine.AtNothing, Bytes: 6, Links: 1, Unsure: "of\n/l/F"},
	}, "/s/jobs.db")
	for _, want := range []string{
		"5 original(s) with no undo record in /s/jobs.db",
		"came from: /l/A\n  there now: nothing, so this may be the only copy\n",
		"came from: /l/B\n  there now: another file. The ledger does not say what it is, so this may be the only whole copy.",
		"came from: /l/C\n  there now: the file holdfast made from this one\n",
		"came from: /l/D.avi\n  there now: nothing. The file holdfast made from this one is /l/D.mkv\n  space: the same data has 1 other name(s)",
		"came from: /l/E\n  there now: this same file.",
		"in place of 1 of them, which hold 30 byte(s)",
		"1 file(s) with no undo record that holdfast cannot tell about. Leave them where they are",
		"\n\"/l/f\\nput one back\"\n",
		"cannot tell: of?/l/F\n",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the report does not say %q:\n%s", want, b.String())
		}
	}
}

// One path can have lost two originals, and only their own paths tell those apart.
func TestRestoreUnrecorded_AsksWhichOneIsMeant(t *testing.T) {
	db := filepath.Join(t.TempDir(), "jobs.db")
	for path, says := range map[string]string{
		"/l/A":     "2 originals came from there. Name the one you mean by its own path:\n  /l/a1\n  /l/a2\n",
		"/l/a2":    "why a2",
		"/l/B.avi": "why b",
		"/l/B.mkv": "why b",
		"/l/C":     "no original without an undo record was found for that path",
	} {
		found := []engine.UnrecordedOriginal{
			{Path: "/l/a1", From: "/l/A", Unsure: "why a1"},
			{Path: "/l/a2", From: "/l/A", Unsure: "why a2"},
			{Path: "/l/b", From: "/l/B.avi", Output: "/l/B.mkv", Unsure: "why b"},
		}
		var out, errOut strings.Builder
		if code := restoreFound(&config.Config{}, found, path, db, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), says) {
			t.Errorf("%s: exited %d, want 1 and %q: %s%s", path, code, says, out.String(), errOut.String())
		}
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
