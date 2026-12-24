package procwatch

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// clockTick is the unit of the CPU times in /proc/<pid>/stat: USER_HZ, 100 a second on every
// Linux architecture holdfast is built for.
const clockTick = time.Second / 100

// stat is what one /proc/<pid>/stat says. start, with the pid, names one process: a pid is reused.
type stat struct {
	pid, parent int
	state       string
	cpu         time.Duration
	start       string
}

func readStat(root string, pid int) (stat, bool) {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return stat{}, false
	}
	// The second field is the name in parentheses, and may itself hold spaces and parentheses.
	i := strings.LastIndexByte(string(b), ')')
	f := strings.Fields(string(b)[i+1:])
	if i < 0 || len(f) < 20 {
		return stat{}, false
	}
	s := stat{pid: pid, state: f[0], start: f[19]}
	if s.parent, err = strconv.Atoi(f[1]); err != nil {
		return stat{}, false
	}
	// utime, stime, and the same of the children it has waited for.
	for _, v := range f[11:15] {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return stat{}, false
		}
		s.cpu += time.Duration(n) * clockTick
	}
	return s, true
}

// readIO is the bytes a process has read and written, whatever they were read from.
func readIO(root string, pid int) (int64, error) {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "io"))
	if err != nil {
		return 0, err
	}
	var sum int64
	found := 0
	for line := range strings.Lines(string(b)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
		if k != "rchar" && k != "wchar" {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, err
		}
		sum += n
		found++
	}
	if found != 2 {
		return 0, fmt.Errorf("/proc/%d/io names no rchar and wchar", pid)
	}
	return sum, nil
}

// read samples pid and its descendants, all but the output's size. It fails unless pid itself could
// be read whole.
func read(root string, pid int) (s sample, err error) {
	self, ok := readStat(root, pid)
	if !ok {
		return sample{}, fmt.Errorf("/proc/%d/stat cannot be read", pid)
	}
	if s.io, err = readIO(root, pid); err != nil {
		return sample{}, err
	}
	for _, p := range append(descendants(root, pid), self) {
		s.cpu += p.cpu
		s.stopped = s.stopped || p.state == "T" || p.state == "t"
		if p.pid != pid {
			n, _ := readIO(root, p.pid)
			s.io += n
		}
	}
	return s, nil
}

// descendants is every process below pid.
func descendants(root string, pid int) []stat {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	children := map[int][]stat{}
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if s, ok := readStat(root, n); ok {
			children[s.parent] = append(children[s.parent], s)
		}
	}
	var out []stat
	seen := map[int]bool{pid: true}
	for next := []int{pid}; len(next) > 0; next = next[1:] {
		for _, c := range children[next[0]] {
			if !seen[c.pid] {
				seen[c.pid] = true
				out, next = append(out, c), append(next, c.pid)
			}
		}
	}
	return out
}

// signalAll signals each of ps that is still the process it was.
func signalAll(root string, ps []stat, sig syscall.Signal) {
	for _, p := range ps {
		if now, ok := readStat(root, p.pid); ok && now.start == p.start {
			_ = syscall.Kill(p.pid, sig)
		}
	}
}
