// Package mutation holds what every part of the mutation gate has to agree about: where
// the floor and the mutation domain are committed, how they are read, and the shape of
// the machine-readable report a run publishes.
//
// It exists so that those things are DEFINED ONCE. The gate, the shape check and the
// notification all need the floor; a second reader with its own spelling of the key is
// the failure this repository keeps meeting - a value restated in several files and kept
// in step by a comment.
package mutation

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// ConfigName is the committed runner configuration: the ONE home of the floor and of the
// mutation domain. docs/mutation-testing.md restates both for a reader, and
// scripts/mutation-shape refuses a disagreement between the two.
const ConfigName = ".gremlins.yaml"

// RunnerModule is the pinned mutation runner. Its VERSION is not here: the Makefile owns
// every tool pin in this repository, and a pin restated elsewhere is a pin that drifts.
const RunnerModule = "github.com/go-gremlins/gremlins/cmd/gremlins"

// DocName is the committed document a reader is sent to for the floor, the domain and the
// reason behind each.
const DocName = "docs/mutation-testing.md"

// Config is the part of the runner's configuration this gate decides things from.
type Config struct {
	Unleash struct {
		Threshold struct {
			Efficacy       float64 `yaml:"efficacy"`
			MutantCoverage float64 `yaml:"mutant-coverage"`
		} `yaml:"threshold"`
		ExcludeFiles []string `yaml:"exclude-files"`
	} `yaml:"unleash"`
	// Slices is read by this gate only. See Slice, and RunnerConfig.
	Slices []Slice `yaml:"holdfast-slices"`
}

// slicesKey is the top-level key of ConfigName that is this gate's and not the runner's.
const slicesKey = "holdfast-slices"

// A Slice brings named files of an EXCLUDED package back into the mutation domain, and
// re-runs only the named tests of that package per mutant.
//
// It exists because an exclusion is all or nothing, and the package whose suite is too
// slow to re-run per mutant (internal/engine, real encodes behind the real verify gate) is
// also the package that decides whether a source file may be deleted. A slice measures the
// riskiest files of that package against the fast tests that assert on them, and leaves
// the real-encode suite out of every mutant run.
//
// The tests are NAMED rather than matched by a pattern, so a renamed or deleted test is a
// red run (the gate lists the package's tests and refuses a name that matches nothing)
// instead of a slice that silently runs fewer tests than it says.
//
// The same test filter is in force for the runner's coverage pass, so a line only the
// excluded suite reaches is NOT COVERED rather than LIVED: the slice's score is a
// statement about what its named tests assert, and nothing else.
type Slice struct {
	Package string   `yaml:"package"`
	Files   []string `yaml:"files"`
	Tests   []string `yaml:"tests"`
}

// RunPattern is the anchored `go test -run` expression selecting exactly the slice's
// tests: no prefix match, no substring match.
func (s Slice) RunPattern() string {
	return "^(" + strings.Join(s.Tests, "|") + ")$"
}

// HasFile reports whether the module-relative path is one of the slice's files.
func (s Slice) HasFile(rel string) bool {
	for _, f := range s.Files {
		if s.Package+"/"+f == rel {
			return true
		}
	}
	return false
}

var (
	slicePackageRe = regexp.MustCompile(`^[a-z0-9_]+(/[a-z0-9_]+)*$`)
	sliceFileRe    = regexp.MustCompile(`^[A-Za-z0-9_]+\.go$`)
	sliceTestRe    = regexp.MustCompile(`^(Test|Fuzz)[A-Za-z0-9_]*$`)
)

// SliceFor returns the slice of the package at the module-relative path, if there is one.
func (c Config) SliceFor(pkg string) (Slice, bool) {
	for _, s := range c.Slices {
		if s.Package == pkg {
			return s, true
		}
	}
	return Slice{}, false
}

// SliceFiles lists every slice file as a module-relative path, sorted by slice then file.
func (c Config) SliceFiles() []string {
	var out []string
	for _, s := range c.Slices {
		for _, f := range s.Files {
			out = append(out, s.Package+"/"+f)
		}
	}
	return out
}

