package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"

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
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *pkg == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "mutation-gate slice: needs --package <module-relative package> and nothing after the flags")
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

	goArgs := append(append([]string{"test"}, flags...), "-count=1", "-json", "-run", s.RunPattern(), "./"+s.Package)
	fmt.Fprintf(stdout, "slice tests: go %s\n", strings.Join(goArgs, " "))
	cmd := exec.Command("go", goArgs...)
	cmd.Dir = *root
	cmd.Stderr = stderr
	pipe, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		fmt.Fprintf(stderr, "::error::slice tests: could not start go test: %v\n", err)
		return exitBaseline
	}
	verdicts, readErr := readVerdicts(pipe, stdout)
	if readErr != nil {
		_, _ = io.Copy(io.Discard, pipe) // so go test can finish and Wait returns
	}
	runErr := cmd.Wait()
	return judgeSlice(s, verdicts, readErr, runErr, stdout, stderr)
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
