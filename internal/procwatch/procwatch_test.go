package procwatch

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestJudge_OnlyAProcessNothingMovesInIsStuck runs one hour of one-minute samples under a limit of
// 30 minutes. Each case names the healthy phase it stands for.
func TestJudge_OnlyAProcessNothingMovesInIsStuck(t *testing.T) {
	const minute = time.Minute
	idle := func(int) sample { return sample{cpu: time.Hour, io: 1 << 30, size: 1 << 20} }
	never := func(int) bool { return false }
	for _, tc := range []struct {
		name    string
		sample  func(i int) sample
		moved   func(i int) bool
		unread  func(i int) bool
		elapsed time.Duration
		stuckAt int // the sample at which it is stuck, 0 for never
	}{
		{name: "nothing moves", sample: idle, stuckAt: 30},
		{name: "the position moves once, at minute 20", sample: idle,
			moved: func(i int) bool { return i == 20 }, stuckAt: 50},
		{name: "a slow preset: only CPU time grows", sample: func(i int) sample {
			return sample{cpu: time.Duration(i) * minute}
		}},
		{name: "a trailer or a subtitle stream: only the output grows", sample: func(i int) sample {
			return sample{size: int64(i)}
		}},
		{name: "faststart: only I/O grows", sample: func(i int) sample {
			return sample{io: int64(i) << 20}
		}},
		{name: "a stuck ffmpeg's own progress reports are not I/O", sample: func(i int) sample {
			return sample{io: int64(i) * 60 << 10, cpu: time.Duration(i) * 100 * time.Millisecond}
		}, stuckAt: 30},
		{name: "the CPU time goes back at minute 20, as when a child ends", sample: func(i int) sample {
			if i < 20 {
				return sample{cpu: time.Hour}
			}
			return sample{cpu: time.Minute}
		}, stuckAt: 50},
		{name: "the I/O count goes back at minute 20", sample: func(i int) sample {
			if i < 20 {
				return sample{io: 1 << 40}
			}
			return sample{io: 1 << 30}
		}, stuckAt: 50},
		{name: "a stopped process", sample: func(int) sample { return sample{stopped: true} }},
		{name: "stopped from minute 10 to 40", sample: func(i int) sample {
			return sample{stopped: i > 10 && i <= 40}
		}, stuckAt: 60},
		{name: "a machine that slept five hours between samples counts one step", sample: idle,
			elapsed: 5 * time.Hour, stuckAt: 15},
		{name: "a sample that cannot be read starts again", sample: idle,
			unread: func(i int) bool { return i%20 == 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.moved == nil {
				tc.moved = never
			}
			if tc.unread == nil {
				tc.unread = never
			}
			if tc.elapsed == 0 {
				tc.elapsed = minute
			}
			j := judge{limit: 30 * minute, most: 2 * minute}
			got := 0
			for i := 0; i <= 60 && got == 0; i++ {
				if j.step(tc.sample(i), !tc.unread(i), tc.moved(i), tc.elapsed) {
					got = i
				}
			}
			if got != tc.stuckAt {
				t.Errorf("stuck at sample %d, want %d", got, tc.stuckAt)
			}
		})
	}
}

// child runs script under sh and a watch, waits, and returns the stall, the time it took and Wait's error.
func child(t *testing.T, script string, o Options) (*StallError, time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Dir = t.TempDir()
	var out bytes.Buffer
	cmd.Stdout = &out
	Contain(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	w := Start(cmd.Process, o)
	err := cmd.Wait()
	stall := w.Stop()
	if ctx.Err() != nil {
		t.Fatal("the child was still running at the test's own deadline")
	}
	return stall, time.Since(began), err
}

func fast() Options {
	return Options{Limit: 600 * time.Millisecond, Every: 50 * time.Millisecond, Grace: 300 * time.Millisecond}
}

func TestWatch_EndsAStuckProcessAndWhatItStarted(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pid")
	for name, script := range map[string]string{
		"it ends when asked": "exec sleep 300",
		"it ignores SIGTERM": "trap '' TERM; sleep 300; sleep 300",
		// The grandchild ignores SIGTERM and holds the output pipe after its parent has gone.
		"a grandchild holds the pipe": "(trap '' TERM; echo $$ >/dev/null; sleep 300; sleep 300) & echo $! > " +
			pidfile + "; wait",
	} {
		t.Run(name, func(t *testing.T) {
			stall, took, err := child(t, script, fast())
			if stall == nil || stall.Quiet < 600*time.Millisecond {
				t.Fatalf("stall %v (Wait: %v), want one of at least the limit", stall, err)
			}
			if took > 20*time.Second {
				t.Errorf("it took %v to end", took)
			}
		})
	}
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	assertGone(t, pid)
}

func assertGone(t *testing.T, pid int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if s, ok := readStat("/proc", pid); !ok || s.state == "Z" {
			return
		}
	}
	t.Errorf("process %d was left running", pid)
}

