package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/scripts/mutation"
)

// report is a runner's report over one file: one mutant per status, on lines 1, 2, 3...
func report(statuses ...string) runnerReport {
	f := runnerFile{FileName: "a.go"}
	for i, s := range statuses {
		f.Mutations = append(f.Mutations, runnerMutant{Line: i + 1, Column: 7, Type: "ARITHMETIC_BASE", Status: s,
			Original: "\treturn a + b\n", Mutated: "\treturn a - b\n", Reason: "why", Detail: "in detail"})
	}
	return runnerReport{Files: []runnerFile{f}}
}

// merged is that report as invokeRunner hands it on, for the package p.
func merged(statuses ...string) runnerReport {
	var into runnerReport
	mergeReport(&into, report(statuses...), "p", mutation.ModeFull, nil)
	return into
}

// A mutant no test reached a verdict on is neither a kill nor a survivor: the run has no score, and
// names it. Every status is listed, so a new one of the runner's is refused and not dropped.
func TestGradeReport_AMutantWithNoVerdictLeavesNoScore(t *testing.T) {
	for _, status := range []string{"NOT VIABLE", "ERRORED", "SKIPPED", "FLAKY", "RUNNABLE", "SOMETHING NEW", ""} {
		for _, mode := range []string{mutation.ModeDiff, mutation.ModeFull} {
			out := filepath.Join(t.TempDir(), "report.json")
			var stdout, stderr strings.Builder
			code := gradeReport(sliceCfg(), merged("KILLED", "KILLED", "KILLED", status), gradeInput{mode: mode, outPath: out}, &stdout, &stderr)
			if code != exitReport {
				t.Errorf("%q in %s mode: exit %d, want %d", status, mode, code, exitReport)
			}
			if !strings.Contains(stderr.String(), "NOT MEASURED") || !strings.Contains(stderr.String(), "p/a.go:4:7 ARITHMETIC_BASE: return a + b => return a - b ["+status+"] why in detail") {
				t.Errorf("%q: the refusal does not name the mutant:\n%s", status, stderr.String())
			}
			rep, err := mutation.ReadReport(out)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Score != nil || rep.Verdict != mutation.VerdictNotMeasured || rep.Mutants.Unjudged != 1 || rep.Mutants.Killed != 3 || rep.Files[0].Unjudged != 1 {
				t.Errorf("%q: report %+v, want no score, not-measured, and one unjudged beside three kills", status, rep)
			}
		}
	}
}

func TestGradeReport_ATimeoutIsInNeitherSideOfTheScore(t *testing.T) {
	out := filepath.Join(t.TempDir(), "report.json")
	var stdout, stderr strings.Builder
	code := gradeReport(sliceCfg(), merged("KILLED", "KILLED", "KILLED", "LIVED", "TIMED OUT", "RUN TIMED OUT", "NOT COVERED"), gradeInput{mode: mutation.ModeFull, outPath: out}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("exit %d, want 0: three of the four mutants that were judged are kills\n%s", code, stderr.String())
	}
	for _, want := range []string{"mutation score 75.00%", "killed 3, lived 1, not covered 1, timed out 2", "p/a.go:4:7 ARITHMETIC_BASE: return a + b => return a - b\n"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("the summary does not say %q:\n%s", want, stdout.String())
		}
	}
	rep, err := mutation.ReadReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Survivors) != 1 || rep.Survivors[0].Line != 4 || rep.Files[0].TimedOut != 2 || rep.Files[0].NotCovered != 1 {
		t.Errorf("report %+v, want the one survivor, two timeouts and one mutant not covered", rep)
	}
}

// Nothing judged is not the same as nothing to judge, and it says which.
func TestGradeReport_ADiffNoTestJudgesSaysNotMeasured(t *testing.T) {
	for _, tc := range []struct {
		statuses []string
		want     string
	}{
		{[]string{"NOT COVERED", "NOT COVERED", "TIMED OUT"}, "NOT MEASURED - no test reached a verdict on any of the 3 mutant(s) of the changed lines: 2 on lines no test runs, 1 timed out"},
		{nil, "no mutant was in scope"},
	} {
		var stdout, stderr strings.Builder
		in := gradeInput{mode: mutation.ModeDiff, outPath: filepath.Join(t.TempDir(), "report.json")}
		if code := gradeReport(sliceCfg(), merged(tc.statuses...), in, &stdout, &stderr); code != exitOK || !strings.Contains(stdout.String(), tc.want) {
			t.Errorf("%v: exit %d, output %q, want 0 and %q", tc.statuses, code, stdout.String(), tc.want)
		}
		in.mode = mutation.ModeFull
		if code := gradeReport(sliceCfg(), merged(tc.statuses...), in, &stdout, &stderr); code != exitReport {
			t.Errorf("%v over the whole domain: exit %d, want %d", tc.statuses, code, exitReport)
		}
	}
}

