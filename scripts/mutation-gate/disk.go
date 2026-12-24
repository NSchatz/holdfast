package main

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/NSchatz/holdfast/internal/diskfree"
)

const (
	// lowDisk is the free space below which a run's verdicts are not believed. A mutant's test
	// binary is linked in the temp directory, 33 MB for internal/engine and one per worker.
	lowDisk = 512 << 20
	// sweepAge is how old a compiled mutant has to be before it is removed. The runner gives a
	// build two minutes, so nothing that old is still being linked.
	sweepAge = 3 * time.Minute
	// sweepSize leaves the many small entries of the build cache alone.
	sweepSize = 1 << 20
)

// diskWatch looks after the disk while mutants are judged: a test that cannot write its file
// fails, and a failed test is a kill.
//
// It keeps the least free space it saw. And where the build cache is this run's alone, it removes
// what the mutants left there: every mutant is a package compiled once and never read again, 40 MB
// for one of internal/engine, so a thousand of them are more than a hosted runner has.
type diskWatch struct {
	dirs  []string        // where builds and tests write
	cache string          // the build cache to sweep; "" when others use it too
	had   map[string]bool // what was in it before the first mutant

	mu    sync.Mutex
	least map[string]uint64
}

func newDiskWatch(cache string, dirs ...string) *diskWatch {
	d := &diskWatch{dirs: dirs, cache: cache, had: map[string]bool{}, least: map[string]uint64{}}
	for _, f := range d.compiled() {
		d.had[f] = true
	}
	d.look()
	return d
}

// compiled lists the large files of the build cache.
func (d *diskWatch) compiled() []string {
	if d.cache == "" {
		return nil
	}
	var out []string
	files, _ := filepath.Glob(filepath.Join(d.cache, "[0-9a-f][0-9a-f]", "*-d"))
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.Size() >= sweepSize {
			out = append(out, f)
		}
	}
	return out
}

// sweep removes the packages compiled for mutants that are judged by now. The go command reads
// a missing entry as one it never had.
func (d *diskWatch) sweep(now time.Time) {
	for _, f := range d.compiled() {
		if fi, err := os.Stat(f); err == nil && !d.had[f] && now.Sub(fi.ModTime()) > sweepAge {
			_ = os.Remove(f)
		}
	}
}

// look takes the free space as it is now. A platform that cannot say leaves the watch blind, and
// least answers for the directories that could.
func (d *diskWatch) look() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, dir := range d.dirs {
		free, err := diskfree.Bytes(dir)
		if err != nil {
			continue
		}
		if was, ok := d.least[dir]; !ok || free < was {
			d.least[dir] = free
		}
	}
}

// lowest is the directory that came nearest to full, and how near.
func (d *diskWatch) lowest() (dir string, free uint64, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, at := range d.dirs {
		if v, ok := d.least[at]; ok && (!known || v < free) {
			dir, free, known = at, v, true
		}
	}
	return dir, free, known
}
