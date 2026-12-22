package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/scripts/mutation"
)

// sliceModule writes a throwaway module with one sliced package and returns its root. tests is
// the slice's `tests:` value as YAML.
func sliceModule(t *testing.T, tests string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module example.invalid/m\n\ngo 1.26\n",
		"p/p.go": "package p\n",
		"p/p_test.go": `package p

import "testing"

func TestGood(t *testing.T)  { t.Run("sub", func(t *testing.T) {}) }
func TestSkips(t *testing.T) { t.Skip("no tool") }
func TestBad(t *testing.T)   { t.Error("the reason it failed") }
func FuzzGood(f *testing.F)  { f.Add(1); f.Fuzz(func(*testing.T, int) {}) }
`,
		mutation.ConfigName: "unleash:\n  threshold:\n    efficacy: 70\n  exclude-files: ['^p/']\n" +
			"holdfast-slices:\n  - package: p\n    files: [p.go]\n    tests: " + tests + "\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCmdSlice_IsGreenOnlyWhenEveryNamedTestRanAndPassed(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	for _, tc := range []struct {
		name, tests, pkg string
		code             int
		out, err         string
	}{
		{"every named test passes", "[TestGood, FuzzGood]", "p", exitOK, "all 2 tests the p slice names ran and passed", ""},
		{"an empty list", "[]", "p", exitConfig, "", "names no tests"},
		{"a list that does not parse", "[TestGood", "p", exitConfig, "", "parse "},
		{"a name listed twice", "[TestGood, TestGood]", "p", exitConfig, "", "names TestGood twice"},
		{"a test that does not exist", "[TestGood, TestGone]", "p", exitConfig, "", "does not have: TestGone"},
		{"a package with no slice", "[TestGood]", "q", exitConfig, "", "no slice of q"},
		{"a test that skips", "[TestGood, TestSkips]", "p", exitBaseline, "no tool", "1 of the 2 tests the p slice names did not run and pass: TestSkips (skip)"},
		{"a test that fails", "[TestGood, TestBad]", "p", exitBaseline, "the reason it failed", "TestBad (fail)"},
		{"no package named", "[TestGood]", "", exitUsage, "", "needs --package"},
	} {
		// The answer is the same however many processes share the list, more than it has tests included.
		for _, lanes := range []string{"1", "3"} {
			t.Run(tc.name+", lanes "+lanes, func(t *testing.T) {
				var stdout, stderr strings.Builder
				code := run([]string{"slice", "--root", sliceModule(t, tc.tests), "--package", tc.pkg, "--lanes", lanes}, &stdout, &stderr)
				if code != tc.code || !strings.Contains(stdout.String(), tc.out) || !strings.Contains(stderr.String(), tc.err) {
					t.Errorf("exit %d, want %d; want stdout to carry %q and stderr %q\nstdout: %s\nstderr: %s",
						code, tc.code, tc.out, tc.err, stdout.String(), stderr.String())
				}
				if code != exitOK && strings.Contains(stdout.String(), "ran and passed") {
					t.Errorf("a red run claims it passed:\n%s", stdout.String())
				}
			})
		}
	}
}

func TestDealLanes_EveryTestIsInExactlyOneLane(t *testing.T) {
	s := mutation.Slice{Package: "p", Files: []string{"p.go"}, Tests: []string{"TestA", "TestB", "TestC", "TestD", "TestE"}}
	for n, want := range map[int]string{
		1: "TestA TestB TestC TestD TestE",
		2: "TestA TestC TestE|TestB TestD",
		9: "TestA|TestB|TestC|TestD|TestE",
	} {
		var got []string
		for _, lane := range dealLanes(s, n) {
			if lane.Package != "p" {
				t.Errorf("%d lanes: a lane runs package %q", n, lane.Package)
			}
			got = append(got, strings.Join(lane.Tests, " "))
		}
		if strings.Join(got, "|") != want {
			t.Errorf("%d lanes: dealt %q, want %q", n, strings.Join(got, "|"), want)
		}
	}
}

func TestReadVerdicts_CountsTopLevelTestsOnlyAndShowsWhatDidNotFinish(t *testing.T) {
	var out strings.Builder
	got, err := readVerdicts(strings.NewReader(`{"Action":"build-output","Output":"a compile line\n"}
not json
{"Action":"output","Test":"TestQuiet","Output":"quiet detail\n"}
{"Action":"fail","Test":"TestQuiet/sub"}
{"Action":"pass","Test":"TestQuiet","Elapsed":1.5}
{"Action":"output","Test":"TestHung/sub","Output":"panic detail\n"}
{"Action":"output","Output":"FAIL\n"}
{"Action":"fail"}
`), &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["TestQuiet"] != "pass" {
		t.Errorf("verdicts = %v, want only TestQuiet: pass", got)
	}
	for _, want := range []string{"a compile line\n", "not json\n", "  pass TestQuiet (1.50s)\n", "--- output of TestHung ---\npanic detail\n", "FAIL\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the log does not carry %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "quiet detail") {
		t.Errorf("a passing test's output is printed:\n%s", out.String())
	}
}

func TestJudgeSlice_ATestThatNeverRanOrARunThatFailedIsRed(t *testing.T) {
	s := mutation.Slice{Package: "p", Tests: []string{"TestA", "TestB"}}
	both := map[string]string{"TestA": "pass", "TestB": "pass"}
	for _, tc := range []struct {
		name            string
		verdicts        map[string]string
		readErr, runErr error
		code            int
		err             string
	}{
		{"both passed", both, nil, nil, exitOK, ""},
		{"nothing ran", nil, nil, nil, exitBaseline, "2 of the 2 tests the p slice names did not run and pass: TestA (did not run), TestB (did not run)"},
		{"go test failed after every test passed", both, nil, errors.New("exit status 1"), exitBaseline, "go test failed: exit status 1"},
		{"the output could not be read", both, errors.New("too long"), nil, exitBaseline, "could not read go test's output: too long"},
	} {
		var stdout, stderr strings.Builder
		if code := judgeSlice(s, tc.verdicts, tc.readErr, tc.runErr, &stdout, &stderr); code != tc.code || !strings.Contains(stderr.String(), tc.err) {
			t.Errorf("%s: exit %d, want %d and %q\n%s", tc.name, code, tc.code, tc.err, stderr.String())
		}
	}
}
