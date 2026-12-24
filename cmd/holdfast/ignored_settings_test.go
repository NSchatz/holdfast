package main

// The commands' half of a setting that would be ignored: every command refuses it in the same
// words, and nothing this repository ships or tells people to set is refused by mistake.

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/corpus"
)

// TestIgnoredSettings_EveryCommandRefusesAlike: `validate` is asked before `run` and `serve` are
// started, so it must say what they say, and none of them may have done anything yet.
func TestIgnoredSettings_EveryCommandRefusesAlike(t *testing.T) {
	// A command that got past the configuration would stop on this binary, with other words.
	t.Setenv("HOLDFAST_FFMPEG", "holdfast-no-such-encoder-binary")
	for _, tc := range []struct{ name, extra, env, value, want string }{
		{"a misspelt variable", "", "HOLDFAST_DRYRUN", "true", "HOLDFAST_DRY_RUN"},
		{"an empty variable", "dry_run: true\n", "HOLDFAST_DRY_RUN", "", "remove it or give it a value"},
		{"a list on one line", "", "HOLDFAST_EXCLUDE_PATHS", "4K,TV", `HOLDFAST_EXCLUDE_PATHS=["4K", "TV"]`},
		{"a second document", "---\ndry_run: true\n", "", "", "second YAML document"},
		{"a key with no value", "crf:\n", "", "", "crf has no value"},
		{"a fraction", "undo_window_hours: 0.5\n", "", "", "undo_window_hours must be a whole number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(tc.env, tc.value)
			}
			cfgPath := emptyLibraryConfig(t, tc.extra)
			said := map[string]string{}
			for _, command := range []string{"validate", "run", "serve", "worker", "plan"} {
				var out, errOut bytes.Buffer
				if code := dispatch([]string{command, "--config", cfgPath}, &out, &errOut); code != exitError {
					t.Errorf("%s exited %d, want %d (stderr: %s)", command, code, exitError, errOut.String())
				}
				said[command] = errOut.String()
				if !strings.Contains(said[command], tc.want) || said[command] != said["validate"] {
					t.Errorf("%s says %q, want what validate says (%q) with %q in it", command, said[command], said["validate"], tc.want)
				}
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(cfgPath), "state")); err == nil {
				t.Error("a refused command created the state directory")
			}
		})
	}
}

// TestIgnoredSettings_NoNameInThisRepositoryIsUnknown: a HOLDFAST_ name the code, a script, the
// image or a document uses is a configuration key or has a row in config's list of other names.
// Without one, a process that has the name set would not start.
func TestIgnoredSettings_NoNameInThisRepositoryIsUnknown(t *testing.T) {
	root, err := corpus.RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`HOLDFAST_[A-Z0-9_]*[A-Z0-9]\b`)
	found := map[string]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules"):
			return filepath.SkipDir
		case !d.Type().IsRegular() || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, n := range name.FindAllString(string(b), -1) {
			found[n] = path
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"HOLDFAST_FFMPEG", "HOLDFAST_MUTATION_SCRATCH", "HOLDFAST_SERVER_AUTH_TOKEN"} {
		if found[n] == "" {
			t.Fatalf("%s was not found, so this walk does not read the repository: %v", n, found)
		}
	}
	cfgPath := emptyLibraryConfig(t, "")
	for n, path := range found {
		t.Run(n, func(t *testing.T) {
			t.Setenv(n, "x")
			if _, err := config.Load(cfgPath); err != nil && strings.Contains(err.Error(), "unknown config key") {
				t.Errorf("%s uses %s, and holdfast refuses to start with it set: %v", path, n, err)
			}
		})
	}
}

// TestIgnoredSettings_TheShippedFilesSetNothingEmpty: holdfast refuses an empty variable for
// every key but the credentials, so neither the compose file nor the image may set one. Compose
// makes `NAME=${NAME:-}` an empty variable and passes a bare `- NAME` only where it is set.
func TestIgnoredSettings_TheShippedFilesSetNothingEmpty(t *testing.T) {
	set := regexp.MustCompile(`(?m)^[^#\n]*\b(HOLDFAST_[A-Z0-9_]+)[=:][ \t]*(\S*)`)
	for _, file := range []string{"docker-compose.yml", "Dockerfile"} {
		b, err := os.ReadFile(filepath.Join("..", "..", file))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range set.FindAllStringSubmatch(string(b), -1) {
			key := strings.ToLower(strings.TrimPrefix(m[1], "HOLDFAST_"))
			if value := strings.Trim(m[2], `"'`); !slices.Contains(config.SecretBearingKeys, key) && (value == "" || value[0] == '$') {
				t.Errorf("%s sets %s to %q, which can be empty, and holdfast then refuses to start: pass the bare name", file, m[1], m[2])
			}
		}
		if file == "docker-compose.yml" && !strings.Contains(string(b), "\n      - HOLDFAST_SERVER_AUTH_TOKEN\n") {
			t.Error("docker-compose.yml no longer passes HOLDFAST_SERVER_AUTH_TOKEN by its bare name")
		}
	}
}
