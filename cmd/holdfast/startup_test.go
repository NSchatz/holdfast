package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/procwatch"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// TestMain substitutes ONE thing for this package's tests: the filesystem-type
// lookup the startup check reads.
//
// It has to. The gate this repo is tested on hands out temp directories on
// `tmpfs` or `overlay`, and the check classifies both `undetermined` - correctly,
// because neither type says what storage is underneath it - so every end-to-end
// case here would be refused for a property of the RUNNER rather than of the
// code. Substituting the lookup, and only it, answers a recognised-local type for
// the fixture tree, which is what those fixtures actually are. The mount layout
// and the directory tree are still the real ones.
// It also routes a CHILD PROCESS straight into the CLI (UNDO-6). A retention has to
// survive the process that took it, and the only way to prove that without asserting
// on our own in-memory state is to take it in one process and act on it from another
// - so the test binary re-execs itself with subprocessEnv set and becomes `holdfast`,
// opening its own store and running its own migration exactly as an operator's shell
// would. The child substitutes the same filesystem-type lookup, for the same reason
// the parent does.
func TestMain(m *testing.M) {
	startupPlatform = func() startup.Platform { return startup.System(fixedType("ext4"), nil) }
	// A stuck ffmpeg ends as a stalled encode that names itself, well inside the package's time limit.
	procwatch.LimitForTests(time.Minute)
	if os.Getenv(subprocessEnv) != "" {
		// A name of this test binary's, and holdfast refuses a HOLDFAST_ name nothing reads.
		if err := os.Unsetenv(subprocessEnv); err != nil {
			panic(err)
		}
		os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// oneFrameThread is a line of configuration under which libx265 encodes one frame at a time. With more
// it now and then never finishes an encode (docs/encode-stall.md). HP-RUN (happy_path_log_test.go)
// keeps the shipped defaults. A shared fixture that runs ffmpeg itself (encodeFixture, hevcFixture)
// asks for one thread too.
const oneFrameThread = "x265_cpus: 3\n"

func fixedType(t string) func(string) (string, error) {
	return func(string) (string, error) { return t, nil }
}

// typesByPrefix substitutes a filesystem type per subtree, longest prefix
// winning, defaulting to a recognised-local type. It is how a test puts a
// network filesystem under one path without a network mount.
func typesByPrefix(types map[string]string) func(string) (string, error) {
	return func(path string) (string, error) {
		best, bestLen := "ext4", -1
		for prefix, t := range types {
			if (path == prefix || strings.HasPrefix(path, prefix+string(filepath.Separator))) && len(prefix) > bestLen {
				best, bestLen = t, len(prefix)
			}
		}
		return best, nil
	}
}

func substitute(t *testing.T, lookup func(string) (string, error)) {
	t.Helper()
	old := startupPlatform
	startupPlatform = func() startup.Platform { return startup.System(lookup, nil) }
	t.Cleanup(func() { startupPlatform = old })
}

// nasLayout builds a library on local storage and a state directory on
// substituted network storage. It returns the config path and the state
// directory, which does NOT exist yet.
func nasLayout(t *testing.T, extra string) (cfgPath, state string) {
	t.Helper()
	dir := t.TempDir()
	lib := filepath.Join(dir, "media")
	nas := filepath.Join(dir, "nas")
	for _, d := range []string{lib, nas} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state = filepath.Join(nas, "state")
	substitute(t, typesByPrefix(map[string]string{nas: "nfs"}))

	cfgPath = filepath.Join(dir, "config.yaml")
	body := "library_roots:\n  - " + lib + "\nstate_dir: " + state + "\n" + extra
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath, state
}

// TestRun_RefusesAStateDirectoryOnNetworkStorageAndLeavesNothingBehind. The
// decision is taken before the job store is opened, so a refused run leaves no
// jobs.db, no journal and no sidecar on the storage it just refused - which is
// checked by looking at the directory, not by reading a log line (AC2a, AC8).
func TestRun_RefusesAStateDirectoryOnNetworkStorageAndLeavesNothingBehind(t *testing.T) {
	cfgPath, state := nasLayout(t, "")

	var out, errOut bytes.Buffer
	if code := dispatch([]string{"run", "--config", cfgPath}, &out, &errOut); code != 1 {
		t.Fatalf("run code = %d, want 1 (stderr: %s)", code, errOut.String())
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("the refused run created the state directory")
	}
	if entries, err := os.ReadDir(filepath.Dir(state)); err == nil {
		if len(entries) != 0 {
			t.Fatalf("the refused run left %v behind on the storage it refused", entries)
		}
	}
	if !strings.Contains(errOut.String(), state) {
		t.Fatalf("the refusal did not name the path:\n%s", errOut.String())
	}
	if !strings.Contains(errOut.String(), "nfs") {
		t.Fatalf("the refusal did not name the detected filesystem:\n%s", errOut.String())
	}
	if !strings.Contains(errOut.String(), startup.ConfigKey) {
		t.Fatalf("the refusal did not print the declaration that would permit it:\n%s", errOut.String())
	}
}

// TestServe_TakesTheDecisionBeforeItOpensTheStoreOrServes: serve is governed
// exactly as run is. It refuses the daemon rather than starting it, so nothing
// binds and nothing is written (Definitions/The system starts, AC2a).
func TestServe_TakesTheDecisionBeforeItOpensTheStoreOrServes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgPath, state := nasLayout(t, "server_addr: "+addr+"\n")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- runServer(context.Background(), cfg, discardLog(), &errOut) }()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("serve code = %d, want 1", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not refuse: it is still running")
	}

	if _, err := os.Stat(state); err == nil {
		t.Fatal("the refused daemon created the state directory")
	}
	// Nothing ever bound: the address is still free.
	l2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the refused daemon served anyway: %v", err)
	}
	_ = l2.Close()
}

