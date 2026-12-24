// Command mutation-gate runs the pinned mutation runner over this module's mutation
// domain, decides the result against the committed floor, and tells a human when the
// scheduled run goes red (testing T5).
//
// Coverage proves that a line EXECUTED. It says nothing about whether anything asserted
// on it, and this is the repository whose whole safety property is that a source file is
// not destroyed until its replacement is provably faithful. A mutation score answers the
// other question: deliberate faults are introduced into the domain one at a time, the
// suite is re-run, and the score is the percentage of them the suite noticed.
//
// The floor is applied to EFFICACY, KILLED / (KILLED + LIVED) - the faults the suite ran
// and caught, out of the faults it ran. It is NOT applied to mutant coverage,
// (KILLED + LIVED) / (KILLED + LIVED + NOT_COVERED), which measures reach and is what the
// line-coverage figure already claims.
//
// The figure is computed HERE from the runner's own mutant counts rather than taken from
// the percentage the runner prints, so the definition the floor is applied to lives in
// this repository. The runner's figure is read as well and a disagreement is RED: a
// runner that changed what it means by efficacy must not be able to move this gate by
// changing a number nobody re-derives.
//
// Exit codes are distinct per failure mode (pinning P7); scripts/mutation.sh propagates
// them and its header lists them.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NSchatz/holdfast/scripts/mutation"
)

// Exit codes. Each names one failure, so a caller can tell "the suite is not asserting
// enough" from "the gate could not run at all" without reading the message.
const (
	exitOK            = 0
	exitUsage         = 2
	exitBelowFloor    = 3
	exitRunner        = 4 // the pinned runner could not be obtained, or could not execute
	exitReport        = 5 // the runner ran but its report cannot be believed
	exitConfig        = 6 // the committed configuration could not be read
	exitDiffReference = 7 // the diff reference could not be resolved to a merge base
	exitNotify        = 8 // the tracking issue could not be opened or updated
	exitBaseline      = 9 // the domain's own suite is red, so nothing can be measured
)

// heartbeat is how often a run says it is still working (observability O5). The unscoped
// run re-runs a package's suite once per mutant and can take hours; a run that goes
// silent under a supervisor is a run that gets killed and reported as a gate failure.
const heartbeat = 30 * time.Second

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func usage(w io.Writer) {
	fmt.Fprint(w, `mutation-gate - run the pinned mutation runner and apply the committed floor

  mutation-gate run    --root <dir> --mode diff|full [--ref <git ref>]
                       --runner-version <vX.Y.Z> --out <report.json> [--sweep-cache]
  mutation-gate grade  --root <dir> --mode diff|full [--ref <git ref>]
                       --raw <runner report.json> --out <report.json>
                       [--runner-version <vX.Y.Z>]
  mutation-gate notify --root <dir> --repo <owner/name> --assignee <login>
                       --run-url <url> [--report <report.json>] [--failure <text>]
                       [--api <base url>]
  mutation-gate slice  --root <dir> --package <internal/engine> [--race] [--lanes N]

  run     obtains the runner, mutates the domain (diff mode: only the files in it that
          the change touched), writes the machine-readable report, applies the floor.
  grade   applies the floor to a runner report that already exists. This is the same
          decision run makes; it is reachable on its own so the self-test can put a
          report below the floor in front of it and prove the gate still bites.
  notify  opens or updates the ONE tracking issue for a red scheduled run.
  slice   runs a slice's named tests once and mutates nothing: pr.yml's engine-fast job.
          Red unless every named test exists, ran and passed.

exit: 0 ok · 2 bad invocation · 3 below the floor · 4 runner unobtainable or unable to
run · 5 unusable report · 6 unreadable configuration · 7 unresolvable diff reference ·
8 the tracking issue could not be opened or updated · 9 the domain's suite is red
`)
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "grade":
		return cmdGrade(args[1:], stdout, stderr)
	case "notify":
		return cmdNotify(args[1:], stdout, stderr)
	case "slice":
		return cmdSlice(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		usage(stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "mutation-gate: unknown subcommand %q\n", args[0])
		usage(stderr)
		return exitUsage
	}
}

// --- the runner's own report -------------------------------------------------------

type runnerReport struct {
	GoModule          string       `json:"go_module"`
	TestEfficacy      *float64     `json:"test_efficacy"`
	MutationsCoverage *float64     `json:"mutations_coverage"`
	MutantsTotal      int          `json:"mutants_total"`
	MutantsKilled     int          `json:"mutants_killed"`
	MutantsLived      int          `json:"mutants_lived"`
	MutantsNotCovered int          `json:"mutants_not_covered"`
	MutantsTimedOut   int          `json:"mutants_timed_out"`
	ElapsedTime       float64      `json:"elapsed_time"`
	Files             []runnerFile `json:"files"`
}

type runnerFile struct {
	FileName  string         `json:"file_name"`
	Mutations []runnerMutant `json:"mutations"`
}

type runnerMutant struct {
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	Original string `json:"original"`
	Mutated  string `json:"mutated"`
	Reason   string `json:"reason"`
	Detail   string `json:"reason_detail"`
}

// verdict is what a mutant's status says about the tests.
type verdict int

const (
	killed verdict = iota
	lived
	notCovered
	timedOut
	// unjudged is every other status, one the gate has never heard of included: the build
	// failed, the test binary was ended by a signal, a comment told the runner to skip it. No
	// test failed on that mutant, so it is not caught, and no run of the tests passed, so it is
	// not missed either.
	unjudged
)

func (m runnerMutant) verdict() verdict {
	switch m.Status {
	case "KILLED":
		return killed
	case "LIVED":
		return lived
	case "NOT COVERED":
		return notCovered
	case "TIMED OUT", "RUN TIMED OUT":
		return timedOut
	default:
		return unjudged
	}
}

func readRunnerReport(path string) (runnerReport, error) {
	var rr runnerReport
	b, err := os.ReadFile(path)
	if err != nil {
		return rr, fmt.Errorf("read the runner's report %s: %w", path, err)
	}
	if len(b) == 0 {
		return rr, fmt.Errorf("the runner's report %s is empty - it did not measure anything", path)
	}
	if err := json.Unmarshal(b, &rr); err != nil {
		return rr, fmt.Errorf("parse the runner's report %s: %w", path, err)
	}
	return rr, nil
}

// --- grading ------------------------------------------------------------------------

type gradeInput struct {
	root      string
	mode      string
	ref       string
	rawPath   string
	outPath   string
	runnerVer string
	scoped    []string // the in-domain files the diff touched; empty in full mode
}

