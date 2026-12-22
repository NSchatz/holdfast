package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/vmaf"
)

// streamLabelAllowMarker exempts a line that NAMES a video-stream input label without
// composing one - a comment documenting the graph's shape, or a rule prohibiting the
// bare form. It is the rename guard's idiom (scripts/check-pins.sh `rename-guard-allow`)
// and it is line-level for the same reason: a file-level exemption is one accidental
// path match away from exempting everything. Exactly one shipped line carries it.
const streamLabelAllowMarker = "stream-guard-allow"

// videoStreamLabel matches a filtergraph INPUT LABEL naming a video stream literally -
// `[0:v]`, `[1:v]`, `[0:v:0]`, `[1:v:1]`. Composed from vmaf.ScoredStream, a graph never
// contains one of these as source text, which is what makes a literal hit a second
// place answering "which video stream was measured".
var videoStreamLabel = regexp.MustCompile(`\[[0-9]+:v(:[0-9]+)?]`)

// videoStreamLabelsInShippedSource lists every line of SHIPPED (non-test) Go source under root that
// spells a video-stream input label literally instead of composing it from vmaf.ScoredStream,
// skipping any line carrying streamLabelAllowMarker.
func videoStreamLabelsInShippedSource(root string) ([]string, error) {
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if !videoStreamLabel.MatchString(line) || strings.Contains(line, streamLabelAllowMarker) {
				continue
			}
			offenders = append(offenders,
				fmt.Sprintf("%s:%d: %s", filepath.ToSlash(path), i+1, strings.TrimSpace(line)))
		}
		return nil
	})
	return offenders, err
}

// TestShippedCode_SpellsEveryVideoStreamLabelThroughScoredStream is AC2's absolute half:
// "with no second place in the program composing a VMAF video-stream input specifier".
//
// It lives here rather than in internal/vmaf because this package depends on every package that
// ships in the binary, so a pull request that changes any of them runs it.
//
// TestScore_ExecutesExactlyTheBuiltFilter (internal/vmaf) proves the SCORING pass runs the builder's
// graph. It cannot see a different shipped graph elsewhere - the startup model preflight
// once hand-wrote `[0:v][1:v]`, drove synthetic single-stream inputs, mis-scored nothing,
// and was still a second answer to which stream a libvmaf graph looks at: the one a later
// reader copies into a path that does score. This walks the whole module instead, so the
// single-spelling property is checked where it is actually claimed rather than at the one
// call site a test happened to drive.
func TestShippedCode_SpellsEveryVideoStreamLabelThroughScoredStream(t *testing.T) {
	offenders, err := videoStreamLabelsInShippedSource(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("walking the module: %v", err)
	}
	if len(offenders) > 0 {
		t.Errorf("shipped code spells a video-stream input label literally instead of composing it "+
			"from vmaf.ScoredStream (= %q), so the program carries a second answer to \"which stream was "+
			"measured\" while the ledger row carries the builder's:\n  %s\n\nCompose it from "+
			"vmaf.ScoredStream, or - if the line only NAMES the label to document or prohibit it - mark "+
			"that line %q.", vmaf.ScoredStream, strings.Join(offenders, "\n  "), streamLabelAllowMarker)
	}
}

// TestVideoStreamLabelScan_BitesAndKnowsWhatToIgnore is the guard above tried against a
// tree built to defeat it. A walk that reports nothing is indistinguishable from a walk
// that found nothing, and this repo does not accept that difference on trust anywhere
// else (check-pins, install-ffmpeg and govulncheck each ship a selftest that proves the
// guard still bites).
func TestVideoStreamLabelScan_BitesAndKnowsWhatToIgnore(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Four kinds of line, one per rule the guard has to get right.
	write("internal/bad/bare.go", "package bad\n\nvar g = \"[0:v][1:v]libvmaf=model=x\"\n")
	write("internal/bad/explicit.go", "package bad\n\nvar g = \"[0:v:0]format=yuv420p[d]\"\n")
	write("internal/ok/composed.go", "package ok\n\nconst s = \"v:0\"\n\nvar g = \"[0:\" + s + \"]format=x\"\n")
	write("internal/ok/documented.go", "package ok\n\n// [0:v] is the bare form this refuses - "+
		streamLabelAllowMarker+"\nvar x = 1\n")
	write("internal/ok/scan_test.go", "package ok\n\nvar g = \"[0:v][1:v]\"\n")
	write("node_modules/vendored/x.go", "package vendored\n\nvar g = \"[0:v]\"\n")

	offenders, err := videoStreamLabelsInShippedSource(root)
	if err != nil {
		t.Fatalf("walking the synthetic tree: %v", err)
	}
	joined := strings.Join(offenders, "\n")
	for _, want := range []string{"internal/bad/bare.go:3", "internal/bad/explicit.go:3"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the scan did not report %s - it does not bite, so its green says nothing.\nreported:\n%s",
				want, joined)
		}
	}
	for _, never := range []string{"composed.go", "documented.go", "scan_test.go", "node_modules"} {
		if strings.Contains(joined, never) {
			t.Errorf("the scan reported %s, which it must not: composed labels, marked lines, test "+
				"files and vendored trees are not second answers.\nreported:\n%s", never, joined)
		}
	}
}