// TestStartupCheck_AFreshInstallStarts is the bootstrap regression: a library
// root and a state directory that does not exist yet, over local storage, with no
// declarations at all. It must START, the state directory must be classified by
// the storage it would be created on, and it must not be created in order to
// classify it (AC5, AC5a).
func TestStartupCheck_AFreshInstallStarts(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "media")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state", "nested")
	substitute(t, fixedType("ext4"))

	cfg := &config.Config{LibraryRoots: []string{lib}, StateDir: state, VideoExts: []string{"mkv"}}
	res, code := startupCheck(cfg, discardLog(), io.Discard, classifyScope{})
	if code != 0 || !res.Start {
		t.Fatalf("a fresh install was refused: code %d, causes %+v", code, res.Causes)
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("the check created the state directory in order to classify it")
	}
	if _, err := os.Stat(filepath.Dir(state)); err == nil {
		t.Fatal("the check created an ancestor of the state directory")
	}
	var local bool
	for _, rec := range res.Records {
		if rec.Path == state {
			local = rec.Class == startup.Local
		}
	}
	if !local {
		t.Fatalf("the state directory was not classified by the storage it would be created on: %+v", res.Records)
	}
}

// TestStartupCheck_TheStateDirectoryIsCreatedOnlyAfterTheDecision drives the two
// calls buildEngine makes, in the order it makes them, over both storages an
// opt-in can start on: the check first (which classifies the storage the
// directory WOULD be created on and creates nothing), the store second. That
// ordering is the whole of AC2a - classification precedes the first byte written
// to that storage, including any file the job store brings with it - and it is
// what makes a refused run leave nothing behind (AC5, AC5a, AC9).
func TestStartupCheck_TheStateDirectoryIsCreatedOnlyAfterTheDecision(t *testing.T) {
	tests := []struct {
		name    string
		fsType  string
		declare bool
	}{
		{name: "over local storage, with no declarations at all", fsType: "ext4"},
		{name: "over network storage, with an opt-in naming exactly it", fsType: "nfs", declare: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lib := filepath.Join(dir, "media")
			// The state directory does not exist yet; its nearest EXISTING
			// ancestor is this one, and that is the storage it would be created
			// on and therefore the storage the check classifies.
			anchor := filepath.Join(dir, "storage")
			for _, d := range []string{lib, anchor} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			state := filepath.Join(anchor, "holdfast", "state")
			substitute(t, typesByPrefix(map[string]string{anchor: tc.fsType, lib: "ext4"}))

			cfg := &config.Config{LibraryRoots: []string{lib}, StateDir: state, VideoExts: []string{"mkv"}}
			if tc.declare {
				cfg.AllowNonLocal = []string{state}
			}

			res, code := startupCheck(cfg, discardLog(), io.Discard, classifyScope{})
			if code != 0 || !res.Start {
				t.Fatalf("refused: %+v", res.Causes)
			}
			if _, err := os.Stat(state); err == nil {
				t.Fatal("the decision had not been taken yet and the state directory already existed")
			}
			if tc.declare && !hasReducedGuarantee(res, state) {
				t.Fatalf("no reduced-guarantee record for the covered state directory: %+v", res.Notices)
			}

			// Only now, after the decision, does the job store bring its files.
			st, err := store.Open(filepath.Join(state, "jobs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			if _, err := os.Stat(filepath.Join(state, "jobs.db")); err != nil {
				t.Fatalf("the store did not create its database after the decision: %v", err)
			}
		})
	}
}

