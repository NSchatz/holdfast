package server

import (
	"os/exec"
	"testing"
)

func TestZZMeasure(t *testing.T) {
	for _, a := range [][]string{
		{"test", "-run", "^$", "-bench", "BenchmarkFiguresAtExpiry", "-benchtime", "20x", "-count", "3", "."},
		{"test", "-v", "-run", "^$", "-bench", "BenchmarkZZRootTotals", "-benchtime", "20x", "-count", "1", "../store"},
	} {
		out, err := exec.Command("go", a...).CombinedOutput()
		t.Logf("%v\n%s", err, out)
	}
}