// grade reads a runner report off disk and applies the floor. The self-test drives this
// path directly with a fabricated report, so what it defeats is what runs in CI.
func grade(in gradeInput, stdout, stderr io.Writer) int {
	cfg, err := mutation.ReadConfig(in.root)
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
		return exitConfig
	}
	rr, err := readRunnerReport(in.rawPath)
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
		fmt.Fprintf(stderr, "       A report that cannot be read is not a clean run, and no score is being reported in its place.\n")
		return exitReport
	}
	return gradeReport(cfg, rr, in, stdout, stderr)
}

// gradeReport applies the floor to the mutant counts and writes the machine-readable
// report. It is the whole decision, and both routes into the gate come through it.
func gradeReport(cfg mutation.Config, rr runnerReport, in gradeInput, stdout, stderr io.Writer) int {
	floor := cfg.Floor()

	rep := mutation.Report{
		Mode:        in.mode,
		DiffRef:     in.ref,
		InScope:     true,
		ScopedFiles: in.scoped,
		Floor:       floor,
		Mutants: mutation.MutantCounts{
			Total:      rr.MutantsTotal,
			Killed:     rr.MutantsKilled,
			Lived:      rr.MutantsLived,
			NotCovered: rr.MutantsNotCovered,
			TimedOut:   rr.MutantsTimedOut,
		},
		Runner: mutation.RunnerInfo{
			Module:                    mutation.RunnerModule,
			Version:                   in.runnerVer,
			ReportedEfficacy:          rr.TestEfficacy,
			ReportedMutationsCoverage: rr.MutationsCoverage,
		},
		Files:     fileReports(rr),
		Survivors: mutantsWith(rr, lived),
		Unjudged:  mutantsWith(rr, unjudged),
		Domain: mutation.Domain{
			Config:       mutation.ConfigName,
			ExcludeFiles: cfg.ExcludeFiles(),
			SliceFiles:   cfg.SliceFiles(),
		},
	}
	rep.Mutants.Unjudged = len(rep.Unjudged)
	rep.Slices = sliceReports(cfg, rep.Files, floor)

	if len(rep.Unjudged) > 0 {
		rep.Verdict = mutation.VerdictNotMeasured
		if err := mutation.WriteReport(in.outPath, rep); err != nil {
			fmt.Fprintf(stderr, "::error::mutation gate: could not write %s: %v\n", in.outPath, err)
			return exitReport
		}
		fmt.Fprintf(stderr, "::error::mutation gate: NOT MEASURED. No test reached a verdict on %d mutant(s), so no score is being reported:\n", len(rep.Unjudged))
		for _, m := range rep.Unjudged {
			fmt.Fprintf(stderr, "       %s\n", mutantLine(m))
		}
		fmt.Fprintf(stderr, "       A build that failed or a test ended by a signal is the machine and not the tests, a disk or a memory that ran full most often: it is neither a kill nor a survivor. A mutant a source comment skips is an exclusion, and %s is the one place for those.\n", mutation.ConfigName)
		return exitReport
	}

	ran := rr.MutantsKilled + rr.MutantsLived
	if ran == 0 {
		// Nothing was RUN. In diff mode that is the ordinary case of a change the runner
		// found no mutable construct in, and the answer is a null score and a pass. In
		// full mode it means the whole domain produced no runnable mutant, which is a
		// gate that measured nothing and must not report green.
		rep.Score = nil
		rep.Verdict = mutation.VerdictNoMutants
		if err := mutation.WriteReport(in.outPath, rep); err != nil {
			fmt.Fprintf(stderr, "::error::mutation gate: could not write %s: %v\n", in.outPath, err)
			return exitReport
		}
		if in.mode == mutation.ModeFull {
			fmt.Fprintf(stderr, "::error::mutation gate: the runner ran over the whole domain and produced NO runnable mutant (killed 0, lived 0, not covered %d). The gate measured nothing; refusing to report that as a pass.\n", rr.MutantsNotCovered)
			return exitReport
		}
		if out := rr.MutantsNotCovered + rr.MutantsTimedOut; out > 0 {
			fmt.Fprintf(stdout, "mutation gate: NOT MEASURED - no test reached a verdict on any of the %d mutant(s) of the changed lines: %d on lines no test runs, %d timed out. The floor is about the mutants that were run, so this passes. Report: %s\n",
				out, rr.MutantsNotCovered, rr.MutantsTimedOut, in.outPath)
			return exitOK
		}
		fmt.Fprintf(stdout, "mutation gate: no mutant was in scope - the changed lines inside the domain carry no mutable construct. Report: %s\n", in.outPath)
		return exitOK
	}

	score := 100 * float64(rr.MutantsKilled) / float64(ran)
	rep.Score = &score

	// The runner's own percentage must agree with the definition the floor is applied to.
	// It comes out of the same report, so this costs nothing and closes the route where
	// the runner's meaning of efficacy moves and this gate never notices.
	if rr.TestEfficacy != nil && math.Abs(*rr.TestEfficacy-score) > 0.05 {
		fmt.Fprintf(stderr, "::error::mutation gate: the runner reports efficacy %.2f%% but KILLED/(KILLED+LIVED) over the same counts is %.2f%% (killed %d, lived %d). The figure the floor is applied to is the second one, and a runner whose own figure no longer means that cannot be graded against this floor.\n", *rr.TestEfficacy, score, rr.MutantsKilled, rr.MutantsLived)
		return exitReport
	}

	domainBelow := score+1e-9 < floor
	if domainBelow {
		rep.Verdict = mutation.VerdictBelowFloor
	} else {
		rep.Verdict = mutation.VerdictPass
	}
	var lowSlices []mutation.SliceReport
	for _, sr := range rep.Slices {
		if sr.Verdict == mutation.VerdictBelowFloor {
			lowSlices = append(lowSlices, sr)
		}
	}
	if len(lowSlices) > 0 {
		rep.Verdict = mutation.VerdictBelowFloor
	}
	if err := mutation.WriteReport(in.outPath, rep); err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not write %s: %v\n", in.outPath, err)
		return exitReport
	}

	printSummary(stdout, rep, in.outPath)
	// Each slice is graded on its own as well, so a weak slice cannot hide inside a
	// strong domain.
	for _, sr := range lowSlices {
		fmt.Fprintf(stderr, "::error::mutation score %.2f%% of the %s SLICE is BELOW the floor of %.2f%% (%s mode), whatever the domain scored. %d of the %d mutants its named tests RAN survived them. The floor holds for every slice on its own; the remedy is an assertion that kills a survivor - %s names the slice's tests and %s says why.\n",
			*sr.Score, sr.Package, floor, rep.Mode, sr.Lived, sr.Killed+sr.Lived, mutation.ConfigName, mutation.DocName)
	}
	if domainBelow {
		fmt.Fprintf(stderr, "::error::mutation score %.2f%% is BELOW the floor of %.2f%% (%s mode). %d of the %d mutants the suite RAN survived it: those lines execute under test and nothing asserts on what the mutation changed. The remedy is an assertion that kills a survivor, never a lower floor - %s owns the figure and %s says why.\n",
			score, floor, rep.Mode, rr.MutantsLived, ran, mutation.ConfigName, mutation.DocName)
	}
	if domainBelow || len(lowSlices) > 0 {
		return exitBelowFloor
	}
	return exitOK
}