func hasReducedGuarantee(res startup.Result, path string) bool {
	for _, n := range res.Notices {
		if n.Kind == startup.NoticeReducedGuarantee && n.Path == path {
			return true
		}
	}
	return false
}

// TestStartupCheck_TheRelativeDefaultStateDirectoryIsPrintedAsTheAbsolutePathIt-
// InterpretsTo, and what is printed round-trips (AC11b).
func TestStartupCheck_TheRelativeDefaultStateDirectoryIsPrintedAbsolute(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "media")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir) // the shipped default `state` interprets against the working directory
	substitute(t, typesByPrefix(map[string]string{dir: "nfs", lib: "ext4"}))

	// The shipped default: state_dir is the RELATIVE string "state".
	cfg := &config.Config{LibraryRoots: []string{lib}, StateDir: "state", VideoExts: []string{"mkv"}}
	var errOut bytes.Buffer
	res, code := startupCheck(cfg, discardLog(), &errOut, classifyScope{})
	if code == 0 {
		t.Fatal("a state directory on network storage started the run")
	}
	printed := printedDeclarations(errOut.String())
	want := filepath.Join(dir, "state")
	if len(printed) != 1 || printed[0] != want {
		t.Fatalf("declarations printed = %v, want exactly the absolute path %q, never the configured string",
			printed, want)
	}
	_ = res

	// Feed back exactly the text it printed: accepted, and it starts.
	cfg.AllowNonLocal = printed
	res2, code2 := startupCheck(cfg, discardLog(), io.Discard, classifyScope{})
	if code2 != 0 || !res2.Start {
		t.Fatalf("the declaration holdfast printed did not start the run: %+v", res2.Causes)
	}
}

func printedDeclarations(refusal string) []string {
	var out []string
	for _, line := range strings.Split(refusal, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "- /") {
			out = append(out, strings.TrimPrefix(t, "- "))
		}
	}
	return out
}