func TestWatch_LeavesALiveProcessAlone(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	grows := fast()
	grows.Output = out
	for _, tc := range []struct {
		name, script string
		o            Options
	}{
		{"it uses the CPU and nothing else", "end=$(($(date +%s)+3)); while [ $(date +%s) -lt $end ]; do :; done", fast()},
		{"only its output grows", "for i in 1 2 3 4 5 6 7 8; do echo x >> " + out + "; sleep 0.2; done", grows},
		{"unreadable /proc", "sleep 2", Options{Limit: 600 * time.Millisecond, Every: 50 * time.Millisecond,
			ProcRoot: t.TempDir()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if stall, _, err := child(t, tc.script, tc.o); stall != nil || err != nil {
				t.Errorf("stall %v, Wait %v; want the process left to finish", stall, err)
			}
		})
	}
}

// A stopped process is off the clock, and one that goes on afterwards is not ended.
func TestWatch_AStoppedProcessIsNotStuck(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "sleep", "300")
	Contain(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	w := Start(cmd.Process, fast())
	time.Sleep(2 * time.Second)
	if s, ok := readStat("/proc", cmd.Process.Pid); !ok || s.state != "T" {
		t.Errorf("the stopped process is %+v, want it still there and stopped", s)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if stall := w.Stop(); stall != nil {
		t.Errorf("a stopped process was ended: %v", stall)
	}
}

// A cancelled context still ends the process, with what it started, and is no stall.
func TestContain_CancelTakesTheDescendants(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 300 & echo $!; wait")
	r, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	Contain(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 32)
	n, err := r.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	if err != nil {
		t.Fatal(err)
	}
	w := Start(cmd.Process, fast())
	cancel()
	if err := cmd.Wait(); err == nil || errors.Is(err, exec.ErrWaitDelay) {
		t.Errorf("Wait = %v, want the cancelled process's own error", err)
	}
	if stall := w.Stop(); stall != nil {
		t.Errorf("a cancelled process was called stalled: %v", stall)
	}
	assertGone(t, pid)
}

// TestStart_TheDefaultsProductionRunsWith: 30 minutes is what docs/encode-stall.md argues for.
func TestStart_TheDefaultsProductionRunsWith(t *testing.T) {
	cmd := sleeper(t)
	w := Start(cmd.Process, Options{})
	defer w.Stop()
	if o := w.o; o.Limit != 30*time.Minute || o.Every != 5*time.Second || o.Grace != 5*time.Second || o.ProcRoot != "/proc" ||
		o.patience != time.Second {
		t.Errorf("limit %v, every %v, grace %v, proc %q, patience %v", o.Limit, o.Every, o.Grace, o.ProcRoot, o.patience)
	}
}

// sleeper is a process that does nothing until the test ends.
func sleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

func alive(pid int) bool {
	s, ok := readStat("/proc", pid)
	return ok && s.state != "Z"
}

// procEntry writes the /proc entry of one process: ticks of CPU time in each of the four counters,
// and io bytes in each of the two, or no io file for a negative io.
func procEntry(t *testing.T, root string, pid, parent int, state, start string, ticks, io int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := strconv.Itoa(ticks)
	line := strconv.Itoa(pid) + " (a) b) " + state + " " + strconv.Itoa(parent) + strings.Repeat(" 7", 9) +
		strings.Repeat(" "+c, 4) + " 7 7 7 7 " + start + " 7\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if io < 0 {
		return
	}
	n := strconv.Itoa(io)
	if err := os.WriteFile(filepath.Join(dir, "io"), []byte("rchar: "+n+"\nwchar: "+n+"\nsyscr: 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRead_CountsTheWholeTreeAndNothingElse(t *testing.T) {
	root := t.TempDir()
	procEntry(t, root, 100, 1, "S", "5", 1, 10)
	procEntry(t, root, 101, 100, "S", "5", 100, 1000)
	procEntry(t, root, 102, 101, "T", "5", 10000, 100000)
	procEntry(t, root, 200, 1, "S", "5", 1000000, 10000000)
	got, err := read(root, 100)
	want := sample{cpu: 4 * 10101 * clockTick, io: 2 * 101010, stopped: true}
	if err != nil || got != want {
		t.Errorf("read %+v (%v), want %+v", got, err, want)
	}
}

// TestWatch_ABlindWatchEndsNothingAndSaysSoOnce: a process whose io file cannot be read has not been
// seen doing nothing.
func TestWatch_ABlindWatchEndsNothingAndSaysSoOnce(t *testing.T) {
	cmd, root := sleeper(t), t.TempDir()
	procEntry(t, root, cmd.Process.Pid, 1, "S", "5", 1, -1)
	var logs bytes.Buffer
	o := fast()
	o.ProcRoot, o.Log = root, slog.New(slog.NewTextHandler(&logs, nil))
	w := Start(cmd.Process, o)
	time.Sleep(2 * time.Second)
	if stall := w.Stop(); stall != nil || !alive(cmd.Process.Pid) {
		t.Errorf("the process was ended unseen: %v", stall)
	}
	if n := strings.Count(logs.String(), "cannot be watched"); n != 1 {
		t.Errorf("%d records, want 1: %s", n, logs.String())
	}
}

// deadMount is a stat that does not answer until it is released, and counts its callers.
type deadMount struct {
	back  chan struct{}
	calls atomic.Int32
}

func (d *deadMount) stat(path string) (os.FileInfo, error) {
	d.calls.Add(1)
	<-d.back
	return os.Stat(path)
}

// TestWatch_AnOutputOnAMountThatDoesNotAnswer: the look at the output blocks neither the watch nor
// Stop, looks do not pile up, and nothing is ended while there is no answer. Once the mount is back
// a process that is still stuck is ended.
func TestWatch_AnOutputOnAMountThatDoesNotAnswer(t *testing.T) {
	watch := func(t *testing.T) (*exec.Cmd, *deadMount, *Watch) {
		cmd, d := sleeper(t), &deadMount{back: make(chan struct{})}
		o := fast()
		o.Output, o.stat, o.patience = filepath.Join(t.TempDir(), "out"), d.stat, 20*time.Millisecond
		return cmd, d, Start(cmd.Process, o)
	}
	t.Run("then it is back", func(t *testing.T) {
		cmd, d, w := watch(t)
		time.Sleep(3 * time.Second)
		if !alive(cmd.Process.Pid) {
			t.Error("the process was ended while its output could not be looked at")
		}
		if n := d.calls.Load(); n != 1 {
			t.Errorf("%d looks outstanding, want 1", n)
		}
		close(d.back)
		assertGone(t, cmd.Process.Pid)
		if stall := w.Stop(); stall == nil {
			t.Error("no stall after the mount came back")
		}
	})
	t.Run("Stop does not wait for it", func(t *testing.T) {
		_, d, w := watch(t)
		defer close(d.back)
		time.Sleep(300 * time.Millisecond)
		stopped := make(chan *StallError, 1)
		go func() { stopped <- w.Stop() }()
		select {
		case stall := <-stopped:
			if stall != nil {
				t.Errorf("stall %v", stall)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Stop waits for the mount")
		}
	})
}

// A pid is reused: only the process that was seen is signalled.
func TestSignals_DoNotReachAStranger(t *testing.T) {
	stranger := sleeper(t).Process.Pid
	s, ok := readStat("/proc", stranger)
	if !ok {
		t.Fatal("no stat of a live process")
	}
	s.start += "1"
	signalAll("/proc", []stat{s}, syscall.SIGKILL)

	// ended has been waited for, and its pid now has the stranger as its child.
	ended := exec.Command("true")
	if err := ended.Run(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	procEntry(t, root, ended.Process.Pid, 1, "S", "5", 1, 1)
	procEntry(t, root, stranger, ended.Process.Pid, "S", "5", 1, 1)
	if below, err := signalTree(root, ended.Process, syscall.SIGKILL); err == nil || below != nil {
		t.Errorf("an ended process was signalled: %v, %v", below, err)
	}
	time.Sleep(200 * time.Millisecond)
	if !alive(stranger) {
		t.Error("a process that only shares a pid was killed")
	}
}

// TestLimitForTests_IsTheDefaultOfATestBinaryOnly: a watch that names no limit takes it, and a
// program that is not a test cannot set it.
func TestLimitForTests_IsTheDefaultOfATestBinaryOnly(t *testing.T) {
	defer LimitForTests(limit)
	LimitForTests(fast().Limit)
	o := fast()
	o.Limit = 0
	if stall, _, err := child(t, "exec sleep 300", o); stall == nil {
		t.Errorf("no stall (Wait: %v), want the limit set for tests to end it", err)
	}
	defer func() {
		if recover() == nil || limit != fast().Limit {
			t.Errorf("a program that is not a test set the limit to %v", limit)
		}
	}()
	limitForTests(time.Nanosecond, false)
}
