// Package procwatch ends a child process that has stopped doing anything, or whose output has
// outgrown what its caller can use, and bounds how long what it leaves behind can hold its caller.
//
// A process is STUCK when nothing it does has moved for the whole limit: no progress its caller
// saw, no change in its output's size, next to no CPU time and next to no I/O. How long it has
// run is never asked, so a slow encode is not a stuck one (docs/encode-stall.md).
package procwatch

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	// DefaultLimit is how long nothing may move. docs/encode-stall.md says what it rests on.
	DefaultLimit = 30 * time.Minute
	// PipeDelay is how long after a process has ended a pipe something else still holds open is
	// waited for.
	PipeDelay = 5 * time.Second

	defaultEvery = 5 * time.Second
	defaultGrace = 5 * time.Second

	// idleCPUShare is the part of the limit a process must spend on a CPU to count as moving: one
	// hundredth of one core. A stuck ffmpeg still wakes to write its progress reports.
	idleCPUShare = 100
	// idleIO is the bytes read and written that count as moving. Half an hour of ffmpeg's own
	// progress reports is under 2 MiB.
	idleIO = 16 << 20

	// blindLooks is how many looks in a row fail before that is said. One can fail because the
	// process has just ended.
	blindLooks = 3
	// defaultPatience is how long one look waits for the output's size.
	defaultPatience = time.Second
)

// StallError is the error of a process that was ended because it was stuck. It is always a
// failure, whatever the process's exit status was.
type StallError struct {
	// Quiet is how long nothing had moved.
	Quiet time.Duration
}

func (e *StallError) Error() string {
	return fmt.Sprintf("stalled: for %s it reported no progress, its output did not change size, and it used "+
		"next to no CPU time and did next to no I/O, so it was ended", e.Quiet.Round(time.Second))
}

// Options are one watch's settings. The zero value of each but Output is its default.
type Options struct {
	// Output is the file the process writes, "" where there is none.
	Output string
	// MaxSize is the largest size Output may have: a process whose output is larger is ended. 0 is
	// no limit.
	MaxSize int64
	Limit   time.Duration
	// Every is how often the process is looked at, and Grace how long it has to end after SIGTERM.
	Every, Grace time.Duration
	// ProcRoot replaces /proc.
	ProcRoot string
	// Log takes the one record of a watch that cannot see its process. nil is slog.Default().
	Log *slog.Logger

	// stat replaces the look at Output, and patience how long its answer is waited for.
	stat     func(string) (os.FileInfo, error)
	patience time.Duration
}

// Contain makes a cancelled cmd take its descendants with it, and stops one that outlives cmd
// from holding Wait open through an inherited pipe. cmd is one of exec.CommandContext, not started yet.
//
// The descendants are found by their parent and are not put in a process group of their own: a
// signal to holdfast's group would then no longer reach its encoder.
func Contain(cmd *exec.Cmd) {
	cmd.WaitDelay = PipeDelay
	cmd.Cancel = func() error {
		_, err := signalTree("/proc", cmd.Process, syscall.SIGKILL)
		return err
	}
}

// limit is the Limit of Options that give none.
var limit = DefaultLimit

// LimitForTests replaces DefaultLimit in a test binary, so that a stuck ffmpeg fails its own test by
// name instead of the package by its time limit. It panics in any other program. Call it in TestMain.
func LimitForTests(d time.Duration) { limitForTests(d, testing.Testing()) }

func limitForTests(d time.Duration, underTest bool) {
	if !underTest {
		panic("procwatch: LimitForTests is for tests only")
	}
	limit = d
}

// Watch is one process being watched.
type Watch struct {
	o      Options
	p      *os.Process
	moved  atomic.Bool
	exited chan struct{}
	done   chan struct{}
	// stall and oversize are written before done is closed, and read only after.
	stall    *StallError
	oversize int64
}