// sliceReports folds the per-file counts of each slice's files into that slice's own
// figure and verdict.
func sliceReports(cfg mutation.Config, files []mutation.FileReport, floor float64) []mutation.SliceReport {
	out := make([]mutation.SliceReport, 0, len(cfg.Slices))
	for _, s := range cfg.Slices {
		sr := mutation.SliceReport{Package: s.Package, Verdict: mutation.VerdictNoMutants}
		for _, f := range files {
			if !s.HasFile(f.FileName) {
				continue
			}
			sr.Killed += f.Killed
			sr.Lived += f.Lived
			sr.NotCovered += f.NotCovered
			sr.TimedOut += f.TimedOut
			sr.Unjudged += f.Unjudged
		}
		if ran := sr.Killed + sr.Lived; ran > 0 {
			score := 100 * float64(sr.Killed) / float64(ran)
			sr.Score = &score
			sr.Verdict = mutation.VerdictPass
			if score+1e-9 < floor {
				sr.Verdict = mutation.VerdictBelowFloor
			}
		}
		out = append(out, sr)
	}
	return out
}

func printSummary(w io.Writer, rep mutation.Report, outPath string) {
	score := "null"
	if rep.Score != nil {
		score = fmt.Sprintf("%.2f%%", *rep.Score)
	}
	fmt.Fprintf(w, "mutation score %s against a floor of %.2f%% (%s mode)\n", score, rep.Floor, rep.Mode)
	fmt.Fprintf(w, "  killed %d, lived %d, not covered %d, timed out %d, files mutated %d\n",
		rep.Mutants.Killed, rep.Mutants.Lived, rep.Mutants.NotCovered, rep.Mutants.TimedOut, len(rep.Files))
	if rep.Mutants.TimedOut > 0 {
		fmt.Fprintf(w, "  note: %d mutant(s) TIMED OUT and are in neither figure. A run with many of those measured the machine as much as the suite; %s carries the timeout budget.\n", rep.Mutants.TimedOut, mutation.ConfigName)
	}
	for _, sr := range rep.Slices {
		score := "null"
		if sr.Score != nil {
			score = fmt.Sprintf("%.2f%%", *sr.Score)
		}
		fmt.Fprintf(w, "  slice %s: score %s - killed %d, lived %d, not covered %d, timed out %d\n",
			sr.Package, score, sr.Killed, sr.Lived, sr.NotCovered, sr.TimedOut)
	}
	if len(rep.Survivors) > 0 {
		fmt.Fprintf(w, "  survivors, each a fault the tests ran past:\n")
	}
	for _, m := range rep.Survivors {
		fmt.Fprintf(w, "    %s\n", mutantLine(m))
	}
	fmt.Fprintf(w, "  report: %s\n", outPath)
}

// mutantLine is one mutant on one line: where it is, what it is, and what it changed or why it
// has no verdict.
func mutantLine(m mutation.Mutant) string {
	line := fmt.Sprintf("%s:%d:%d %s", m.FileName, m.Line, m.Column, m.Type)
	if m.Mutated != "" {
		line += fmt.Sprintf(": %s => %s", m.Original, m.Mutated)
	}
	if m.Status != "LIVED" {
		line += fmt.Sprintf(" [%s] %s", m.Status, m.Reason)
	}
	return strings.TrimSpace(line)
}

// mutantsWith lists the mutants that ended with the verdict, by file and position.
func mutantsWith(rr runnerReport, want verdict) []mutation.Mutant {
	var out []mutation.Mutant
	for _, f := range rr.Files {
		for _, m := range f.Mutations {
			if m.verdict() != want {
				continue
			}
			out = append(out, mutation.Mutant{
				FileName: f.FileName, Line: m.Line, Column: m.Column, Type: m.Type, Status: m.Status,
				Original: oneLine(m.Original), Mutated: oneLine(m.Mutated),
				Reason: oneLine(m.Reason + " " + m.Detail),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return cmp.Or(cmp.Compare(a.FileName, b.FileName), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column)) < 0
	})
	return out
}

// oneLine folds code or a tool's output onto one line of a length a log can carry.
func oneLine(s string) string {
	const most = 160
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > most {
		return string(r[:most]) + "..."
	}
	return string(r)
}

func fileReports(rr runnerReport) []mutation.FileReport {
	out := make([]mutation.FileReport, 0, len(rr.Files))
	for _, f := range rr.Files {
		fr := mutation.FileReport{FileName: f.FileName}
		for _, m := range f.Mutations {
			switch m.verdict() {
			case killed:
				fr.Killed++
			case lived:
				fr.Lived++
			case notCovered:
				fr.NotCovered++
			case timedOut:
				fr.TimedOut++
			case unjudged:
				fr.Unjudged++
			}
		}
		out = append(out, fr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FileName < out[j].FileName })
	return out
}

// --- subcommands --------------------------------------------------------------------

func cmdGrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("grade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the module root holding "+mutation.ConfigName)
	mode := fs.String("mode", "", "diff or full")
	ref := fs.String("ref", "", "the git reference a diff-scoped run was taken against")
	raw := fs.String("raw", "", "the runner's own JSON report")
	out := fs.String("out", "", "where to write the machine-readable report")
	version := fs.String("runner-version", "", "the pinned runner version this report came from")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *mode != mutation.ModeDiff && *mode != mutation.ModeFull {
		fmt.Fprintf(stderr, "mutation-gate grade: --mode must be %q or %q\n", mutation.ModeDiff, mutation.ModeFull)
		return exitUsage
	}
	if *raw == "" || *out == "" {
		fmt.Fprintf(stderr, "mutation-gate grade: --raw and --out are both required\n")
		return exitUsage
	}
	return grade(gradeInput{
		root: *root, mode: *mode, ref: *ref, rawPath: *raw, outPath: *out, runnerVer: *version,
	}, stdout, stderr)
}

