package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/logging"
)

// patternLibrary writes a library whose folders are spelled "Extras" and "4K", and a
// configuration over it with the given patterns. The files hold no video: nothing here
// probes one for what is in it.
func patternLibrary(t *testing.T, extra string) (cfgPath, lib string) {
	t.Helper()
	dir := t.TempDir()
	lib = filepath.Join(dir, "media")
	for _, p := range []string{"Films/One/one.mkv", "Films/One/Extras/making.mkv", "4K/big.mkv", "Home Videos/trip.mkv"} {
		writeCensusFile(t, filepath.Join(lib, p), "not really a video\n")
	}
	cfgPath = filepath.Join(dir, "config.yaml")
	body := "library_roots:\n  - " + lib + "\nstate_dir: " + filepath.Join(dir, "state") + "\nvmaf_enable: false\n" + extra
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	substitute(t, fixedType("ext4"))
	return cfgPath, lib
}

// unmatchedConfig carries one pattern of each kind that names nothing here, and one of each
// kind that does.
const unmatchedConfig = `exclude_paths: ["**/extras", "Home Videos/", "/elsewhere/**"]
include_paths: ["Films/", "4K", "Shows"]
encode_profiles:
  - name: relative
    match: "4K/**"
    crf: 14
  - name: careful
    match: "**/4K/"
    crf: 16
  - name: rest
    match: ""
`