func TestMutantsWith_AreInFileOrder(t *testing.T) {
	at := func(line, column int) runnerMutant { return runnerMutant{Line: line, Column: column, Status: "LIVED"} }
	rr := runnerReport{Files: []runnerFile{
		{FileName: "b.go", Mutations: []runnerMutant{at(1, 1)}},
		{FileName: "a.go", Mutations: []runnerMutant{at(9, 5), at(9, 2), {Line: 1, Status: "KILLED"}, at(3, 8)}},
	}}
	var got []string
	for _, m := range mutantsWith(rr, lived) {
		got = append(got, mutantLine(m))
	}
	if want := []string{"a.go:3:8", "a.go:9:2", "a.go:9:5", "b.go:1:1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("survivors = %q, want %q", got, want)
	}
}

func TestOneLine_FoldsAndCuts(t *testing.T) {
	if got := oneLine(" a\n\t b "); got != "a b" {
		t.Errorf("oneLine = %q, want it folded onto one line", got)
	}
	if long := strings.Repeat("x", 160); oneLine(long) != long || oneLine(long+"y") != long+"..." {
		t.Error("a line of 160 characters is kept whole, and a longer one is cut there")
	}
}

// gitModule commits files in a new repository, and then again as after leaves them ("" removes one).
func gitModule(t *testing.T, before, after map[string]string) string {
	t.Helper()
	root := t.TempDir()
	commit := func(files map[string]string) {
		for name, body := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if body == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@invalid", "commit", "-q", "--no-verify", "-m", "x"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	commit(before)
	commit(after)
	return root
}

func TestDiffScope_IsTheFilesWithALineToAnswerFor(t *testing.T) {
	root := gitModule(t,
		map[string]string{"p/more.go": "package p\n\nvar a = 1\n", "p/less.go": "package p\n\nvar b = 1\n", "p/gone.go": "package p\n"},
		map[string]string{"p/more.go": "package p\n\nvar a = 1\nvar c = 2\nvar d = 3\n", "p/less.go": "package p\n", "p/gone.go": "", "p/new_test.go": "package p\n"})
	files, changed, err := diffScope(root, "HEAD~1", nil, mutation.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(files, []string{"p/more.go"}) || !reflect.DeepEqual(changed["p/more.go"], []lineRange{{4, 5}}) {
		t.Errorf("scope = %v %v, want only p/more.go and its lines 4 to 5: the others only lost lines", files, changed)
	}
	if _, _, err := diffScope(root, "no-such-ref", nil, mutation.Config{}); err == nil {
		t.Error("a reference that does not resolve was no error")
	}
}

// fakeRunner is a runner that keeps its arguments and its configuration beside itself, answers with
// body and exits with code.
func fakeRunner(t *testing.T, body string, code string) (bin, args, config string) {
	t.Helper()
	dir := t.TempDir()
	bin, args, config = filepath.Join(dir, "runner"), filepath.Join(dir, "args"), filepath.Join(dir, "config")
	script := `#!/bin/sh
echo "$@" >> ` + args + `
while [ $# -gt 0 ]; do
  case "$1" in
    --output) cat > "$2" <<'JSON'
` + body + `
JSON
    ;;
    --config) cp "$2" ` + config + ` ;;
  esac
  shift
done
echo "  KILLED ARITHMETIC_BASE at a.go:1:1"
exit ` + code + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, args, config
}

const runnerSaid = `{"files": [{"file_name": "a.go", "mutations": [
 {"line": 1, "column": 1, "type": "X", "status": "SKIPPED"}, {"line": 2, "column": 1, "type": "X", "status": "KILLED"}]}]}`

func TestInvokeRunner_HandsTheRunnerTheChangeAndAConfigurationItCanRead(t *testing.T) {
	root := sliceModule(t, "[TestGood]")
	if err := os.MkdirAll(filepath.Join(root, "q"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := mutation.ReadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	changed := map[string][]lineRange{"q/a.go": {{2, 2}}}
	for _, tc := range []struct {
		mode    string
		flags   string // what a diff-scoped run adds
		skipped int
	}{
		{mutation.ModeDiff, " --diff main --output-statuses lctkvref ./q", 0},
		{mutation.ModeFull, " ./q", 1},
	} {
		bin, args, config := fakeRunner(t, runnerSaid, "0")
		var stdout, stderr strings.Builder
		rr, code := invokeRunner(root, cfg, bin, "v1", tc.mode, "main", []string{"q"}, nil, changed, filepath.Join(t.TempDir(), "raw.json"), newDiskWatch("", t.TempDir()), &stdout, &stderr)
		if code != exitOK || rr.MutantsKilled != 1 || len(mutantsWith(rr, unjudged)) != tc.skipped {
			t.Errorf("%s: exit %d, killed %d, unjudged %d, want 0, 1 and %d: a mutant off the changed lines is not this change's\n%s",
				tc.mode, code, rr.MutantsKilled, len(mutantsWith(rr, unjudged)), tc.skipped, stderr.String())
		}
		said, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(said), " --exclude-files /"+tc.flags+"\n") {
			t.Errorf("%s: the runner was called with %q, want it to end %q", tc.mode, said, " --exclude-files /"+tc.flags)
		}
		given, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(given), "holdfast-slices") || !strings.Contains(string(given), "efficacy: 70") {
			t.Errorf("%s: the runner's configuration is\n%s\nwant the committed one without holdfast-slices", tc.mode, given)
		}
	}
}

func TestInvokeRunner_OnlyAResultIsAResult(t *testing.T) {
	root := sliceModule(t, "[TestGood]")
	for code, want := range map[string]int{"0": exitOK, "10": exitOK, "19": exitOK, "1": exitRunner, "12": exitRunner, "20": exitRunner} {
		bin, _, _ := fakeRunner(t, runnerSaid, code)
		var stdout, stderr strings.Builder
		_, got := invokeRunner(root, mutation.Config{}, bin, "v1", mutation.ModeFull, "", []string{"p"}, nil, nil, filepath.Join(t.TempDir(), "raw.json"), newDiskWatch("", t.TempDir()), &stdout, &stderr)
		if got != want {
			t.Errorf("a runner that exits %s: gate exit %d, want %d", code, got, want)
		}
	}
}

func TestProgress_CountsWhatWasJudged(t *testing.T) {
	var p progress
	for _, line := range []string{"KILLED X at a.go:1:1", "LIVED X", "TIMED OUT X", "RUN TIMED OUT X", "NOT COVERED X", "NOT VIABLE X", "ERRORED X", "Mutation testing completed"} {
		p.observe(line)
	}
	if seen, k, l, to := p.snapshot(); seen != 7 || k != 1 || l != 1 || to != 2 {
		t.Errorf("seen %d, killed %d, lived %d, timed out %d, want 7, 1, 1 and 2", seen, k, l, to)
	}
}

func TestDiskWatch_RemovesOnlyTheMutantsThatAreJudged(t *testing.T) {
	cache := t.TempDir()
	now := time.Now()
	put := func(name string, size int, age time.Duration) string {
		path := filepath.Join(cache, "0f", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	dependency := put("dependency-d", sweepSize, time.Hour)
	d := newDiskWatch(cache, cache)
	judged := put("judged-d", sweepSize, sweepAge+time.Second)
	kept := map[string]string{
		"what was there before the run": dependency,
		"one that may still be linked":  put("linking-d", sweepSize, sweepAge),
		"a small entry":                 put("small-d", sweepSize-1, time.Hour),
		"an index entry":                put("index-a", sweepSize, time.Hour),
	}
	newDiskWatch("", cache).sweep(now)
	if _, err := os.Stat(judged); err != nil {
		t.Error("a watch that was given no cache removed something from it")
	}
	d.sweep(now)
	if _, err := os.Stat(judged); !os.IsNotExist(err) {
		t.Errorf("a compiled mutant older than %s is still there: %v", sweepAge, err)
	}
	for what, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the sweep removed %s: %v", what, err)
		}
	}
}

func TestRequireRoom_ADiskThatRanLowLeavesNoScore(t *testing.T) {
	d := newDiskWatch("", "/nowhere", t.TempDir())
	if _, _, known := d.lowest(); !known {
		t.Skip("the free disk space cannot be read on this platform")
	}
	for _, tc := range []struct {
		free uint64
		code int
	}{{lowDisk, exitOK}, {lowDisk - 1, exitReport}} {
		d.least = map[string]uint64{d.dirs[0]: tc.free, d.dirs[1]: lowDisk + 1}
		d.look()
		var stdout, stderr strings.Builder
		if code := requireRoom(d, &stdout, &stderr); code != tc.code || !strings.Contains(stdout.String(), " MiB, in /nowhere") {
			t.Errorf("%d bytes free: exit %d and %q, want %d and the directory that came nearest to full", tc.free, code, stdout.String(), tc.code)
		}
		if tc.code != exitOK && !strings.Contains(stderr.String(), "NOT MEASURED. The disk ran low while the mutants were judged: 511 MiB free in /nowhere, where the run needs 512") {
			t.Errorf("the refusal does not say why:\n%s", stderr.String())
		}
	}
	blind := newDiskWatch("", "/nowhere")
	var stdout, stderr strings.Builder
	if code := requireRoom(blind, &stdout, &stderr); code != exitOK || !strings.Contains(stdout.String(), "cannot be read") {
		t.Errorf("a watch that sees nothing: exit %d and %q, want 0 and the reason", code, stdout.String())
	}
}