func cmdRun(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the module root holding "+mutation.ConfigName)
	mode := fs.String("mode", "", "diff or full")
	ref := fs.String("ref", "", "the git reference to take the diff scope against (diff mode)")
	version := fs.String("runner-version", "", "the pinned runner version; the Makefile owns it")
	out := fs.String("out", "", "where to write the machine-readable report")
	sweep := fs.Bool("sweep-cache", false, "remove each compiled mutant from the Go build cache once it is judged; only for a cache nothing else is using")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	switch {
	case *mode != mutation.ModeDiff && *mode != mutation.ModeFull:
		fmt.Fprintf(stderr, "mutation-gate run: --mode must be %q or %q\n", mutation.ModeDiff, mutation.ModeFull)
		return exitUsage
	case *mode == mutation.ModeDiff && *ref == "":
		fmt.Fprintf(stderr, "mutation-gate run: --mode diff needs the --ref it scopes against\n")
		return exitUsage
	case *version == "":
		fmt.Fprintf(stderr, "mutation-gate run: --runner-version is required; the Makefile owns the pin\n")
		return exitUsage
	case *out == "":
		fmt.Fprintf(stderr, "mutation-gate run: --out is required\n")
		return exitUsage
	}

	absRoot, err := filepath.Abs(*root)
	if err != nil {
		fmt.Fprintf(stderr, "mutation-gate run: %v\n", err)
		return exitUsage
	}

	cfg, err := mutation.ReadConfig(absRoot)
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
		return exitConfig
	}
	excludes, err := compileExcludes(cfg.ExcludeFiles())
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
		return exitConfig
	}

	var scoped []string
	var changed map[string][]lineRange
	if *mode == mutation.ModeDiff {
		scoped, changed, err = diffScope(absRoot, *ref, excludes, cfg)
		if err != nil {
			fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
			fmt.Fprintf(stderr, "       A diff-scoped run cannot decide what changed without it. In a pull request that reference is the base branch, and resolving it needs the full history (actions/checkout with fetch-depth: 0).\n")
			return exitDiffReference
		}
		if len(scoped) == 0 {
			rep := mutation.Report{
				Mode: *mode, DiffRef: *ref, InScope: false, ScopedFiles: []string{},
				Floor: cfg.Floor(), Score: nil, Verdict: mutation.VerdictNoMutants,
				Runner: mutation.RunnerInfo{Module: mutation.RunnerModule, Version: *version},
				Domain: mutation.Domain{Config: mutation.ConfigName, ExcludeFiles: cfg.ExcludeFiles(), SliceFiles: cfg.SliceFiles()},
			}
			if err := mutation.WriteReport(*out, rep); err != nil {
				fmt.Fprintf(stderr, "::error::mutation gate: could not write %s: %v\n", *out, err)
				return exitReport
			}
			fmt.Fprintf(stdout, "mutation gate: NO MUTANT IN SCOPE - this change adds no line to a Go file inside the mutation domain, measured against %s. Nothing to mutate is not a score of zero, so this passes. Report: %s\n", *ref, *out)
			return exitOK
		}
		fmt.Fprintf(stdout, "mutation gate: %d file(s) inside the mutation domain changed against %s:\n", len(scoped), *ref)
		for _, f := range scoped {
			fmt.Fprintf(stdout, "  %s\n", f)
		}
	}

	// WHICH PACKAGES the runner is pointed at is derived from the same exclusion list, so
	// the domain has one definition. It matters that this is a list rather than "the
	// module": the runner gathers coverage for whatever it is given, and handed the module
	// root it would run the suites the exclusion list exists to keep out - the real encodes
	// behind the verify gate among them.
	pkgs, err := domainPackages(absRoot, excludes, cfg, scoped, *mode)
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
		return exitConfig
	}
	if len(pkgs) == 0 {
		fmt.Fprintf(stderr, "::error::mutation gate: the mutation domain is EMPTY - every package in the module matches an exclusion in %s. A gate with nothing to mutate measures nothing.\n", mutation.ConfigName)
		return exitConfig
	}

	if code := requireGreenSuite(absRoot, cfg, pkgs, stdout, stderr); code != exitOK {
		return code
	}

	runnerBin, code := obtainRunner(absRoot, *version, stdout, stderr)
	if code != exitOK {
		return code
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(runnerBin)) }()

	goCache, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not ask go for its build cache: %v\n", err)
		return exitRunner
	}
	cache := strings.TrimSpace(string(goCache))
	mine := ""
	if *sweep {
		mine = cache
	}
	disk := newDiskWatch(mine, os.TempDir(), cache)

	rawPath := filepath.Join(filepath.Dir(mustAbs(*out)), "mutation-runner-report.json")
	rr, code := invokeRunner(absRoot, cfg, runnerBin, *version, *mode, *ref, pkgs, scoped, changed, rawPath, disk, stdout, stderr)
	if code != exitOK {
		return code
	}
	if code := requireRoom(disk, stdout, stderr); code != exitOK {
		return code
	}

	return gradeReport(cfg, rr, gradeInput{
		root: absRoot, mode: *mode, ref: *ref, rawPath: rawPath, outPath: *out,
		runnerVer: *version, scoped: scoped,
	}, stdout, stderr)
}

// requireRoom refuses the verdicts of a run whose disk ran low. The gate cannot tell a test that
// failed on the mutant from one that failed on a full disk.
func requireRoom(disk *diskWatch, stdout, stderr io.Writer) int {
	dir, free, known := disk.lowest()
	if !known {
		fmt.Fprintf(stdout, "  the free disk space cannot be read on this platform, so a disk that ran full would not be noticed\n")
		return exitOK
	}
	fmt.Fprintf(stdout, "  the least free disk space was %d MiB, in %s\n", free>>20, dir)
	if free < lowDisk {
		fmt.Fprintf(stderr, "::error::mutation gate: NOT MEASURED. The disk ran low while the mutants were judged: %d MiB free in %s, where the run needs %d. A test that cannot write its file fails, and a failed test counts as a kill, so no score is being reported.\n",
			free>>20, dir, uint64(lowDisk)>>20)
		return exitReport
	}
	return exitOK
}