// TestStartupCheck_TheScanIsBoundedByTheWalk wires the two halves together: the
// coverage the startup walk established is what the engine is given, so the scan
// cannot go behind the decision.
func TestStartupCheck_TheScanIsBoundedByTheWalk(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "media")
	if err := os.MkdirAll(filepath.Join(lib, "tv"), 0o755); err != nil {
		t.Fatal(err)
	}
	substitute(t, fixedType("ext4"))

	cfg := &config.Config{LibraryRoots: []string{lib}, StateDir: filepath.Join(dir, "state"), VideoExts: []string{"mkv"}}
	res, code := startupCheck(cfg, discardLog(), io.Discard, classifyScope{})
	if code != 0 {
		t.Fatalf("refused: %+v", res.Causes)
	}
	want := map[string]bool{lib: true, filepath.Join(lib, "tv"): true}
	if len(res.Coverage) != len(want) {
		t.Fatalf("coverage = %v, want exactly %v", res.Coverage, want)
	}
	for _, dir := range res.Coverage {
		if !want[dir] {
			t.Fatalf("coverage names %s, which is not beneath the library root", dir)
		}
	}
}

// TestValidate_TakesNoDecisionAndPaysNoWalk: `validate` opens no store and
// touches no media, so none of this fires on it - it neither classifies nor
// refuses, and a configuration that would be refused at `run` still validates.
// TestStartupCheck_AFilterDoesNotWidenTheLocalityRefusal is [AC-12]: a filesystem
// beneath a library root that is not local and is not named in allow_non_local refuses
// the run exactly as it does today, whether or not every path on it is excluded by a
// filter.
//
// The two keys are kept apart on purpose. Excluding a path is not an assertion that
// holdfast may run on storage it could not identify as local - allow_non_local stays the
// only key that says so - and coupling two safety keys would widen one of them by
// accident: an operator who excluded a NAS subtree to stop it being transcoded would
// silently also have told the tool the NAS was fine to act on.
func TestStartupCheck_AFilterDoesNotWidenTheLocalityRefusal(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "nas", "media")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	substitute(t, typesByPrefix(map[string]string{filepath.Join(dir, "nas"): "nfs"}))

	base := config.Config{LibraryRoots: []string{lib}, StateDir: state, VideoExts: []string{"mkv"}}

	// Every path on that filesystem excluded, as completely as the language can say it.
	filtered := base
	filtered.ExcludePaths = []string{"**"}
	var filteredErr bytes.Buffer
	filteredRes, filteredCode := startupCheck(&filtered, discardLog(), &filteredErr, classifyScope{})
	if filteredCode == 0 || filteredRes.Start {
		t.Fatalf("a filesystem that is not local started because a filter excluded it: code %d, causes %+v",
			filteredCode, filteredRes.Causes)
	}
	for _, want := range []string{"nfs", lib, startup.ConfigKey} {
		if !strings.Contains(filteredErr.String(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, filteredErr.String())
		}
	}

	// EXACTLY as it does today: the same decision, cause for cause, and the same account
	// written to an operator, as the identical configuration with no filter in it.
	var plainErr bytes.Buffer
	plainRes, plainCode := startupCheck(&base, discardLog(), &plainErr, classifyScope{})
	if plainCode != filteredCode || plainRes.Start != filteredRes.Start ||
		len(plainRes.Causes) != len(filteredRes.Causes) || plainErr.String() != filteredErr.String() {
		t.Errorf("a filter changed the locality decision:\n  with a filter: code %d, %d cause(s)\n%s\n"+
			"  without one:   code %d, %d cause(s)\n%s",
			filteredCode, len(filteredRes.Causes), filteredErr.String(),
			plainCode, len(plainRes.Causes), plainErr.String())
	}

	// And allow_non_local is still the key that permits it, with the filter left exactly
	// where it was - so the refusal above is the locality rule and not the filter.
	allowed := filtered
	allowed.AllowNonLocal = []string{lib}
	if res, code := startupCheck(&allowed, discardLog(), io.Discard, classifyScope{}); code != 0 || !res.Start {
		t.Fatalf("the declared filesystem was still refused: code %d, causes %+v", code, res.Causes)
	}
}

