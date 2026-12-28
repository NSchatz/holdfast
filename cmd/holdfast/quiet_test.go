package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/server"
)

// SIGUSR1 (docs/quiet.md). The first half drives quietRest over the real controller with a name
// it only pretends to write, so each order of events can be forced. The second half runs the
// real daemon in a process of its own, signals it, and reads the name the kernel gives it.

// shortQuietEnv makes a child's quiet stretch seconds long (TestMain).
const shortQuietEnv = "HOLDFAST_TEST_SHORT_QUIET"

// quietBook is what a rest did, in order, and the world it did it in.
type quietBook struct {
	mu     sync.Mutex
	events []string
	name   string
	jobs   int
	// refuse answers an attempt to write a name.
	refuse func(name string) error
}

func (b *quietBook) note(e string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
}

func (b *quietBook) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.events)
}

func (b *quietBook) setJobs(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.jobs = n
}

func (b *quietBook) called() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.name
}

func (b *quietBook) await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never saw %s; what happened: %v", what, b.seen())
		}
	}
}

// startQuiet runs a quietRest over a real controller whose scan ends when scanOver is closed.
func startQuiet(t *testing.T, rest, grace time.Duration) (*quietBook, *server.Controller, *quietRest, chan struct{}) {
	t.Helper()
	old := quietTimes
	quietTimes.rest, quietTimes.grace, quietTimes.poll = rest, grace, time.Millisecond
	book := &quietBook{name: "holdfast", refuse: func(string) error { return nil }}
	scanOver := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	ctrl := server.NewController(ctx, func(ctx context.Context) error {
		book.note("scan")
		select {
		case <-scanOver:
		case <-ctx.Done():
		}
		return nil
	}, discardLog())
	q := newQuietRest(ctrl, func() int { book.mu.Lock(); defer book.mu.Unlock(); return book.jobs }, discardLog())
	q.readName = func() (string, error) { return book.called(), nil }
	q.writeName = func(name string) error {
		if err := book.refuse(name); err != nil {
			return err
		}
		if !ctrl.Paused() {
			t.Errorf("the name became %q while files are taken", name)
		}
		book.mu.Lock()
		defer book.mu.Unlock()
		book.name = name
		book.events = append(book.events, "name "+name)
		return nil
	}
	done := make(chan struct{})
	go func() { defer close(done); q.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		ctrl.Wait()
		quietTimes = old
	})
	return book, ctrl, q, scanOver
}

func TestQuiet_TheNameWaitsForTheScanAndForEveryJob(t *testing.T) {
	book, ctrl, q, scanOver := startQuiet(t, time.Hour, time.Hour)
	if started, why := ctrl.Rescan(); !started {
		t.Fatal(why)
	}
	book.setJobs(1)
	q.signals <- syscall.SIGUSR1
	book.await(t, "the feed held", ctrl.Paused)

	stays := func(why string) {
		t.Helper()
		time.Sleep(50 * time.Millisecond)
		if got := book.called(); got != "holdfast" {
			t.Fatalf("the name is %q while %s", got, why)
		}
	}
	stays("a scan runs and a job is in flight")
	close(scanOver)
	book.await(t, "the scan's end", func() bool { return !ctrl.Scanning() })
	stays("a job is in flight")
	book.setJobs(0)
	book.await(t, "the quiet name", func() bool { return book.called() == quietName })

	// Again while it rests: nothing changes.
	before := book.seen()
	q.signals <- syscall.SIGUSR1
	stillQuiet := func() {
		time.Sleep(50 * time.Millisecond)
		if after := book.seen(); !reflect.DeepEqual(before, after) || !ctrl.Paused() {
			t.Fatalf("a second signal changed something: %v, then %v", before, after)
		}
	}
	stillQuiet()
	// Nor does the control API end it.
	ctrl.Resume()
	stillQuiet()
	if started, why := ctrl.Rescan(); started || why != "resting" {
		t.Fatalf("a scan while it rests: started=%v, reason %q", started, why)
	}
}

