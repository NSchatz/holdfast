package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"sync"

	"github.com/NSchatz/holdfast/scripts/mutation"
)

// cmdSlice runs the named tests of one package's slice, once, with nothing mutated. A pull
// request that reaches internal/engine runs them this way (pr.yml, engine-fast), so the list
// in the committed configuration is the only one.
//
// It is green only when every named test RAN and PASSED. go test exits zero when -run matches
// nothing and when a test skips itself, so its exit status alone would let this pass having
// run less than the list says.
func cmdSlice(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("slice", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "the module root")
	pkg := fs.String("package", "", "the sliced package, module-relative")
	race := fs.Bool("race", false, "run the tests under the race detector")
	lanes := fs.Int("lanes", 1, "how many go test processes share the list, side by side")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *pkg == "" || *lanes < 1 || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "mutation-gate slice: needs --package <module-relative package>, at least one lane and nothing after the flags")
		return exitUsage
	}
	cfg, err := mutation.ReadConfig(*root)
	if err != nil {
		fmt.Fprintf(stderr, "::error::slice tests: %v\n", err)
		return exitConfig
	}
	s, ok := cfg.SliceFor(*pkg)
	if !ok {
		fmt.Fprintf(stderr, "::error::slice tests: %s has no slice of %s (holdfast-slices), so there is no list of tests to run\n", mutation.ConfigName, *pkg)
		return exitConfig
	}
	var flags []string
	if *race {
		flags = append(flags, "-race")
	}
	if code := requireSliceNames(*root, s, flags, stderr); code != exitOK {
		return code
	}

	// The tests run one after another and mostly wait for ffmpeg, so several processes finish the
	// list sooner. Whatever the lanes ran, the whole list is judged below: a name no lane was dealt
	// is a test that did not run, which is red.
	out, errOut := &lockedWriter{w: stdout}, &lockedWriter{w: stderr}
	dealt := dealLanes(s, *lanes)
	results := make([]laneResult, len(dealt))
	var wg sync.WaitGroup
	for i, lane := range dealt {
		wg.Go(func() { results[i] = runLane(*root, lane, flags, out, errOut) })
	}
	wg.Wait()

	verdicts := map[string]string{}
	var readErrs, runErrs []error
	for _, r := range results {
		for name, v := range r.verdicts {
			verdicts[name] = v
		}
		readErrs = append(readErrs, r.readErr)
		runErrs = append(runErrs, r.runErr)
	}
	return judgeSlice(s, verdicts, errors.Join(readErrs...), errors.Join(runErrs...), stdout, stderr)
}

// dealLanes splits a slice's tests over at most n slices of the same package, in turn, so a
// neighbourhood of slow tests in the list is shared out. No lane is empty.
func dealLanes(s mutation.Slice, n int) []mutation.Slice {
	lanes := make([]mutation.Slice, min(n, len(s.Tests)))
	for i, t := range s.Tests {
		lane := &lanes[i%len(lanes)]
		lane.Package, lane.Files = s.Package, s.Files
		lane.Tests = append(lane.Tests, t)
	}
	return lanes
}

// laneResult is what one go test process of the slice reported.
type laneResult struct {
	verdicts        map[string]string
	readErr, runErr error
}

func runLane(root string, lane mutation.Slice, flags []string, stdout, stderr io.Writer) laneResult {
	goArgs := append(append([]string{"test"}, flags...), "-count=1", "-json", "-run", lane.RunPattern(), "./"+lane.Package)
	fmt.Fprintf(stdout, "slice tests: go %s\n", strings.Join(goArgs, " "))
	cmd := exec.Command("go", goArgs...)
	cmd.Dir = root
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return laneResult{runErr: fmt.Errorf("could not start go test: %w", err)}
	}
	verdicts, readErr := readVerdicts(pipe, stdout)
	if readErr != nil {
		_, _ = io.Copy(io.Discard, pipe) // so go test can finish and Wait returns
	}
	return laneResult{verdicts: verdicts, readErr: readErr, runErr: cmd.Wait()}
}

// lockedWriter keeps each line the lanes print whole.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// readVerdicts reads a `go test -json` stream and returns each top-level test's final action
// (pass, fail or skip). It prints the package's own lines and one line per finished test as
// they arrive, and the whole output of every test that did not pass.
func readVerdicts(r io.Reader, stdout io.Writer) (map[string]string, error) {
	verdicts := map[string]string{}
	output := map[string]*strings.Builder{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var ev struct {
			Action, Test, Output string
			Elapsed              float64
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			fmt.Fprintf(stdout, "%s\n", sc.Text())
			continue
		}
		top, _, sub := strings.Cut(ev.Test, "/")
		switch ev.Action {
		case "output", "build-output":
			if top == "" {
				fmt.Fprint(stdout, ev.Output)
				continue
			}
			if output[top] == nil {
				output[top] = &strings.Builder{}
			}
			output[top].WriteString(ev.Output)
		case "pass", "fail", "skip":
			if top == "" || sub {
				continue
			}
			verdicts[top] = ev.Action
			fmt.Fprintf(stdout, "  %s %s (%.2fs)\n", ev.Action, top, ev.Elapsed)
		}
	}
	var unfinished []string
	for name := range output {
		if verdicts[name] != "pass" {
			unfinished = append(unfinished, name)
		}
	}
	sort.Strings(unfinished)
	for _, name := range unfinished {
		fmt.Fprintf(stdout, "\n--- output of %s ---\n%s", name, output[name])
	}
	return verdicts, sc.Err()
}

// judgeSlice compares the tests that ran with the slice's list.
func judgeSlice(s mutation.Slice, verdicts map[string]string, readErr, runErr error, stdout, stderr io.Writer) int {
	passed := 0
	var not []string
	for _, t := range s.Tests {
		switch v := verdicts[t]; v {
		case "pass":
			passed++
		case "":
			not = append(not, t+" (did not run)")
		default:
			not = append(not, t+" ("+v+")")
		}
	}
	code := exitOK
	if readErr != nil {
		fmt.Fprintf(stderr, "::error::slice tests: could not read go test's output: %v\n", readErr)
		code = exitBaseline
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "::error::slice tests: go test failed: %v\n", runErr)
		code = exitBaseline
	}
	if len(not) > 0 {
		fmt.Fprintf(stderr, "::error::slice tests: %d of the %d tests the %s slice names did not run and pass: %s\n",
			len(not), len(s.Tests), s.Package, strings.Join(not, ", "))
		code = exitBaseline
	}
	if code == exitOK {
		fmt.Fprintf(stdout, "slice tests: all %d tests the %s slice names ran and passed\n", passed, s.Package)
	}
	return code
}
