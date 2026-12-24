package main

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// Each command is run in a folder that is not the one holdfast runs in, with the default state_dir.
// A command that made a ledger there would answer from it: nothing is retained, no job is parked.
func TestNoLedger_EveryCommandButRunAndServeSaysSoAndMakesNone(t *testing.T) {
	commands := map[string]struct {
		args []string
		code int
	}{
		"restore": {code: 1},
		"resolve": {code: 1},
		"requeue": {code: 1, args: []string{"--failed"}},
		"export":  {code: 1},
		"reroot":  {code: 1, args: []string{"--from", "/media/old", "--to", "media"}},
		// These three answer about the library or the configuration, and only add what a ledger says.
		"analyze":  {},
		"plan":     {},
		"validate": {},
	}
	// Two that make a ledger, and two that have none.
	others := []string{"run", "serve", "worker", "version"}
	for _, listed := range regexp.MustCompile(`(?m)^  ([a-z]+)  +\S`).FindAllStringSubmatch(usage, -1) {
		if _, here := commands[listed[1]]; !here && !slices.Contains(others, listed[1]) {
			t.Errorf("`holdfast %s` is not in this test: what does it do where there is no ledger?", listed[1])
		}
	}
	for name, tc := range commands {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			media := filepath.Join(dir, "media")
			if err := os.Mkdir(media, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("library_roots:\n  - "+media+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for i, a := range tc.args {
				if a == "media" {
					tc.args[i] = media
				}
			}
			t.Chdir(dir)
			code, out, errOut := cli(t, append([]string{name, "--config", "config.yaml"}, tc.args...)...)
			said := strings.Join(strings.Fields(out+errOut), " ") // the reports wrap their lines
			if code != tc.code {
				t.Errorf("it exited %d, want %d", code, tc.code)
			}
			if !strings.Contains(said, "there is none at "+filepath.Join(dir, "state", "jobs.db")) ||
				!strings.Contains(said, `state_dir is "state", which is taken from the folder this command runs in`) {
				t.Errorf("it does not say which ledger it looked for, and why there:\n%s", said)
			}
			if _, err := os.Lstat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
				t.Errorf("it made a state folder in the folder it was run in (%v)", err)
			}
		})
	}
}

// A ledger that cannot be looked for is not a ledger that is not there.
func TestFindLedger_SaysWhenItCannotLook(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := findLedger(&config.Config{StateDir: filepath.Join(state, "file")}, "nothing is known")
	if err == nil || strings.Contains(err.Error(), "there is none") || !strings.Contains(err.Error(), "cannot look") {
		t.Errorf("findLedger under a path that is a file = %v", err)
	}
}

// ledgerAt is a state folder with the ledger of an earlier start in it, and a configuration for it.
func ledgerAt(t *testing.T) (cfg *config.Config, path string) {
	t.Helper()
	cfg = &config.Config{StateDir: t.TempDir()}
	st, err := startLedger(cfg, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg, filepath.Join(cfg.StateDir, "jobs.db")
}

// A start on a new ledger is either the first one or a state volume that is not there, and only the
// owner can tell which, so it says so once.
func TestStartLedger_ANewLedgerIsSaidOnce(t *testing.T) {
	said := func(cfg *config.Config) (warned []map[string]any) {
		t.Helper()
		log, buf := jsonLog()
		st, err := startLedger(cfg, log)
		if err != nil {
			t.Fatal(err)
		}
		_ = st.Close()
		return levelled(logRecords(t, buf), "WARN")
	}
	fresh := &config.Config{StateDir: filepath.Join(t.TempDir(), "state")}
	path := filepath.Join(fresh.StateDir, "jobs.db")
	first := said(fresh)
	if len(first) != 1 || first[0]["ledger"] != path || !strings.Contains(first[0]["msg"].(string), "a new ledger was made") ||
		!strings.Contains(first[0]["msg"].(string), "state volume") {
		t.Errorf("the first start warned %v, want one line that names %s and the state volume", first, path)
	}
	if again := said(fresh); len(again) != 0 {
		t.Errorf("the second start, on the ledger the first one made, warned %v", again)
	}
	// SQLite makes a new ledger of an empty file.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if empty := said(fresh); len(empty) != 1 {
		t.Errorf("a start on an empty file warned %v, want the one line", empty)
	}
	// An upgrade runs steps too, and is no new ledger.
	older := &config.Config{StateDir: t.TempDir()}
	seedOlderLedger(t, older.StateDir)
	if upgraded := said(older); len(upgraded) != 0 {
		t.Errorf("a start that upgraded a ledger warned %v", upgraded)
	}
}