func TestQuiet_ItsOwnNameComesBackBeforeAFileIsTaken(t *testing.T) {
	book, ctrl, q, scanOver := startQuiet(t, 20*time.Millisecond, 100*time.Millisecond)
	defer close(scanOver)
	q.signals <- syscall.SIGUSR1
	book.await(t, "its own name back", func() bool { return len(book.seen()) >= 2 })
	back := time.Now()
	book.await(t, "a scan", func() bool { return ctrl.Scanning() })
	if d := time.Since(back); d < 80*time.Millisecond {
		t.Errorf("files were taken %s after the name came back, want about the grace of 100 ms", d)
	}
	book.await(t, "the scan at work", func() bool { return len(book.seen()) >= 3 })
	if want, got := []string{"name " + quietName, "name holdfast", "scan"}, book.seen(); !reflect.DeepEqual(got, want) {
		t.Errorf("what happened, in order: %v, want %v", got, want)
	}
	if ctrl.Paused() {
		t.Error("the feed is still held after the rest")
	}
}

func TestQuiet_AnOperatorsPauseOutlastsTheRest(t *testing.T) {
	book, ctrl, q, _ := startQuiet(t, time.Millisecond, 30*time.Millisecond)
	ctrl.Pause()
	q.signals <- syscall.SIGUSR1
	book.await(t, "its own name back", func() bool { return len(book.seen()) >= 2 })
	time.Sleep(150 * time.Millisecond)
	if !ctrl.Paused() || ctrl.Scanning() {
		t.Error("the end of a rest ended the operator's pause")
	}
}

func TestQuiet_ASignalAfterTheNameCameBackMakesItQuietAgain(t *testing.T) {
	book, ctrl, q, _ := startQuiet(t, 20*time.Millisecond, 20*time.Second)
	q.signals <- syscall.SIGUSR1
	book.await(t, "its own name back", func() bool { return len(book.seen()) == 2 })
	q.signals <- syscall.SIGUSR1
	book.await(t, "the quiet name again", func() bool { return len(book.seen()) == 4 })
	want := []string{"name " + quietName, "name holdfast", "name " + quietName, "name holdfast"}
	if got := book.seen(); !reflect.DeepEqual(got, want) {
		t.Errorf("what happened, in order: %v, want %v", got, want)
	}
	if !ctrl.Paused() {
		t.Error("files were taken between the two")
	}
}

func TestQuiet_ANameThatCannotBeWritten(t *testing.T) {
	t.Run("the quiet one: files are taken again", func(t *testing.T) {
		book, ctrl, q, _ := startQuiet(t, time.Hour, time.Hour)
		book.refuse = func(string) error { return errors.New("read-only") }
		q.signals <- syscall.SIGUSR1
		book.await(t, "a scan", ctrl.Scanning)
		if ctrl.Paused() || book.called() != "holdfast" {
			t.Errorf("held=%v under the name %q", ctrl.Paused(), book.called())
		}
	})
	t.Run("its own: no file is taken until it can be", func(t *testing.T) {
		book, ctrl, q, _ := startQuiet(t, time.Millisecond, 5*time.Millisecond)
		tries := make(chan struct{}, 1000)
		may := make(chan struct{})
		book.refuse = func(name string) error {
			if name == quietName {
				return nil
			}
			tries <- struct{}{}
			select {
			case <-may:
				return nil
			default:
				return errors.New("busy")
			}
		}
		q.signals <- syscall.SIGUSR1
		for range 3 {
			<-tries
		}
		if !ctrl.Paused() || ctrl.Scanning() || book.called() != quietName {
			t.Fatalf("held=%v scanning=%v under the name %q", ctrl.Paused(), ctrl.Scanning(), book.called())
		}
		close(may)
		book.await(t, "a scan", ctrl.Scanning)
		if got := book.called(); got != "holdfast" {
			t.Errorf("files are taken under the name %q", got)
		}
	})
}

func TestQuiet_TheNameFitsTheKernelsField(t *testing.T) {
	if len(quietName) > 15 {
		t.Errorf("%q is %d bytes, the kernel keeps 15", quietName, len(quietName))
	}
}

// TestQuiet_TheCommandSignalsAServeOnly: anything else is left alone, and said so.
func TestQuiet_TheCommandSignalsAServeOnly(t *testing.T) {
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	for _, tc := range []struct {
		args []string
		code int
		says string
	}{
		{[]string{"quiet", "--pid", fmt.Sprint(other.Process.Pid)}, 1, "nothing was sent"},
		{[]string{"quiet", "--pid", fmt.Sprint(os.Getpid())}, 1, "nothing was sent"},
		{[]string{"quiet", "--pid", "2147483647"}, 1, "cannot be looked at"},
		{[]string{"quiet", "--pid", "0"}, 2, "no process id"},
		{[]string{"quiet", "--pid", "-1"}, 2, "no process id"},
		{[]string{"quiet", "now"}, 2, "takes no argument"},
	} {
		var out, errOut bytes.Buffer
		if code := dispatch(tc.args, &out, &errOut); code != tc.code || !strings.Contains(errOut.String(), tc.says) || out.Len() > 0 {
			t.Errorf("%v: exit %d, %q, %q; want %d and %q", tc.args, code, out.String(), errOut.String(), tc.code, tc.says)
		}
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the other process is gone: %v", err)
	}
}