func validateSlices(c Config, path string) error {
	seen := map[string]bool{}
	for i, s := range c.Slices {
		where := fmt.Sprintf("%s: holdfast-slices[%d] (%q)", path, i, s.Package)
		if !slicePackageRe.MatchString(s.Package) {
			return fmt.Errorf("%s: the package must be a module-relative directory such as internal/engine", where)
		}
		if seen[s.Package] {
			return fmt.Errorf("%s: the package is sliced twice - one slice per package, or the two would disagree about its tests", where)
		}
		seen[s.Package] = true
		excludedPkg := false
		for _, p := range c.ExcludeFiles() {
			if re, err := regexp.Compile(p); err == nil && re.MatchString(s.Package+"/") {
				excludedPkg = true
			}
		}
		if !excludedPkg {
			return fmt.Errorf("%s: the package is NOT excluded, so it is already in the domain whole. A slice of it would mutate its files against fewer tests than the domain runs", where)
		}
		if len(s.Files) == 0 {
			return fmt.Errorf("%s: names no files - a slice that mutates nothing measures nothing", where)
		}
		for _, f := range s.Files {
			if !sliceFileRe.MatchString(f) || strings.HasSuffix(f, "_test.go") {
				return fmt.Errorf("%s: %q is not a non-test Go file name in the package", where, f)
			}
		}
		if len(s.Tests) == 0 {
			return fmt.Errorf("%s: names no tests - every mutant would be judged by a test run that runs nothing, and LIVE", where)
		}
		named := map[string]bool{}
		for _, t := range s.Tests {
			if named[t] {
				return fmt.Errorf("%s: names %s twice, so it would claim one more test than it runs", where, t)
			}
			named[t] = true
			if !sliceTestRe.MatchString(t) {
				return fmt.Errorf("%s: %q is not a top-level Test or Fuzz function name", where, t)
			}
		}
	}
	return nil
}

// Floor is the mutation score a run must reach, as a percentage.
func (c Config) Floor() float64 { return c.Unleash.Threshold.Efficacy }

// ExcludeFiles is the committed exclusion list: the paths the runner may not mutate, which
// is what turns "the module" into "the mutation domain".
func (c Config) ExcludeFiles() []string { return c.Unleash.ExcludeFiles }

// ReadConfig reads the floor and the domain out of the committed configuration at root.
//
// An absent, unreadable or floorless configuration is an ERROR and never a default. A
// gate that fell back to a floor of zero when it could not read its own configuration
// would pass every tree, which is the one answer it must never give by accident.
func ReadConfig(root string) (Config, error) {
	var c Config
	path := filepath.Join(root, ConfigName)
	b, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Floor() <= 0 {
		return c, fmt.Errorf("%s declares no floor (unleash.threshold.efficacy is %v) - a gate with no floor passes everything", path, c.Floor())
	}
	if len(c.ExcludeFiles()) == 0 {
		return c, fmt.Errorf("%s declares no mutation domain (unleash.exclude-files is empty) - the domain is the module minus that list, and an empty list means the run includes the suites it cannot finish", path)
	}
	if err := validateSlices(c, path); err != nil {
		return c, err
	}
	return c, nil
}

// RunnerConfig returns the committed configuration as the runner may read it: without the key
// that is this gate's own, because the runner refuses a file with a key it does not know.
func RunnerConfig(root string) ([]byte, error) {
	path := filepath.Join(root, ConfigName)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var all map[string]any
	if err := yaml.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	delete(all, slicesKey)
	return yaml.Marshal(all)
}

// The modes a run can be in. A diff-scoped run mutates only what a change touched; an
// unscoped run mutates the whole domain.
const (
	ModeDiff = "diff"
	ModeFull = "full"
)

// The verdicts a report can carry. A score is a number or it is ABSENT; it is never a
// zero standing in for "nothing ran", which is the rule the ledger totals already follow.
const (
	VerdictPass       = "pass"
	VerdictBelowFloor = "below-floor"
	VerdictNoMutants  = "no-mutants-in-scope"
	// VerdictNotMeasured is a run in which a mutant that should have been judged was not.
	VerdictNotMeasured = "not-measured"
)