// Without its ledger holdfast claims nothing and so does nothing, and SQLite opens one it may only
// read without a word.
func TestStartLedger_RefusesALedgerItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only file is still writable")
	}
	for name, modes := range map[string]struct{ file, dir os.FileMode }{
		"the file":              {0o444, 0o755},
		"the folder":            {0o644, 0o555},
		"both":                  {0o444, 0o555},
		"the file, nor read it": {0o000, 0o755},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, path := ledgerAt(t)
			t.Cleanup(func() { _ = os.Chmod(cfg.StateDir, 0o755) })
			if err := os.Chmod(path, modes.file); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(cfg.StateDir, modes.dir); err != nil {
				t.Fatal(err)
			}
			st, err := startLedger(cfg, discardLog())
			if err == nil {
				_ = st.Close()
				t.Fatal("it started")
			}
			for _, want := range []string{"refusing to start", path, "write access to that file and to its folder"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, err)
				}
			}
		})
	}
	// Another reason not to open is not a matter of permissions.
	cfg, path := ledgerAt(t)
	bumpSchemaVersion(t, path, 9999)
	if st, err := startLedger(cfg, discardLog()); err == nil {
		_ = st.Close()
		t.Error("it started on a ledger from a newer build")
	} else if strings.Contains(err.Error(), "write access") {
		t.Errorf("a ledger from a newer build was refused as one that cannot be written: %v", err)
	}
}

// `run` promises on exit 0 that the ledger records every file it offered. Here another process has
// made the ledger refuse new rows, as a full disk does.
func TestRun_ExitsNonZeroWhereTheLedgerRecordedNothing(t *testing.T) {
	cfgPath, state := ledgerConfig(t, "vmaf_enable: false\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(cfgPath), "media", "film.mkv"), []byte("no film"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedLedger(t, state, func(*store.SQLite) {})
	path := filepath.Join(state, "jobs.db")
	other, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if _, err := other.Exec(`CREATE TRIGGER full BEFORE INSERT ON jobs BEGIN
		SELECT RAISE(ABORT, 'database or disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := cli(t, "run", "--config", cfgPath)
	if code != exitError {
		t.Errorf("run exited %d over a ledger that took nothing, want %d", code, exitError)
	}
	for _, want := range []string{path, "1 file(s)", "database or disk is full"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr does not say %q:\n%s", want, errOut)
		}
	}
	if _, err := other.Exec(`DROP TRIGGER full`); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := cli(t, "run", "--config", cfgPath); code != exitOK {
		t.Errorf("run exited %d once the ledger took rows again, want %d:\n%s", code, exitOK, errOut)
	}
}

// Both commands that make a ledger open it through startLedger.
func TestBuildEngine_RefusesALedgerItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only file is still writable")
	}
	cfgPath, state := ledgerConfig(t, "vmaf_enable: false\n")
	seedLedger(t, state, func(*store.SQLite) {})
	path := filepath.Join(state, "jobs.db")
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, st, code := buildEngine(cfg, discardLog(), io.Discard, classifyScope{}); code != 1 {
		_ = st.Close()
		t.Errorf("buildEngine answered %d on a ledger it cannot write, want 1", code)
	}
}