// quietLab is a library of real clips, a configuration, and an ffmpeg that writes down every
// encode of a library file and waits in it while hold exists.
type quietLab struct {
	dir, lib, cfg, addr, hold, encoding, argv string
	env                                       []string
}

func newQuietLab(t *testing.T, extra string, clips ...string) *quietLab {
	t.Helper()
	dir := t.TempDir()
	l := &quietLab{
		dir: dir, lib: filepath.Join(dir, "media"), cfg: filepath.Join(dir, "config.yaml"), addr: freeAddr(t),
		hold: filepath.Join(dir, "hold"), encoding: filepath.Join(dir, "encoding"), argv: filepath.Join(dir, "argv"),
	}
	if err := os.MkdirAll(l.lib, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := exec.LookPath(envOr("HOLDFAST_FFMPEG", "ffmpeg"))
	if err != nil {
		t.Fatalf("::error:: ffmpeg required to build this fixture: %v", err)
	}
	for i, c := range clips {
		l.clip(t, c, i)
	}
	stub := filepath.Join(dir, "ffmpeg")
	l.write(t, stub, fmt.Sprintf(`#!/bin/sh
case "$*" in
*%[1]s/*libx265*)
  echo "$*" >> %[2]s
  : > %[3]s
  while [ -e %[4]s ]; do sleep 0.02; done ;;
esac
exec %[5]s "$@"
`, l.lib, l.argv, l.encoding, l.hold, real), 0o755)
	l.write(t, l.cfg, "library_roots:\n  - path: "+l.lib+"\n    watch: true\n    watch_settle_sec: 1\nstate_dir: "+
		filepath.Join(dir, "state")+"\nserver_addr: "+l.addr+"\nworkers: 1\nmin_bitrate_kbps: 0\n"+oneFrameThread+extra, 0o600)
	l.env = append(os.Environ(), subprocessEnv+"=1", shortQuietEnv+"=1", "HOLDFAST_FFMPEG="+stub)
	return l
}

func (l *quietLab) write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// clip writes one h264 source, outside the library first so a watch sees it whole.
func (l *quietLab) clip(t *testing.T, name string, seed int) {
	t.Helper()
	tmp := filepath.Join(l.dir, name)
	out, err := exec.Command(envOr("HOLDFAST_FFMPEG", "ffmpeg"), "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi",
		"-i", fmt.Sprintf("testsrc2=duration=%d:size=320x240:rate=10", 2+seed),
		"-c:v", "libx264", "-preset", "ultrafast", "-b:v", "8M", "-pix_fmt", "yuv420p", "--", tmp).CombinedOutput()
	if err != nil {
		t.Fatalf("build fixture: %v\n%s", err, out)
	}
	if err := os.Rename(tmp, filepath.Join(l.lib, name)); err != nil {
		t.Fatal(err)
	}
}

// daemon is one `holdfast serve` of its own.
type daemon struct {
	*quietLab
	cmd *exec.Cmd
	out bytes.Buffer
	own string
	// over is set once the process was waited for.
	over bool
}

func (l *quietLab) serve(t *testing.T) *daemon {
	t.Helper()
	d := &daemon{quietLab: l}
	d.cmd = exec.Command(os.Args[0], "serve", "--config", l.cfg)
	d.cmd.Env = l.env
	d.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	d.cmd.Stdout, d.cmd.Stderr = &d.out, &d.out
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.end(t, syscall.SIGKILL) })
	waitHTTP(t, "http://"+l.addr+"/api/summary", time.Minute)
	d.own = d.name(t)
	return d
}

// end signals the daemon's whole group, waits for it, and returns its exit code and log.
func (d *daemon) end(t *testing.T, sig syscall.Signal) (int, string) {
	t.Helper()
	if !d.over {
		target := d.cmd.Process.Pid
		if sig == syscall.SIGKILL {
			target = -target
		}
		_ = syscall.Kill(target, sig)
		_ = d.cmd.Wait()
		d.over = true
	}
	return d.cmd.ProcessState.ExitCode(), d.out.String()
}

