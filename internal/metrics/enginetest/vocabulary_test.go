package enginetest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/corpus"
)

// TestVocabulary_TheEngineDeclaresNoTokenOfItsOwn keeps the skip and gate vocabularies closed
// across the two packages that spell them. internal/event declares every token, and the
// tests that prove each has a metric series, a document row and a requeue lever read
// it there; internal/engine only re-exports them. A Skip or Gate constant given its value in
// the engine would be recorded on a row while every one of those tests still passed.
//
// It is here because this package runs on every change to the engine, which
// internal/metrics does not.
func TestVocabulary_TheEngineDeclaresNoTokenOfItsOwn(t *testing.T) {
	root, err := corpus.RepoRoot(".")
	if err != nil {
		t.Fatalf("locate the repository root: %v", err)
	}
	declared := tokenConstants(t, filepath.Join(root, "internal", "event"))
	exported := tokenConstants(t, filepath.Join(root, "internal", "engine"))
	if len(declared) < 30 {
		t.Fatalf("only %d Skip and Gate constants were read out of internal/event, so nothing below "+
			"is being checked", len(declared))
	}
	for name, value := range exported {
		sel, ok := value.(*ast.SelectorExpr)
		if ok {
			pkg, isIdent := sel.X.(*ast.Ident)
			ok = isIdent && pkg.Name == "event" && sel.Sel.Name == name
		}
		if !ok {
			t.Errorf("internal/engine declares %s with a value of its own; declare it in internal/event "+
				"and re-export it as event.%s", name, name)
		}
	}
	for name := range declared {
		if _, ok := exported[name]; !ok {
			t.Errorf("internal/event declares %s and internal/engine does not re-export it", name)
		}
	}
}

// tokenConstants is every Skip* and Gate* constant the package in dir declares outside its
// tests, with the expression its value comes from (nil where it carries none).
func tokenConstants(t *testing.T, dir string) map[string]ast.Expr {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]ast.Expr{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if !strings.HasPrefix(name.Name, "Skip") && !strings.HasPrefix(name.Name, "Gate") {
						continue
					}
					out[name.Name] = nil
					if i < len(vs.Values) {
						out[name.Name] = vs.Values[i]
					}
				}
			}
		}
	}
	return out
}