// MutantCounts is how the run's mutants ended up. TimedOut is in neither side of the score: a
// test run that did not finish caught nothing and missed nothing. Unjudged is every mutant no
// test reached a verdict on for any other reason, and one is enough to red the run.
type MutantCounts struct {
	Total      int `json:"total"`
	Killed     int `json:"killed"`
	Lived      int `json:"lived"`
	NotCovered int `json:"not_covered"`
	TimedOut   int `json:"timed_out"`
	Unjudged   int `json:"unjudged"`
}

// A Mutant is one that somebody has to look at: a survivor, or one no test judged.
type Mutant struct {
	FileName string `json:"file_name"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	// Original and Mutated are the code before and after; Reason is why there is no verdict.
	Original string `json:"original,omitempty"`
	Mutated  string `json:"mutated,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// FileReport is one mutated file and what became of its mutants.
type FileReport struct {
	FileName   string `json:"file_name"`
	Killed     int    `json:"killed"`
	Lived      int    `json:"lived"`
	NotCovered int    `json:"not_covered"`
	TimedOut   int    `json:"timed_out"`
	Unjudged   int    `json:"unjudged"`
}

// RunnerInfo records which runner produced the measurement, and what it said the figures
// were in its own words.
type RunnerInfo struct {
	Module                    string   `json:"module"`
	Version                   string   `json:"version"`
	ReportedEfficacy          *float64 `json:"reported_efficacy"`
	ReportedMutationsCoverage *float64 `json:"reported_mutations_coverage"`
}

// Report is the machine-readable result a run publishes: what was mutated, what the score
// was, what the floor was and which way it went.
type Report struct {
	Mode        string       `json:"mode"`
	DiffRef     string       `json:"diff_ref"`
	InScope     bool         `json:"in_scope"`
	ScopedFiles []string     `json:"scoped_files"`
	Floor       float64      `json:"floor"`
	Score       *float64     `json:"score"`
	Verdict     string       `json:"verdict"`
	Mutants     MutantCounts `json:"mutants"`
	Files       []FileReport `json:"files"`
	Runner      RunnerInfo   `json:"runner"`
	Domain      Domain       `json:"domain"`
	// Slices carries each slice's own figure. The floor applies to every slice on its own
	// as well as to the domain, so a weak slice cannot hide inside a strong domain.
	Slices []SliceReport `json:"slices"`
	// Survivors are the mutants that LIVED, whatever the score is. Unjudged are the ones the
	// run has no verdict on.
	Survivors []Mutant `json:"survivors"`
	Unjudged  []Mutant `json:"unjudged"`
}

// SliceReport is one slice's mutants and its own score. Score is null when the slice ran
// no mutant (a diff that did not touch it, or a slice whose tests reach none of its lines).
type SliceReport struct {
	Package    string   `json:"package"`
	Killed     int      `json:"killed"`
	Lived      int      `json:"lived"`
	NotCovered int      `json:"not_covered"`
	TimedOut   int      `json:"timed_out"`
	Unjudged   int      `json:"unjudged"`
	Score      *float64 `json:"score"`
	Verdict    string   `json:"verdict"`
}

// Domain records where the run took its exclusion list from, and what was in it.
type Domain struct {
	Config       string   `json:"config"`
	ExcludeFiles []string `json:"exclude_files"`
	// SliceFiles are the files of excluded packages that were brought back in by a slice.
	SliceFiles []string `json:"slice_files"`
}

// WriteReport writes the report atomically: through a temporary beside the destination
// and a rename, so a reader never sees half a report and a failed run leaves no partial
// artifact behind (pinning P7).
func WriteReport(path string, r Report) error {
	if r.ScopedFiles == nil {
		r.ScopedFiles = []string{}
	}
	if r.Files == nil {
		r.Files = []FileReport{}
	}
	if r.Domain.ExcludeFiles == nil {
		r.Domain.ExcludeFiles = []string{}
	}
	if r.Domain.SliceFiles == nil {
		r.Domain.SliceFiles = []string{}
	}
	if r.Slices == nil {
		r.Slices = []SliceReport{}
	}
	if r.Survivors == nil {
		r.Survivors = []Mutant{}
	}
	if r.Unjudged == nil {
		r.Unjudged = []Mutant{}
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".partial"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ReadReport reads a published report back.
func ReadReport(path string) (Report, error) {
	var r Report
	b, err := os.ReadFile(path)
	if err != nil {
		return r, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("parse %s: %w", path, err)
	}
	return r, nil
}