// Start watches p until Stop.
func Start(p *os.Process, o Options) *Watch {
	if o.Limit <= 0 {
		o.Limit = limit
	}
	if o.Every <= 0 {
		o.Every = defaultEvery
	}
	if o.Grace <= 0 {
		o.Grace = defaultGrace
	}
	if o.ProcRoot == "" {
		o.ProcRoot = "/proc"
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.stat == nil {
		o.stat = os.Stat
	}
	if o.patience <= 0 {
		o.patience = defaultPatience
	}
	w := &Watch{o: o, p: p, exited: make(chan struct{}), done: make(chan struct{})}
	go w.run()
	return w
}

// Moved says the caller saw the process make progress.
func (w *Watch) Moved() { w.moved.Store(true) }

// Stop ends the watch once the process has been waited for, and returns the stall the watch
// ended it for, or nil.
func (w *Watch) Stop() *StallError {
	close(w.exited)
	<-w.done
	return w.stall
}

// Oversize is the size over MaxSize that the watch ended the process for, or 0. Call it after Stop.
func (w *Watch) Oversize() int64 { return w.oversize }

func (w *Watch) run() {
	defer close(w.done)
	tick := time.NewTicker(w.o.Every)
	defer tick.Stop()
	j := judge{limit: w.o.Limit, most: 2 * w.o.Every}
	size := sizer{path: w.o.Output, stat: w.o.stat, patience: w.o.patience}
	last, blind := time.Now(), 0
	for {
		select {
		case <-w.exited:
			return
		case <-tick.C:
		}
		now := time.Now()
		s, err := read(w.o.ProcRoot, w.p.Pid)
		if err == nil {
			blind = 0
		} else if blind++; blind == blindLooks {
			w.o.Log.Warn("a child process cannot be watched for a stall: its /proc entry cannot be read",
				"pid", w.p.Pid, "err", err.Error())
		}
		seen := false
		s.size, seen = size.look()
		if w.o.MaxSize > 0 && s.size > w.o.MaxSize {
			w.oversize = s.size
			w.end()
			return
		}
		stuck := j.step(s, err == nil && seen, w.moved.Swap(false), now.Sub(last))
		last = now
		if stuck {
			w.stall = &StallError{Quiet: j.quiet}
			w.end()
			return
		}
	}
}

// end asks the process and its descendants to stop, then kills what is left of them.
func (w *Watch) end() {
	below, _ := signalTree(w.o.ProcRoot, w.p, syscall.SIGTERM)
	select {
	case <-w.exited:
	case <-time.After(w.o.Grace):
		_, _ = signalTree(w.o.ProcRoot, w.p, syscall.SIGKILL)
	}
	// Those that outlived their parent are nobody's descendants now.
	signalAll(w.o.ProcRoot, below, syscall.SIGKILL)
}

// signalTree signals p and its descendants, and returns those. A process that has been waited for has
// none: its pid may be another's by now. p.Signal tells, and the pid was still p's before a signal
// that reached p.
func signalTree(root string, p *os.Process, sig syscall.Signal) ([]stat, error) {
	below := descendants(root, p.Pid)
	if err := p.Signal(sig); err != nil {
		return nil, err
	}
	signalAll(root, below, sig)
	return below, nil
}

// sizer looks at a file's size without waiting on its filesystem: a mount that does not answer
// blocks a stat for as long as it is away. At most one look is outstanding.
type sizer struct {
	path     string
	stat     func(string) (os.FileInfo, error)
	patience time.Duration
	answer   chan sizeAnswer
}

type sizeAnswer struct {
	size int64
	ok   bool
}

// look returns the size, 0 for a file that is not there. ok is false where no answer came within
// patience.
func (z *sizer) look() (size int64, ok bool) {
	if z.path == "" {
		return 0, true
	}
	if z.answer == nil {
		answer := make(chan sizeAnswer, 1)
		z.answer = answer
		go func() {
			fi, err := z.stat(z.path)
			if err == nil {
				answer <- sizeAnswer{fi.Size(), true}
				return
			}
			answer <- sizeAnswer{0, errors.Is(err, fs.ErrNotExist)}
		}()
	}
	late := time.NewTimer(z.patience)
	defer late.Stop()
	select {
	case a := <-z.answer:
		z.answer = nil
		return a.size, a.ok
	case <-late.C:
		return 0, false
	}
}

// sample is what a process and its descendants have done so far.
type sample struct {
	cpu     time.Duration
	io      int64
	size    int64
	stopped bool
}

// judge decides from successive samples whether a process is stuck.
type judge struct {
	limit time.Duration
	// most is the longest one step may count for: the time since the last step can hold a pause
	// of this process too, in which the watched one could not move either.
	most time.Duration

	have  bool
	mark  sample
	quiet time.Duration
}

// step takes the sample made elapsed after the last one and reports whether the process is stuck.
// A sample that could not be read (ok false) decides nothing, so it never ends a process.
func (j *judge) step(s sample, ok, moved bool, elapsed time.Duration) bool {
	switch {
	case !ok:
		j.have, j.quiet = false, 0
		return false
	case !j.have || moved || s.size != j.mark.size ||
		s.cpu < j.mark.cpu || s.cpu-j.mark.cpu >= j.limit/idleCPUShare ||
		s.io < j.mark.io || s.io-j.mark.io >= idleIO:
		j.have, j.mark, j.quiet = true, s, 0
		return false
	case s.stopped:
		return false
	}
	j.quiet += min(elapsed, j.most)
	return j.quiet >= j.limit
}
