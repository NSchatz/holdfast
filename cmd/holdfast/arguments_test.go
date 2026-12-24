package main

// An argument a command does not read stops it, before the configuration is even opened.
//
// The flag package stops at the first argument that is not a flag, so `run film.mkv --limit 1`
// used to be a run over the WHOLE library: the path and the limit after it were both dropped.

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// argumentsTaken is every word dispatch answers to and how many arguments that are not flags
// it reads. A command added to dispatch without a row here fails TestArguments_EveryCommand.
var argumentsTaken = map[string]int{
	"run": 0, "serve": 0, "worker": 0, "analyze": 0, "plan": 0, "resolve": 0, "reroot": 0,
	"export": 0, "validate": 0,
	"restore": 1, "requeue": 1,
	"version": 0, "-v": 0, "--version": 0, "help": 0, "-h": 0, "--help": 0,
}

// dispatchWords reads the case labels of dispatch's own switch.
func dispatchWords(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var words []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "dispatch" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			c, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, e := range c.List {
				lit, ok := e.(*ast.BasicLit)
				if !ok {
					t.Fatalf("dispatch has a case that is not a plain word: this test cannot read it")
				}
				w, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				words = append(words, w)
			}
			return true
		})
	}
	sort.Strings(words)
	return words
}

// TestArguments_EveryCommand holds every command to the same rule. The configuration named here
// does not exist, so a command that opened it first would say that instead, with another code.
func TestArguments_EveryCommand(t *testing.T) {
	words := dispatchWords(t)
	if len(words) != len(argumentsTaken) {
		t.Errorf("dispatch answers to %d words and argumentsTaken has %d rows: %q", len(words), len(argumentsTaken), words)
	}
	missing := filepath.Join(t.TempDir(), "no-such-config.yaml")
	for _, word := range words {
		takes, ok := argumentsTaken[word]
		if !ok {
			t.Errorf("dispatch answers to %q, which has no row in argumentsTaken: say how many arguments it reads", word)
			continue
		}
		t.Run(word, func(t *testing.T) {
			var args []string
			cfg := missing
			if takes > 0 {
				cfg = emptyLibraryConfig(t, "")
			}
			switch word {
			case "version", "-v", "--version", "help", "-h", "--help":
				args = []string{word}
			default:
				args = []string{word, "--config", cfg}
			}
			for i := 0; i < takes; i++ {
				args = append(args, "/media/films/read-"+strconv.Itoa(i)+".mkv")
			}
			args = append(args, "never-read", "--limit", "1")

			var out, errOut bytes.Buffer
			if code := dispatch(args, &out, &errOut); code != exitUsage {
				t.Fatalf("%q exited %d, want %d\nstdout: %s\nstderr: %s", args, code, exitUsage, out.String(), errOut.String())
			}
			if out.Len() != 0 {
				t.Errorf("a refused command wrote to stdout: %s", out.String())
			}
			if takes > 0 {
				if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), "state")); err == nil {
					t.Error("a refused command created the state directory")
				}
				return
			}
			got := errOut.String()
			for _, want := range []string{strings.TrimLeft(word, "-"), `"never-read"`, "nothing was done"} {
				if !strings.Contains(got, want) {
					t.Errorf("the refusal does not say %s:\n%s", want, got)
				}
			}
			if strings.Contains(got, "--file") != (word == "run") {
				t.Errorf("--file is a flag of run and of no other command, and the refusal says:\n%s", got)
			}
		})
	}
}

// TestArguments_SayWhatToWriteInstead: the refusal names the flag the argument belongs to.
func TestArguments_SayWhatToWriteInstead(t *testing.T) {
	cfg := emptyLibraryConfig(t, "")
	film := filepath.Join(filepath.Dir(cfg), "media", "A Film.mkv")
	if err := os.WriteFile(film, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
		not  string
	}{
		{"a file run could process", []string{"run", "--config", cfg, film, "--limit", "1"},
			"--file " + strconv.Quote(film), ""},
		{"a folder is library_roots", []string{"run", "--config", cfg, filepath.Dir(film)},
			"library_roots", "--file " + strconv.Quote(filepath.Dir(film))},
		{"a file run is told nothing about --file elsewhere", []string{"plan", "--config", cfg, film},
			"holdfast plan -h", "--file"},
		{"the configuration without its flag", []string{"validate", cfg},
			"--config " + strconv.Quote(cfg), ""},
		{"the configuration without its flag, for run", []string{"run", cfg},
			"--config " + strconv.Quote(cfg), "--file"},
		{"help for one command", []string{"help", "run"}, "holdfast <command> -h", ""},
		{"a flag after restore's path", []string{"restore", film, "--config", cfg},
			"--config is required, before " + strconv.Quote(film), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := dispatch(tc.args, &out, &errOut); code != exitUsage {
				t.Fatalf("exited %d, want %d (stderr: %s)", code, exitUsage, errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.want) {
				t.Errorf("the refusal does not say %q:\n%s", tc.want, errOut.String())
			}
			if tc.not != "" && strings.Contains(errOut.String(), tc.not) {
				t.Errorf("the refusal says %q:\n%s", tc.not, errOut.String())
			}
		})
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), "state")); err == nil {
		t.Error("a refused command created the state directory")
	}
}