// domainPackages lists the package directories the runner may be pointed at: every
// package in the module whose path is not covered by the exclusion list. In diff mode it
// is narrowed again to the packages the changed files are in.
func domainPackages(root string, excludes []*regexp.Regexp, cfg mutation.Config, scoped []string, mode string) ([]string, error) {
	list := exec.Command("go", "list", "-f", "{{.Dir}}", "./...")
	list.Dir = root
	out, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("could not list this module's packages: %w", err)
	}
	wanted := map[string]bool{}
	if mode == mutation.ModeDiff {
		for _, f := range scoped {
			wanted[filepath.Dir(f)] = true
		}
	}
	var pkgs []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		dir := strings.TrimSpace(line)
		if dir == "" {
			continue
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		// The exclusion patterns are written against file paths, so a package is matched
		// as the prefix its files share.
		// A sliced package is excluded and comes back in: its slice decides which of
		// its files are mutated and which of its tests judge them.
		if _, sliced := cfg.SliceFor(filepath.ToSlash(rel)); excluded(rel+"/", excludes) && !sliced {
			continue
		}
		if mode == mutation.ModeDiff && !wanted[rel] {
			continue
		}
		pkgs = append(pkgs, rel)
	}
	sort.Strings(pkgs)
	return pkgs, nil
}

func mustAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

