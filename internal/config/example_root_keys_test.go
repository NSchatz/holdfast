package config

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The example configuration opens with the list of keys a library_roots entry may carry, and an
// operator reads "ONLY these" as the whole answer. A key added to the build and not to that
// list is one nobody finds; a key the build dropped is one that refuses to start.
func TestExampleConfig_ListsExactlyTheKeysARootMayOverride(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("reading the shipped example: %v", err)
	}
	const from, to = "A root may override ONLY these:", "the audio"
	_, rest, ok := strings.Cut(string(b), from)
	if !ok {
		t.Fatalf("config.example.yaml no longer says %q", from)
	}
	list, _, ok := strings.Cut(rest, to)
	if !ok {
		t.Fatalf("the list after %q no longer ends in %q", from, to)
	}
	listed := regexp.MustCompile(`[a-z][a-z0-9_]+`).FindAllString(list, -1)

	// The audio keys have a block of their own, which the list refers to.
	var want []string
	for _, k := range profileKnobs {
		if !slices.Contains(audioKnobs, k) {
			want = append(want, k)
		}
	}
	for _, k := range want {
		if !slices.Contains(listed, k) {
			t.Errorf("a root may override %q and the list does not name it", k)
		}
	}
	for _, k := range listed {
		if !slices.Contains(want, k) {
			t.Errorf("the list names %q, which is not a key a root may override", k)
		}
	}
}