// TestValidate_ListsTheEncodeProfilesAndNamesOneThatSelectsNothing holds `validate` to showing
// the encode profiles at all, each with its match and in the order that decides, and to saying
// which of them can select no file and how to write it instead - with the configuration still
// valid.
func TestValidate_ListsTheEncodeProfilesAndNamesOneThatSelectsNothing(t *testing.T) {
	cfgPath, lib := patternLibrary(t, unmatchedConfig)
	validate := func(cfgPath string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := dispatch([]string{"validate", "--config", cfgPath}, &out, &errOut); code != 0 {
			t.Fatalf("validate exited %d: %s", code, errOut.String())
		}
		return out.String()
	}
	got := validate(cfgPath)
	at := -1
	for _, want := range []string{
		"encode profiles: 3",
		`[0] relative         match "4K/**"`,
		`[1] careful          match "**/4K/"`,
		`[2] rest             match "" (every file)`,
		`warning: encode_profiles[0] (relative) match "4K/**" SELECTS NOTHING: `,
		`write "**/4K/**"`,
	} {
		i := strings.Index(got, want)
		if i < 0 {
			t.Errorf("validate does not print %q:\n%s", want, got)
		} else if i < at {
			t.Errorf("validate prints %q out of order:\n%s", want, got)
		}
		at = max(at, i)
	}
	if n := strings.Count(got, "SELECTS NOTHING"); n != 1 {
		t.Errorf("%d profiles are said to select nothing, want the one that does:\n%s", n, got)
	}

	// With no encode profile there is nothing to list, and the output is what it was.
	bare := filepath.Join(filepath.Dir(cfgPath), "bare.yaml")
	if err := os.WriteFile(bare, []byte("library_roots:\n  - "+lib+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := validate(bare); strings.Contains(got, "encode profiles") || strings.Contains(got, "SELECTS NOTHING") {
		t.Errorf("a configuration with no encode profile is told about one:\n%s", got)
	}
}

// TestPlan_NamesEveryPatternThatMatchedNothing holds the plan to naming each exclude, include
// and profile pattern the library has nothing for, in the document and in the report alike,
// with the folder it missed by its case, and no pattern that matched something.
func TestPlan_NamesEveryPatternThatMatchedNothing(t *testing.T) {
	cfgPath, lib := patternLibrary(t, unmatchedConfig)
	p := planJSON(t, cfgPath)
	var got []string
	for _, u := range p.Unmatched {
		got = append(got, u.Key+" "+u.Pattern)
		if strings.Join(u.Roots, " ") != lib {
			t.Errorf("%s %q is named for the roots %v, want %s", u.Key, u.Pattern, u.Roots, lib)
		}
	}
	want := []string{
		"exclude_paths **/extras",
		"exclude_paths /elsewhere/**",
		"include_paths Shows",
		"encode_profiles[0] (relative) match 4K/**",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the plan names\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(p.Unmatched[0].Hint, `"Films/One/Extras"`) {
		t.Errorf("the plan does not name the folder that differs in case: %q", p.Unmatched[0].Hint)
	}

	report := strings.Join(strings.Fields(planReport(t, cfgPath)), " ")
	for _, u := range p.Unmatched {
		if want := u.Key + ` "` + u.Pattern + `" ` + u.Hint; !strings.Contains(report, strings.TrimSpace(want)) {
			t.Errorf("the written report does not carry %q", want)
		}
	}
	if !strings.Contains(report, "unmatched 4 configured pattern(s)") || !strings.Contains(report, unmatchedNote) {
		t.Errorf("the written report does not say how many there are and what that means:\n%s", report)
	}

	// Every pattern matched: an empty list rather than none, and no explanation of nothing.
	cfgPath, _ = patternLibrary(t, "exclude_paths: [\"**/Extras\"]\n")
	if p := planJSON(t, cfgPath); p.Unmatched == nil || len(p.Unmatched) != 0 {
		t.Errorf("unmatched_patterns = %#v, want an empty list", p.Unmatched)
	}
	if report := planReport(t, cfgPath); strings.Contains(report, "listed here protects nothing") {
		t.Errorf("a report with no such pattern explains one:\n%s", report)
	}
}

// TestStartup_NamesEachUnmatchedPatternOnce holds a run to the same report: one warning per
// pattern when it starts over the whole library, and none twice - a pattern the configuration
// alone gives away is warned about before the walk, by the line that says why.
func TestStartup_NamesEachUnmatchedPatternOnce(t *testing.T) {
	cfgPath, lib := patternLibrary(t, unmatchedConfig)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	start := func(scope classifyScope) string {
		t.Helper()
		var logs bytes.Buffer
		log := logging.To(&logs, "warn")
		logConfigWarnings(cfg, log)
		res, code := startupCheck(cfg, log, io.Discard, scope)
		if code != exitOK {
			t.Fatalf("the start was refused: %+v", res.Causes)
		}
		// The first scan reads the walk's listings, so the report must have left them be.
		if len(res.Entries[filepath.Join(lib, "4K")]) != 1 {
			t.Errorf("the walk's listings did not survive the report: %v", res.Entries)
		}
		return logs.String()
	}
	got := start(classifyScope{})
	for _, pattern := range []string{`pattern=**/extras`, `pattern=/elsewhere/**`, `pattern=Shows`, `pattern=4K/**`} {
		if n := strings.Count(got, pattern); n != 1 {
			t.Errorf("%q is warned about %d times at one start, want once:\n%s", pattern, n, got)
		}
	}
	if !strings.Contains(got, "Films/One/Extras") || !strings.Contains(got, `write \"**/4K/**\"`) {
		t.Errorf("the warnings do not carry what is known of the reason:\n%s", got)
	}
	for _, used := range []string{"Home Videos", "careful", "(rest)", "pattern=Films/"} {
		if strings.Contains(got, used) {
			t.Errorf("%q matched something and is warned about:\n%s", used, got)
		}
	}

	// A run for one file walks no further than that file's root, so it says only what the
	// configuration alone gives away.
	got = start(classifyScope{Root: lib, File: filepath.Join(lib, "4K", "big.mkv")})
	if strings.Contains(got, "matched NOTHING") {
		t.Errorf("a run scoped to one file names patterns it had no chance to match:\n%s", got)
	}
	if n := strings.Count(got, "pattern=4K/**"); n != 1 {
		t.Errorf("a run scoped to one file does not say once that the profile written for it selects nothing:\n%s", got)
	}
}