func (d *daemon) signal(t *testing.T) {
	t.Helper()
	if code, out := cliProcess(t, "quiet", "--pid", fmt.Sprint(d.cmd.Process.Pid)); code != 0 || !strings.Contains(out, quietName) {
		t.Fatalf("holdfast quiet: exit %d: %s", code, out)
	}
}

// name is the name the kernel gives this process, as anything outside it reads it.
func (d *daemon) name(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", d.cmd.Process.Pid))
	if err != nil {
		t.Fatalf("the daemon is gone: %v", err)
	}
	return strings.TrimSpace(string(b))
}

func (d *daemon) await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_, log := d.end(t, syscall.SIGKILL)
			t.Fatalf("never saw %s; the log:\n%s", what, log)
		}
	}
}

func (d *daemon) awaitName(t *testing.T, name string) {
	t.Helper()
	d.await(t, "the name "+name, func() bool { return d.name(t) == name })
}

func isThere(path string) bool { _, err := os.Lstat(path); return err == nil }

// rows is the ledger's finished rows by file name, without what a clock or a path makes differ.
func (d *daemon) rows(t *testing.T) map[string]map[string]any {
	t.Helper()
	var got struct {
		Rows []map[string]any `json:"history"`
	}
	raw := httpGet(t, "http://"+d.addr+"/api/history")
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	rows := map[string]map[string]any{}
	for _, r := range got.Rows {
		p, _ := r["path"].(string)
		rows[filepath.Base(p)] = r
	}
	return rows
}

func (d *daemon) done(t *testing.T, name string) bool { return d.rows(t)[name]["status"] == "done" }

// library is every entry of the library with its inode, size and modification time.
func (l *quietLab) library(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(l.lib)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s %d %d %d\n", e.Name(), fi.Sys().(*syscall.Stat_t).Ino, fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String()
}

// TestQuiet_ServeFinishesTheFileAtWorkAndTakesNoOther is the whole of it over the real daemon:
// asked in the middle of an encode, with a second file waiting in the scan and a third one the
// watch reports meanwhile, it finishes the first - swapped, and recorded - before its name says
// so; nothing in the library moves under that name; and the other two follow once it is over.
func TestQuiet_ServeFinishesTheFileAtWorkAndTakesNoOther(t *testing.T) {
	l := newQuietLab(t, "vmaf_enable: false\n", "a.mkv", "b.mkv")
	l.write(t, l.hold, "", 0o600)
	d := l.serve(t)
	d.await(t, "the encode", func() bool { return isThere(l.encoding) })
	d.signal(t)
	l.clip(t, "c.mkv", 2)
	time.Sleep(1500 * time.Millisecond) // past the watch's settling second
	if got := d.name(t); got != d.own {
		t.Fatalf("the name is %q in the middle of an encode, want %q", got, d.own)
	}
	if err := os.Remove(l.hold); err != nil {
		t.Fatal(err)
	}

	d.awaitName(t, quietName)
	rows, still := d.rows(t), l.library(t)
	if d.name(t) != quietName {
		t.Fatal("the quiet stretch was over before the test could look")
	}
	if len(rows) != 1 || rows["a.mkv"]["status"] != "done" {
		t.Fatalf("the ledger when the name says quiet: %v, want a.mkv done and nothing else", rows)
	}
	if strings.Count(still, "\n") != 3 {
		t.Fatalf("the library when the name says quiet, want the three files and no working file:\n%s", still)
	}
	for {
		now := l.library(t)
		if d.name(t) != quietName {
			break
		}
		if now != still {
			t.Fatalf("the library moved under the name %s:\n%s\nthen\n%s", quietName, still, now)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := d.name(t); got != d.own {
		t.Errorf("the name after the rest is %q, want %q", got, d.own)
	}
	d.await(t, "the other two files", func() bool { return d.done(t, "b.mkv") && d.done(t, "c.mkv") })
	if code, log := d.end(t, syscall.SIGTERM); code != 0 {
		t.Errorf("exit %d after SIGTERM:\n%s", code, log)
	}
}

// TestQuiet_AnyStartEndsIt: nothing about the stretch is stored. Stopped or killed in it, the
// next start has its own name and takes the files that waited.
func TestQuiet_AnyStartEndsIt(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			l := newQuietLab(t, "vmaf_enable: false\n", "a.mkv", "b.mkv")
			l.write(t, l.hold, "", 0o600)
			d := l.serve(t)
			d.await(t, "the encode", func() bool { return isThere(l.encoding) })
			d.signal(t)
			d.signal(t)
			if err := os.Remove(l.hold); err != nil {
				t.Fatal(err)
			}
			d.awaitName(t, quietName)
			still := l.library(t)
			code, log := d.end(t, sig)
			if sig == syscall.SIGTERM && code != 0 {
				t.Errorf("exit %d after SIGTERM:\n%s", code, log)
			}
			if now := l.library(t); now != still {
				t.Errorf("stopping it moved the library:\n%s\nthen\n%s", still, now)
			}

			again := l.serve(t)
			if again.own != d.own {
				t.Errorf("the name after a start is %q, want %q", again.own, d.own)
			}
			again.await(t, "the file that waited", func() bool { return again.done(t, "b.mkv") })
			if !again.done(t, "a.mkv") {
				t.Error("the file finished before the stretch lost its record")
			}
		})
	}
}

