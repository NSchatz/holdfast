package server

import (
	"os/exec"
	"testing"
)

func TestZZMeasure(t *testing.T) {
	out, err := exec.Command("go", "test", "-run", "^$", "-bench", "BenchmarkFiguresAtExpiry", "-benchtime", "20x", "-count", "3", ".").CombinedOutput()
	t.Logf("%v\n%s", err, out)
}
