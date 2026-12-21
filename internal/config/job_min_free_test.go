package config

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// job_min_free_gb is the free space every job leaves on the filesystem it writes to. It
// ships non-zero, so the per-job check never admits a job on the last bytes of a
// filesystem, and it is a whole, non-negative number of GiB or the load is refused.
func TestJobMinFree_ShipsNonZeroAndRefusesWhatItMust(t *testing.T) {
	cfg, err := loadAndValidate(t, "")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.JobMinFreeGB != DefaultJobMinFreeGB || DefaultJobMinFreeGB < 1 {
		t.Fatalf("job_min_free_gb defaults to %d (DefaultJobMinFreeGB %d), want a non-zero shipped margin",
			cfg.JobMinFreeGB, DefaultJobMinFreeGB)
	}
	if got := cfg.JobMinFreeBytes(); got != uint64(DefaultJobMinFreeGB)<<30 {
		t.Fatalf("the shipped margin is %d byte(s), want %d GiB", got, DefaultJobMinFreeGB)
	}

	zero, err := loadAndValidate(t, "job_min_free_gb: 0\n")
	if err != nil {
		t.Fatalf("job_min_free_gb: 0 was refused: %v", err)
	}
	if zero.JobMinFreeBytes() != 0 {
		t.Fatalf("job_min_free_gb: 0 is a margin of %d byte(s), want none", zero.JobMinFreeBytes())
	}
	three, err := loadAndValidate(t, "job_min_free_gb: 3\n")
	if err != nil {
		t.Fatalf("job_min_free_gb: 3 was refused: %v", err)
	}
	if three.JobMinFreeBytes() != 3<<30 {
		t.Fatalf("job_min_free_gb: 3 is a margin of %d byte(s), want %d", three.JobMinFreeBytes(), 3<<30)
	}

	for _, tc := range []struct{ name, body string }{
		{"a negative margin", "job_min_free_gb: -1\n"},
		{"a non-whole margin", "job_min_free_gb: 1.5\n"},
		{"a word", "job_min_free_gb: lots\n"},
		{"a boolean", "job_min_free_gb: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadAndValidate(t, tc.body)
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if !strings.Contains(err.Error(), "job_min_free_gb") {
				t.Fatalf("the refusal does not name job_min_free_gb: %v", err)
			}
		})
	}

	t.Run("inside a library_roots entry it is refused, not silently ignored", func(t *testing.T) {
		if _, err := load(t, "library_roots:\n  - path: /mnt/tv\n    job_min_free_gb: 4\n"); err == nil {
			t.Fatal("job_min_free_gb inside a root entry was accepted")
		}
	})
}

// The margin converts to bytes without wrapping: a value constructed in code below zero is
// no margin, and one too large to express in bytes is every byte there is - which refuses
// every job rather than wrapping to a small margin nobody wrote.
func TestJobMinFreeBytes_NeverWraps(t *testing.T) {
	for _, tc := range []struct {
		gb   int
		want uint64
	}{
		{-5, 0},
		{0, 0},
		{1, 1 << 30},
		{math.MaxInt, math.MaxUint64},
	} {
		if got := (&Config{JobMinFreeGB: tc.gb}).JobMinFreeBytes(); got != tc.want {
			t.Errorf("JobMinFreeGB %d = %d byte(s), want %d", tc.gb, got, tc.want)
		}
	}
}

// The shipped example documents the key with the default this build ships.
func TestConfigExample_DocumentsJobMinFree(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("reading the shipped example: %v", err)
	}
	if want := "# job_min_free_gb: 1 "; !strings.Contains(string(b), want) {
		t.Errorf("config.example.yaml does not carry %q", want)
	}
	if d := defaultLayer()[jobMinFreeKey]; d != 1 {
		t.Errorf("the shipped default for job_min_free_gb is %v, not the 1 the example documents", d)
	}
}