func compileExcludes(patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("%s: exclude-files pattern %q does not compile: %w", mutation.ConfigName, p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// inSlice reports whether a module-relative file is one a slice brings back into the
// domain.
func inSlice(cfg mutation.Config, rel string) bool {
	s, ok := cfg.SliceFor(filepath.ToSlash(filepath.Dir(rel)))
	return ok && s.HasFile(filepath.ToSlash(rel))
}

func excluded(path string, res []*regexp.Regexp) bool {
	for _, re := range res {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

// scopeFiles returns the Go files inside the mutation domain that differ from the merge
// base with ref, sorted. Test files are not in the domain: the runner does not mutate
// them, and a change that touches only tests has nothing to mutate.
func scopeFiles(root, ref string, excludes []*regexp.Regexp, cfg mutation.Config) ([]string, error) {
	base, err := git(root, "merge-base", "HEAD", ref)
	if err != nil {
		return nil, fmt.Errorf("could not resolve a merge base between HEAD and %q: %w", ref, err)
	}
	base = strings.TrimSpace(base)
	changed, err := git(root, "diff", "--name-only", base, "--")
	if err != nil {
		return nil, fmt.Errorf("could not list the files changed since %s (%s): %w", ref, base, err)
	}
	var out []string
	for _, line := range strings.Split(changed, "\n") {
		f := strings.TrimSpace(line)
		switch {
		case f == "", !strings.HasSuffix(f, ".go"), strings.HasSuffix(f, "_test.go"):
			continue
		case excluded(f, excludes) && !inSlice(cfg, f):
			continue
		}
		out = append(out, f)
	}
	sort.Strings(out)
	return out, nil
}

// diffScope returns the files a diff-scoped run mutates and the lines of each it answers for. A
// file the change only took lines out of has none left to answer for.
func diffScope(root, ref string, excludes []*regexp.Regexp, cfg mutation.Config) ([]string, map[string][]lineRange, error) {
	files, err := scopeFiles(root, ref, excludes, cfg)
	if err != nil {
		return nil, nil, err
	}
	changed, err := changedLines(root, ref, files)
	if err != nil {
		return nil, nil, err
	}
	var scoped []string
	for _, f := range files {
		if len(changed[f]) > 0 {
			scoped = append(scoped, f)
		}
	}
	return scoped, changed, nil
}

// lineRange is a span of lines in a file, as the merge base sees it changed.
type lineRange struct{ from, to int }

// changedLines returns, per changed file, the lines that differ from the merge base with
// ref. It is what makes a diff-scoped run a statement about THIS change: a mutant on a
// line the change did not touch is not this pull request's to answer for.
//
// The runner is given the same reference and runs only the mutants on those lines. Which of them
// COUNT is decided here, on its report: a mutant the runner skipped and this gate calls changed is
// one nobody judged, and reds the run.
func changedLines(root, ref string, files []string) (map[string][]lineRange, error) {
	base, err := git(root, "merge-base", "HEAD", ref)
	if err != nil {
		return nil, fmt.Errorf("could not resolve a merge base between HEAD and %q: %w", ref, err)
	}
	base = strings.TrimSpace(base)
	out := map[string][]lineRange{}
	for _, f := range files {
		patch, err := git(root, "diff", "-U0", base, "--", f)
		if err != nil {
			return nil, fmt.Errorf("could not read the changed lines of %s: %w", f, err)
		}
		for _, line := range strings.Split(patch, "\n") {
			if !strings.HasPrefix(line, "@@") {
				continue
			}
			r, ok := parseHunk(line)
			if ok {
				out[f] = append(out[f], r)
			}
		}
	}
	return out, nil
}

var hunkRe = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,([0-9]+))? @@`)

func parseHunk(line string) (lineRange, bool) {
	m := hunkRe.FindStringSubmatch(line)
	if m == nil {
		return lineRange{}, false
	}
	start, err := strconv.Atoi(m[1])
	if err != nil {
		return lineRange{}, false
	}
	count := 1
	if m[2] != "" {
		count, err = strconv.Atoi(m[2])
		if err != nil {
			return lineRange{}, false
		}
	}
	if count == 0 {
		// A pure deletion adds no line to answer for.
		return lineRange{}, false
	}
	return lineRange{from: start, to: start + count - 1}, true
}

func inRanges(line int, ranges []lineRange) bool {
	for _, r := range ranges {
		if line >= r.from && line <= r.to {
			return true
		}
	}
	return false
}

func git(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// requireGreenSuite refuses to measure a domain whose tests are already failing.
//
// This is the cheapest way a mutation gate can go silently green, and it is not a
// hypothetical: a mutant is judged KILLED when the package's test command FAILS, so on a
// tree where that command already fails - a red test, a package that does not compile -
// every single mutant is judged caught and the run reports a perfect score it never
// measured. The suites in the domain are the fast ones by construction, so asking them
// first costs seconds and removes the whole failure mode.
func requireGreenSuite(root string, cfg mutation.Config, pkgs []string, stdout, stderr io.Writer) int {
	var plain []string
	var sliced []mutation.Slice
	for _, p := range pkgs {
		if s, ok := cfg.SliceFor(p); ok {
			sliced = append(sliced, s)
			continue
		}
		plain = append(plain, p)
	}
	if len(plain) > 0 {
		args := append([]string{"test", "-count=1"}, packagePatterns(plain)...)
		fmt.Fprintf(stdout, "mutation gate: the domain's own suite must be green before anything is mutated (go %s)\n", strings.Join(args[:2], " "))
		if code := goTestGreen(root, args, nil, stderr); code != exitOK {
			return code
		}
		fmt.Fprintf(stdout, "  the domain's suite is green across %d package(s)\n", len(plain))
	}
	for _, s := range sliced {
		if code := requireSliceTests(root, s, stdout, stderr); code != exitOK {
			return code
		}
	}
	return exitOK
}

// requireSliceTests proves a slice's named tests EXIST and are GREEN, and prints what each
// one costs, because a mutant re-runs all of them.
//
// Existence is checked against the package's own test list. A slice that names a test
// that was renamed or deleted would otherwise run one test fewer than it says, silently,
// and the mutants only that test killed would start to LIVE with no change to the slice.
func requireSliceTests(root string, s mutation.Slice, stdout, stderr io.Writer) int {
	pattern := s.RunPattern()
	pkg := "./" + s.Package
	fmt.Fprintf(stdout, "mutation gate: the %s slice mutates %d file(s) against %d named test(s) (go test -run '%s')\n",
		s.Package, len(s.Files), len(s.Tests), pattern)

	for _, f := range s.Files {
		if _, err := os.Stat(filepath.Join(root, s.Package, f)); err != nil {
			fmt.Fprintf(stderr, "::error::mutation gate: the %s slice in %s names the file %s, which does not exist (%v). A slice that mutates a file that is gone measures nothing for it.\n",
				s.Package, mutation.ConfigName, f, err)
			return exitConfig
		}
	}

	if code := requireSliceNames(root, s, nil, stderr); code != exitOK {
		return code
	}

	args := []string{"test", "-count=1", "-v", "-run", pattern, pkg}
	var out strings.Builder
	if code := goTestGreen(root, args, &out, stderr); code != exitOK {
		return code
	}
	// What each named test costs, so a slow one that crept in is visible: every mutant of
	// the slice pays for every one of them.
	for _, line := range strings.Split(out.String(), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "--- PASS: ") && !strings.HasPrefix(line, " ") || strings.HasPrefix(t, "ok ") {
			fmt.Fprintf(stdout, "  %s\n", t)
		}
	}
	fmt.Fprintf(stdout, "  the %s slice's %d named test(s) are green\n", s.Package, len(s.Tests))
	return exitOK
}

// requireSliceNames refuses a slice that names a test its package does not have. flags are
// the build flags of the run that follows, so the listing builds the same binary.
func requireSliceNames(root string, s mutation.Slice, flags []string, stderr io.Writer) int {
	args := append(append([]string{"test"}, flags...), "-list", s.RunPattern(), "./"+s.Package)
	list := exec.Command("go", args...)
	list.Dir = root
	var lbuf strings.Builder
	list.Stdout = &lbuf
	list.Stderr = &lbuf
	if err := list.Run(); err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not list the tests of %s for its slice: %v\n", s.Package, err)
		for _, line := range strings.Split(strings.TrimRight(lbuf.String(), "\n"), "\n") {
			fmt.Fprintf(stderr, "       %s\n", line)
		}
		return exitBaseline
	}
	found := map[string]bool{}
	for _, line := range strings.Split(lbuf.String(), "\n") {
		found[strings.TrimSpace(line)] = true
	}
	var missing []string
	for _, t := range s.Tests {
		if !found[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(stderr, "::error::mutation gate: the %s slice in %s names %d test(s) that %s does not have: %s\n",
			s.Package, mutation.ConfigName, len(missing), s.Package, strings.Join(missing, " "))
		fmt.Fprintf(stderr, "       A renamed or deleted test would make the slice run fewer tests than it says, and the mutants only that test killed would start to LIVE. Name the test as it is now.\n")
		return exitConfig
	}
	return exitOK
}

// goTestGreen runs one `go test` and returns exitOK when it passed. On a failure it says
// why and stops the gate: a mutant is judged by whether the tests FAIL, so on a tree where
// they already fail every mutant is judged caught.
func goTestGreen(root string, args []string, keep *strings.Builder, stderr io.Writer) int {
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var buf strings.Builder
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if keep != nil {
		keep.WriteString(buf.String())
	}
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: THE DOMAIN'S OWN SUITE IS NOT GREEN, so no mutation score can be measured.\n")
		fmt.Fprintf(stderr, "       tried: go %s (in %s)\n", strings.Join(args, " "), root)
		fmt.Fprintf(stderr, "       error: %v\n", err)
		for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				fmt.Fprintf(stderr, "       %s\n", line)
			}
		}
		fmt.Fprintf(stderr, "       A mutant is judged by whether the package's tests FAIL, so on a tree where they already fail every mutant is judged caught and the run reports a perfect score it never measured.\n")
		fmt.Fprintf(stderr, "       next: STOPPING, with no score reported. Fix the suite and run this again.\n")
		return exitBaseline
	}
	return exitOK
}

func packagePatterns(pkgs []string) []string {
	out := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		out = append(out, "./"+p)
	}
	return out
}

// obtainRunner installs the pinned runner into a temporary GOBIN and returns the binary.
//
// This is the dependency-failure route (observability O4): it names WHICH dependency,
// WHAT was tried and WHAT HAPPENS NEXT, which is that this gate stops. It emits no score,
// no coverage figure and no other number in place of one - a gate that could not run has
// not passed, and the one thing a mutation gate must never do is answer the question it
// did not measure.
//
// It is installed rather than `go run` per invocation because the runner is pointed at
// one package at a time, and obtaining it once is also what makes "could not be obtained"
// a single, early, unambiguous failure rather than one that could surface halfway through
// a domain.
func obtainRunner(root, version string, stdout, stderr io.Writer) (string, int) {
	spec := mutation.RunnerModule + "@" + version
	fmt.Fprintf(stdout, "mutation gate: obtaining the pinned runner %s\n", spec)

	gobin, err := os.MkdirTemp("", "holdfast-mutation-runner")
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not create a directory for the runner: %v\n", err)
		return "", exitRunner
	}

	stop := func(what string, err error, output string) (string, int) {
		fmt.Fprintf(stderr, "::error::mutation gate: THE PINNED MUTATION RUNNER COULD NOT BE OBTAINED.\n")
		fmt.Fprintf(stderr, "       dependency: %s\n", mutation.RunnerModule)
		fmt.Fprintf(stderr, "       pinned version: %s\n", version)
		fmt.Fprintf(stderr, "       command that failed: %s (in %s)\n", what, root)
		fmt.Fprintf(stderr, "       error: %v\n", err)
		for _, line := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				fmt.Fprintf(stderr, "       %s\n", line)
			}
		}
		fmt.Fprintf(stderr, "       next: STOPPING. No mutation score, no coverage figure and no other number is being reported in its place; a gate that could not run is red, not green. The pin lives in the Makefile (GREMLINS_VERSION).\n")
		_ = os.RemoveAll(gobin)
		return "", exitRunner
	}

	install := exec.Command("go", "install", spec)
	install.Dir = root
	install.Env = append(os.Environ(), "GOBIN="+gobin)
	var buf strings.Builder
	install.Stdout = &buf
	install.Stderr = &buf
	if err := install.Run(); err != nil {
		return stop("go install "+spec, err, buf.String())
	}

	bin := filepath.Join(gobin, path.Base(mutation.RunnerModule))
	if _, err := os.Stat(bin); err != nil {
		return stop("go install "+spec, fmt.Errorf("the install left no binary at %s: %w", bin, err), buf.String())
	}

	// Installed is not the same as runnable. Ask it what it is, so that a binary that
	// cannot execute here fails now, with the pin named, rather than mid-domain.
	buf.Reset()
	check := exec.Command(bin, "--version")
	check.Dir = root
	check.Stdout = &buf
	check.Stderr = &buf
	if err := check.Run(); err != nil {
		return stop(bin+" --version", err, buf.String())
	}
	fmt.Fprintf(stdout, "  %s\n", strings.TrimSpace(buf.String()))
	return bin, exitOK
}

// progress carries what the run has seen so far, for the heartbeat.
type progress struct {
	mu       sync.Mutex
	seen     int
	killed   int
	lived    int
	timedOut int
}

func (p *progress) observe(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case strings.HasPrefix(line, "KILLED"):
		p.seen++
		p.killed++
	case strings.HasPrefix(line, "LIVED"):
		p.seen++
		p.lived++
	case strings.HasPrefix(line, "TIMED OUT"), strings.HasPrefix(line, "RUN TIMED OUT"):
		p.seen++
		p.timedOut++
	case strings.HasPrefix(line, "NOT COVERED"), strings.HasPrefix(line, "NOT VIABLE"), strings.HasPrefix(line, "ERRORED"):
		p.seen++
	}
}

func (p *progress) snapshot() (int, int, int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen, p.killed, p.lived, p.timedOut
}

// invokeRunner mutates each package of the domain in turn and returns the merged report.
//
// One package at a time, and not the module root, because the runner gathers coverage for
// whatever it is pointed at: handed the module it would run every suite in it, including
// the real-encode suites the exclusion list exists to keep out, and the run would need the
// pinned ffmpeg to measure packages that have nothing to do with it.
//
// The runner's own exit codes are part of its interface: 10 means the efficacy threshold
// in the committed configuration was not met for that package, and 19 that no mutant of it
// reached a verdict. Both are a RESULT and not a failure to run: the floor is a statement about
// the DOMAIN, so it is applied once over the merged counts, and the report says of each mutant
// why it has no verdict. Anything else non-zero means the runner did not complete, and that is
// exit 4.
func invokeRunner(root string, cfg mutation.Config, bin, version, mode, ref string, pkgs, scoped []string, changed map[string][]lineRange, rawPath string, disk *diskWatch, stdout, stderr io.Writer) (runnerReport, int) {
	var merged runnerReport
	merged.GoModule = ""

	// A stale report from an earlier run must never be read as this one's.
	_ = os.Remove(rawPath)

	work, err := os.MkdirTemp("", "holdfast-mutation-reports")
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not create a directory for the runner's reports: %v\n", err)
		return merged, exitRunner
	}
	defer func() { _ = os.RemoveAll(work) }()

	// The runner refuses a key it does not know, and the committed file has one that is ours.
	config := filepath.Join(work, "gremlins.yaml")
	body, err := mutation.RunnerConfig(root)
	if err == nil {
		err = os.WriteFile(config, body, 0o600)
	}
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not write the runner's configuration: %v\n", err)
		return merged, exitConfig
	}

	p := &progress{}
	started := time.Now()
	done := make(chan struct{})

	// observability O5: this is the operation that can take hours. It says where it is at
	// least every thirty seconds, so a reader (and a supervisor) can tell a long run from
	// a hung one.
	go func() {
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		look := time.NewTicker(time.Second)
		defer look.Stop()
		for {
			select {
			case <-done:
				return
			case <-look.C:
				disk.look()
			case now := <-t.C:
				disk.sweep(now)
				s, k, l, to := p.snapshot()
				fmt.Fprintf(stdout, "mutation gate: still running after %s - %d mutant(s) reported so far (killed %d, lived %d, timed out %d)\n",
					time.Since(started).Round(time.Second), s, k, l, to)
			}
		}
	}()
	defer close(done)

	fmt.Fprintf(stdout, "mutation gate: mutating %d package(s) of the domain\n", len(pkgs))
	for i, pkg := range pkgs {
		reportPath := filepath.Join(work, fmt.Sprintf("%03d.json", i))
		// The runner walks the subdirectories of what it is pointed at, and each of those is a
		// package of its own: in the domain it gets its own turn, and otherwise it has none.
		args := []string{"unleash", "--config", config, "--output", reportPath, "--exclude-files", "/"}
		if mode == mutation.ModeDiff {
			// Without the mutants on the lines the change did not touch, in the run and in the log.
			args = append(args, "--diff", ref, "--output-statuses", "lctkvref")
		}
		slice, sliced := cfg.SliceFor(pkg)
		// In diff mode the package's OTHER files are kept out of the run, so the runner
		// only mutates what the change touched. Which of those mutants count is decided
		// again on the report, by line. A sliced package keeps every file that is not
		// the slice's out in both modes: the rest of it is outside the domain.
		var keep []string
		switch {
		case mode == mutation.ModeDiff:
			keep = scoped
		case sliced:
			keep = cfg.SliceFiles()
		}
		if mode == mutation.ModeDiff || sliced {
			others, err := otherFiles(root, pkg, keep)
			if err != nil {
				fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
				return merged, exitReport
			}
			for _, f := range others {
				args = append(args, "--exclude-files", "(^|/)"+regexp.QuoteMeta(f)+"$")
			}
		}
		var env []string
		if sliced {
			// The runner has no test filter of its own, and `go test` takes one from
			// GOFLAGS - for the coverage pass AND for every mutant, so a line only the
			// unnamed tests reach is NOT COVERED rather than LIVED.
			env = append(os.Environ(), "GOFLAGS="+strings.TrimSpace(os.Getenv("GOFLAGS")+" -run="+slice.RunPattern()))
		}
		args = append(args, "./"+pkg)

		fmt.Fprintf(stdout, "mutation gate: [%d/%d] %s\n", i+1, len(pkgs), pkg)
		if sliced {
			fmt.Fprintf(stdout, "  slice: %d file(s) (%s), judged by %d named test(s)\n", len(slice.Files), strings.Join(slice.Files, " "), len(slice.Tests))
		}
		if code := runOne(root, bin, version, pkg, args, env, p, stdout, stderr); code != exitOK {
			_ = os.Remove(rawPath)
			return merged, code
		}

		// No file means the runner found nothing to report for that package - a package
		// with no tests at all, most often. That is zero mutants, not a failure.
		if _, err := os.Stat(reportPath); err != nil {
			fmt.Fprintf(stdout, "  no mutants reported for %s\n", pkg)
			continue
		}
		one, err := readRunnerReport(reportPath)
		if err != nil {
			fmt.Fprintf(stderr, "::error::mutation gate: %v\n", err)
			fmt.Fprintf(stderr, "       A report that cannot be read is not a clean run, and no score is being reported in its place.\n")
			return merged, exitReport
		}
		mergeReport(&merged, one, pkg, mode, changed)
	}

	// The merged figure is the definition the floor is applied to, over the whole domain.
	ran := merged.MutantsKilled + merged.MutantsLived
	if ran > 0 {
		e := 100 * float64(merged.MutantsKilled) / float64(ran)
		merged.TestEfficacy = &e
	}
	merged.MutantsTotal = ran
	if b, err := json.MarshalIndent(merged, "", "  "); err == nil {
		_ = os.WriteFile(rawPath, append(b, '\n'), 0o644)
	}

	s, _, _, _ := p.snapshot()
	fmt.Fprintf(stdout, "mutation gate: the runner finished in %s (%d mutant(s) reported, %d of them in scope and timed out)\n",
		time.Since(started).Round(time.Second), s, merged.MutantsTimedOut)
	return merged, exitOK
}

// The runner's exit codes that are a result: see invokeRunner.
const (
	runnerBelowThreshold = 10
	runnerNoVerdict      = 19
)

// runOne drives the runner over a single package, streaming its output so the heartbeat
// has something to count.
func runOne(root, bin, version, pkg string, args, env []string, p *progress, stdout, stderr io.Writer) int {
	cmd := exec.Command(bin, args...)
	cmd.Dir = root
	cmd.Env = env // nil inherits this process's environment
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: could not read the runner's output: %v\n", err)
		return exitRunner
	}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "::error::mutation gate: THE PINNED MUTATION RUNNER COULD NOT EXECUTE.\n")
		fmt.Fprintf(stderr, "       dependency: %s\n       pinned version: %s\n       command that failed: %s %s\n       error: %v\n       next: STOPPING, with no score reported.\n",
			mutation.RunnerModule, version, bin, strings.Join(args, " "), err)
		return exitRunner
	}

	sc := bufio.NewScanner(pipe)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		fmt.Fprintln(stdout, line)
		p.observe(strings.TrimSpace(line))
	}
	waitErr := cmd.Wait()
	if scanErr := sc.Err(); scanErr != nil {
		fmt.Fprintf(stderr, "mutation gate: the runner's output could not be read to the end: %v\n", scanErr)
	}
	if waitErr == nil {
		return exitOK
	}

	code := -1
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		code = ee.ExitCode()
	}
	if code == runnerBelowThreshold || code == runnerNoVerdict {
		return exitOK
	}
	fmt.Fprintf(stderr, "::error::mutation gate: THE PINNED MUTATION RUNNER DID NOT COMPLETE (exit %d) while mutating %s.\n", code, pkg)
	fmt.Fprintf(stderr, "       dependency: %s\n       pinned version: %s\n       command that failed: %s %s\n       next: STOPPING. No mutation score, no coverage figure and no other number is being reported in its place.\n",
		mutation.RunnerModule, version, bin, strings.Join(args, " "))
	return exitRunner
}

// mergeReport folds one package's report into the run's.
//
// The counts are re-derived from the per-mutant list rather than taken from the summary
// the runner wrote, because in diff mode the mutants that count are only those ON THE
// CHANGED LINES - the rest are in the file the change touched but are not what it did.
// File names come back relative to the package the runner was pointed at, so they are
// qualified here: a report naming three different "config.go" would name nothing.
func mergeReport(into *runnerReport, one runnerReport, pkg, mode string, changed map[string][]lineRange) {
	if into.GoModule == "" {
		into.GoModule = one.GoModule
	}
	into.ElapsedTime += one.ElapsedTime
	for _, f := range one.Files {
		name := f.FileName
		if !strings.HasPrefix(name, pkg+"/") {
			name = pkg + "/" + name
		}
		kept := f
		kept.FileName = name
		kept.Mutations = kept.Mutations[:0]
		for _, m := range f.Mutations {
			if mode == mutation.ModeDiff && !inRanges(m.Line, changed[name]) {
				continue
			}
			kept.Mutations = append(kept.Mutations, m)
			switch m.verdict() {
			case killed:
				into.MutantsKilled++
			case lived:
				into.MutantsLived++
			case notCovered:
				into.MutantsNotCovered++
			case timedOut:
				into.MutantsTimedOut++
			case unjudged:
				// Counted off the list: gradeReport names each one.
			}
		}
		if len(kept.Mutations) > 0 {
			into.Files = append(into.Files, kept)
		}
	}
}

// otherFiles lists the Go files of a package that the change did NOT touch, so the runner
// can be told to leave them alone.
func otherFiles(root, pkg string, scoped []string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, pkg))
	if err != nil {
		return nil, fmt.Errorf("could not read the package %s: %w", pkg, err)
	}
	inScope := map[string]bool{}
	for _, f := range scoped {
		inScope[f] = true
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if inScope[pkg+"/"+name] {
			continue
		}
		out = append(out, name)
	}
	return out, nil
}