// clockAndPlace is what two runs of one library may differ in.
var clockAndPlace = regexp.MustCompile(`(^|_)(at|ts|time|seconds|sec|secs|ms|path|id|fingerprint|fps|speed|rate|age|worker)(_|$)`)

// TestQuiet_ChangesNothingAboutAFile runs one library twice, with the shipped quality gate: once
// left alone, and once asked for quiet in the middle of the first encode. Every encode has the
// same command line, and every finished row the same fields and the same figures.
func TestQuiet_ChangesNothingAboutAFile(t *testing.T) {
	run := func(asked bool) (argv string, rows map[string]map[string]any) {
		l := newQuietLab(t, "", "a.mkv", "b.mkv")
		if asked {
			l.write(t, l.hold, "", 0o600)
		}
		d := l.serve(t)
		if asked {
			d.await(t, "the encode", func() bool { return isThere(l.encoding) })
			d.signal(t)
			if err := os.Remove(l.hold); err != nil {
				t.Fatal(err)
			}
			d.awaitName(t, quietName)
		}
		d.await(t, "both files", func() bool { return d.done(t, "a.mkv") && d.done(t, "b.mkv") })
		rows = d.rows(t)
		for _, r := range rows {
			for k, v := range r {
				if clockAndPlace.MatchString(k) {
					r[k] = "*"
				} else if text, ok := v.(string); ok {
					r[k] = strings.ReplaceAll(text, l.dir, "DIR")
				}
			}
		}
		b, err := os.ReadFile(l.argv)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), l.dir, "DIR"), rows
	}
	wantArgv, want := run(false)
	gotArgv, got := run(true)
	if gotArgv != wantArgv {
		t.Errorf("the encodes' command lines differ:\n%s\nwithout the signal:\n%s", gotArgv, wantArgv)
	}
	for name, r := range want {
		for k, v := range r {
			if !reflect.DeepEqual(got[name][k], v) {
				t.Errorf("%s: %s is %v after the signal, %v without it", name, k, got[name][k], v)
			}
		}
		if len(got[name]) != len(r) {
			t.Errorf("%s: %d fields after the signal, %d without it", name, len(got[name]), len(r))
		}
	}
}

// TestQuiet_ADryRunStaysOne: neither the signal nor the scan that follows the rest encodes or
// moves a file where dry_run says so.
func TestQuiet_ADryRunStaysOne(t *testing.T) {
	l := newQuietLab(t, "dry_run: true\n", "a.mkv", "b.mkv")
	before := l.library(t)
	d := l.serve(t)
	d.signal(t)
	d.awaitName(t, quietName)
	d.awaitName(t, d.own)
	time.Sleep(4 * time.Second) // the grace, and the scan after it
	for name, r := range d.rows(t) {
		if r["status"] != "would-transcode" {
			t.Errorf("%s is %v, want would-transcode: a run without dry_run has to have something to do here", name, r["status"])
		}
	}
	if n := len(d.rows(t)); n != 2 {
		t.Errorf("%d rows, want one for each file", n)
	}
	_, log := d.end(t, syscall.SIGTERM)
	if n := strings.Count(log, `msg="scan started"`); n != 2 {
		t.Fatalf("%d scans, want the start's and the one after the rest:\n%s", n, log)
	}
	if after := l.library(t); after != before {
		t.Errorf("a dry run moved the library:\n%s\nthen\n%s", before, after)
	}
	if isThere(l.argv) {
		t.Error("a dry run encoded a library file")
	}
}
