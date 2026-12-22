//go:build linux

package diskfree

import (
	"errors"
	"math"
	"syscall"
	"testing"
)

// AC-B9 and AC-B15, one layer down: the arithmetic the two refusals' number is made of,
// over filesystem shapes no test machine can be made to have.
//
// Two decisions live in three lines, and both are invisible on the filesystems a test
// actually runs on: a tmpfs reserves nothing for root, so f_bavail and f_bfree are
// equal there and a reading of either passes; and no filesystem in the container
// answers with an unusable block size at all. Constructing the struct is the only way
// to execute either, and both are decisions an operator's original rests on.
func TestFromStatfs_CountsTheBlocksAvailableToAnUnprivilegedProcess(t *testing.T) {
	// A default ext4's shape: 5% of the device held back for root. Bavail and Bfree
	// differ, so the two readings differ by the whole reserve and only one of them is
	// space holdfast can write into.
	st := syscall.Statfs_t{Bsize: 4096, Blocks: 250_000, Bfree: 100_000, Bavail: 87_500}

	got, err := fromStatfs(st)
	if err != nil {
		t.Fatalf("fromStatfs: %v", err)
	}
	if want := uint64(87_500 * 4096); got != want {
		t.Errorf("fromStatfs = %d, want %d", got, want)
	}
	if reserved := uint64(100_000 * 4096); got == reserved {
		t.Errorf("fromStatfs counted the blocks a filesystem reserves for root (%d); holdfast "+
			"cannot write into those, so a floor measured against them passes on a device the "+
			"encode then fails on", reserved)
	}
}

// No usable block size is a REFUSAL and not a number. There is no arithmetic to do from
// it: 0 would read to every caller as a full device and a large number as plenty of
// room, and both are inventions about storage nobody measured.
func TestFromStatfs_RefusesAFilesystemWithNoUsableBlockSize(t *testing.T) {
	for _, bsize := range []int64{0, -1, -4096} {
		st := syscall.Statfs_t{Bavail: 1_000_000}
		st.Bsize = int64(bsize)

		got, err := fromStatfs(st)
		if !errors.Is(err, errNoBlockSize) {
			t.Errorf("f_bsize=%d: fromStatfs = (%d, %v), want the no-block-size refusal", bsize, got, err)
		}
		if got != 0 {
			t.Errorf("f_bsize=%d: fromStatfs returned %d alongside its refusal", bsize, got)
		}
	}
}

// The unit f_bavail is counted in is f_frsize, and f_bsize only where that is 0. A test
// machine's filesystems answer with the two equal, so only a constructed answer can tell
// the readings apart. "Smaller" is the dangerous direction: f_bsize there reports 32 times
// the room there is, and a job is admitted that does not fit.
func TestFromStatfs_CountsBlocksInFragmentSizeUnits(t *testing.T) {
	for _, c := range []struct {
		name                  string
		frsize, bsize, bavail uint64
		want                  uint64
	}{
		{"f_frsize smaller than f_bsize", 4096, 131072, 1000, 4096 * 1000},
		{"f_frsize equal to f_bsize", 4096, 4096, 1000, 4096 * 1000},
		{"f_frsize larger than f_bsize", 65536, 4096, 1000, 65536 * 1000},
		{"no f_frsize", 0, 4096, 1000, 4096 * 1000},
		{"no f_bsize", 4096, 0, 1000, 4096 * 1000},
		{"a full filesystem", 4096, 131072, 0, 0},
		{"the largest product that fits", 4096, 4096, 1<<52 - 1, math.MaxUint64 - 4095},
		{"one block past it", 4096, 4096, 1 << 52, math.MaxUint64},
		{"every block count there is", 4096, 4096, math.MaxUint64, math.MaxUint64},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := syscall.Statfs_t{Bavail: c.bavail}
			st.Frsize, st.Bsize = int64(c.frsize), int64(c.bsize)
			got, err := fromStatfs(st)
			if err != nil || got != c.want {
				t.Errorf("fromStatfs = (%d, %v), want (%d, nil)", got, err, c.want)
			}
		})
	}
}

// A negative f_frsize is not "not set": it is an answer with no meaning, and guessing at
// f_bsize instead would be a figure nobody reported.
func TestFromStatfs_RefusesANegativeFragmentSize(t *testing.T) {
	st := syscall.Statfs_t{Bsize: 4096, Frsize: -1, Bavail: 1000}
	if got, err := fromStatfs(st); !errors.Is(err, errNoBlockSize) || got != 0 {
		t.Errorf("fromStatfs = (%d, %v), want the no-block-size refusal", got, err)
	}
}
