package mutation

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ConfigName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

const sliceBase = `unleash:
  threshold:
    efficacy: 70
  exclude-files:
    - '^internal/engine/'
`

func TestReadConfig_ASliceOfAnExcludedPackageIsRead(t *testing.T) {
	root := writeConfig(t, sliceBase+`holdfast-slices:
  - package: internal/engine
    files: [verify.go, swap.go]
    tests: [TestA, FuzzB]
`)
	cfg, err := ReadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := cfg.SliceFor("internal/engine")
	if !ok {
		t.Fatal("the slice of internal/engine was not found")
	}
	if _, ok := cfg.SliceFor("internal/store"); ok {
		t.Error("a package with no slice reported one")
	}
	if got := s.RunPattern(); got != "^(TestA|FuzzB)$" {
		t.Errorf("RunPattern = %q, want an anchored alternation of exactly the named tests", got)
	}
	re := regexp.MustCompile(s.RunPattern())
	for name, want := range map[string]bool{"TestA": true, "FuzzB": true, "TestAB": false, "XTestA": false, "TestA_": false} {
		if re.MatchString(name) != want {
			t.Errorf("the run pattern matches %q = %v, want %v (no prefix or substring match)", name, !want, want)
		}
	}
	if !s.HasFile("internal/engine/verify.go") || s.HasFile("internal/engine/encode.go") || s.HasFile("verify.go") {
		t.Error("HasFile must match exactly the module-relative slice files")
	}
	if got := strings.Join(cfg.SliceFiles(), " "); got != "internal/engine/verify.go internal/engine/swap.go" {
		t.Errorf("SliceFiles = %q", got)
	}
}

func TestReadConfig_AMalformedSliceIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, slice, want string
	}{
		{"a package that is not excluded", "  - package: internal/node\n    files: [a.go]\n    tests: [TestA]\n", "NOT excluded"},
		{"no files", "  - package: internal/engine\n    files: []\n    tests: [TestA]\n", "names no files"},
		{"no tests", "  - package: internal/engine\n    files: [a.go]\n    tests: []\n", "names no tests"},
		{"a test file", "  - package: internal/engine\n    files: [a_test.go]\n    tests: [TestA]\n", "not a non-test Go file"},
		{"a path, not a file name", "  - package: internal/engine\n    files: [sub/a.go]\n    tests: [TestA]\n", "not a non-test Go file"},
		{"a pattern, not a test name", "  - package: internal/engine\n    files: [a.go]\n    tests: ['TestA.*']\n", "not a top-level Test or Fuzz"},
		{"a test named twice", "  - package: internal/engine\n    files: [a.go]\n    tests: [TestA, TestB, TestA]\n", "names TestA twice"},
		{"a benchmark", "  - package: internal/engine\n    files: [a.go]\n    tests: [BenchmarkA]\n", "not a top-level Test or Fuzz"},
		{"an absolute package", "  - package: /internal/engine\n    files: [a.go]\n    tests: [TestA]\n", "module-relative"},
		{"a package sliced twice", "  - package: internal/engine\n    files: [a.go]\n    tests: [TestA]\n  - package: internal/engine\n    files: [b.go]\n    tests: [TestB]\n", "sliced twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadConfig(writeConfig(t, sliceBase+"holdfast-slices:\n"+tc.slice))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestReadConfig_NoSlicesIsAValidConfiguration(t *testing.T) {
	cfg, err := ReadConfig(writeConfig(t, sliceBase))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SliceFiles()) != 0 {
		t.Errorf("SliceFiles = %v, want none", cfg.SliceFiles())
	}
}