func TestValidate_TakesNoDecisionAndPaysNoWalk(t *testing.T) {
	cfgPath, state := nasLayout(t, "")
	var out, errOut bytes.Buffer
	if code := dispatch([]string{"validate", "--config", cfgPath}, &out, &errOut); code != 0 {
		t.Fatalf("validate code = %d, want 0 (stderr: %s)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "config OK") {
		t.Fatalf("validate stdout = %q", out.String())
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("validate created the state directory")
	}
}

// TestConfig_TheOptInIsPartOfTheDeclarativeConfiguration (AC12): the opt-in is
// taken from the same YAML the rest of the run is declared in, so two starts with
// identical configuration and no interactive input decide identically.
func TestConfig_TheOptInIsPartOfTheDeclarativeConfiguration(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "library_roots:\n  - /srv/media\n" + startup.ConfigKey + ":\n  - /srv/media/tv\n  - /srv/media/nas\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("the opt-in key is not accepted by the configuration loader: %v", err)
	}
	if len(cfg.AllowNonLocal) != 2 || cfg.AllowNonLocal[0] != "/srv/media/tv" {
		t.Fatalf("allow_non_local = %v, want both declarations in order", cfg.AllowNonLocal)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestS0168AC2_AnExcludedTrashDirectoryThatCannotBeListedStartsWithoutAWarning is S0168
// [AC-2], the report that seeded the item, on a real directory tree: a library root holding a
// `.Trash-0` the process may not list, with `**/.Trash-*/**` in exclude_paths, STARTS at row 6
// and reports no directory-could-not-be-read or directory-could-not-be-traversed notice naming
// that directory or anything beneath it - through the one start-or-refuse construction `run`,
// `serve` and `analyze` all take - and the startup log a daemon writes carries no warn record
// naming it either. The same library with no exclude list is the anti-vacuity half: there the
// directory IS reported unreadable, so its absence above is the prune.
func TestS0168AC2_AnExcludedTrashDirectoryThatCannotBeListedStartsWithoutAWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a mode-000 directory is still readable, so there is nothing to deny")
	}
	dir := t.TempDir()
	lib := filepath.Join(dir, "library")
	trash := filepath.Join(lib, ".Trash-0")
	writeCensusFile(t, filepath.Join(lib, "Film.mkv"), "not probed at startup\n")
	writeCensusFile(t, filepath.Join(trash, "files", "Deleted.mkv"), "a file somebody binned\n")
	if err := os.Chmod(trash, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(trash, 0o755) })
	substitute(t, fixedType("ext4"))

	load := func(extra string) *config.Config {
		t.Helper()
		cfgPath := filepath.Join(dir, "config.yaml")
		body := "library_roots:\n  - " + lib + "\nstate_dir: " + filepath.Join(dir, "state") + "\n" + extra
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	namesTrash := func(p string) bool { return p == trash || strings.HasPrefix(p, trash+string(filepath.Separator)) }

	cfg := load("exclude_paths:\n  - \"**/.Trash-*/**\"\n")
	res := startupDecision(cfg)
	if !res.Start || res.Row != 6 {
		t.Fatalf("an excluded directory the process may not list decided the run: row %d, causes %+v", res.Row, res.Causes)
	}
	for _, n := range res.Notices {
		if (n.Kind == startup.NoticeUnreadable || n.Kind == startup.NoticeListingFailed) && namesTrash(n.Path) {
			t.Errorf("the excluded directory was reported as %s: %+v", n.Kind, n)
		}
	}

	// What a starting daemon writes: the check taken and logged exactly as run and serve take it.
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, code := startupCheck(cfg, log, io.Discard, classifyScope{}); code != 0 {
		t.Fatalf("startupCheck refused: code %d", code)
	}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, trash) {
			t.Errorf("a warn record names the excluded directory: %s", line)
		}
	}

	plain := startupDecision(load(""))
	unreadable := false
	for _, n := range plain.Notices {
		if n.Kind == startup.NoticeUnreadable && n.Path == trash {
			unreadable = true
		}
	}
	if !unreadable {
		t.Fatalf("with no exclude list the directory is not reported unreadable, so this case proves nothing: %+v",
			plain.Notices)
	}
}
