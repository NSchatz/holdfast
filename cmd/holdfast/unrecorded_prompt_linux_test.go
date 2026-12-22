package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/NSchatz/holdfast/internal/engine"
)

// prompt is an interactive BusyBox shell on a terminal of its own, which is where a printed
// command ends up on a small NAS. Its line editing takes about 1,023 bytes of a line.
type prompt struct {
	t    *testing.T
	term *os.File
	cmd  *exec.Cmd

	mu   sync.Mutex
	said strings.Builder
}

const ready = "<ready>"

func newPrompt(t *testing.T) *prompt {
	t.Helper()
	busybox, err := exec.LookPath("busybox")
	if err != nil {
		t.Skip("there is no busybox on this host")
	}
	bin := t.TempDir()
	for _, tool := range []string{"sh", "mv", "rm", "find"} {
		if err := os.Symlink(busybox, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	term, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var unlock, number int32
	for req, arg := range map[uintptr]*int32{syscall.TIOCSPTLCK: &unlock, syscall.TIOCGPTN: &number} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, term.Fd(), req, uintptr(unsafe.Pointer(arg))); errno != 0 {
			t.Fatal(errno)
		}
	}
	tty, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := &prompt{t: t, term: term, cmd: exec.Command(filepath.Join(bin, "sh"), "-i")}
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = tty, tty, tty
	p.cmd.Env = []string{"PATH=" + bin, "PS1=" + ready, "HOME=" + bin, "TERM=dumb"}
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = tty.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := term.Read(buf)
			p.mu.Lock()
			p.said.Write(buf[:n])
			p.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	p.waitFor(ready, 0)
	return p
}

func (p *prompt) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.said.String()
}

// waitFor waits until want has been printed past the first from bytes.
func (p *prompt) waitFor(want string, from int) {
	p.t.Helper()
	for end := time.Now().Add(20 * time.Second); !strings.Contains(p.text()[from:], want); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			p.t.Fatalf("no %q within 20 s:\n%s", want, p.text())
		}
	}
}

// paste types lines as a terminal pastes them, waits for want, and returns what was printed.
func (p *prompt) paste(lines, want string) string {
	p.t.Helper()
	from := len(p.text())
	if _, err := io.WriteString(p.term, strings.ReplaceAll(lines, "\n", "\r")); err != nil {
		p.t.Fatal(err)
	}
	p.waitFor(want, from)
	return p.text()[from:]
}

func (p *prompt) close() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	_ = p.term.Close()
}

func TestRestoreUnrecordedSteps_WorkAtABusyBoxPrompt(t *testing.T) {
	// As long as a path may be, with characters of more than one byte and quotes that take four.
	long := func(f *stepsFixture) (longest int) {
		for _, line := range strings.Split(strings.Join(f.cmds, "\n"), "\n") {
			longest = max(longest, len(line))
		}
		return longest
	}
	folder := "it's \u00e9\u96fb\u5f71 (2001)"
	for {
		next := newStepsFixtureIn(t, folder+"/it's a film", engine.AtOutput, true)
		if len(next.cmds) == 0 {
			break
		}
		folder += "/it's a film"
	}

	f := newStepsFixtureIn(t, folder, engine.AtOutput, true)
	if n := long(f); n < 950 {
		t.Fatalf("the longest line has %d bytes, which tries nothing", n)
	}
	p := newPrompt(t)
	defer p.close()
	if said := p.paste(f.cmds[0]+"\n", ready); !strings.Contains(said, "put back: "+f.u.From) {
		t.Errorf("it did not put the original back:\n%s", said)
	}
	f.want(f.u.From, "original")
	f.want(f.u.Output+".replaced", "encode")

	f = newStepsFixtureIn(t, folder, engine.AtOutput, true)
	p.paste(f.cmds[1]+"\n", "remove '")
	p.paste("y\n", ready)
	if fileExists(f.u.Path) {
		t.Errorf("answered y, it did not remove the original:\n%s", p.text())
	}
}

func TestRestoreUnrecordedSteps_DoNothingAtABusyBoxPromptWhenAPartIsMissing(t *testing.T) {
	const pasted = ": all of it was pasted"
	f := newStepsFixture(t, engine.AtOutput, true)
	for _, d := range append(damages(f.cmds[0], 40), damages(f.cmds[1], 40)...) {
		p := newPrompt(t)
		p.paste(d+"y\n"+pasted+"\n", pasted)
		p.close()
		f.want(f.u.Path, "original")
		f.want(f.u.Output, "encode")
		// What is typed is on the terminal too, with the variables as they are.
		if t.Failed() || strings.Contains(p.text(), "at "+filepath.Dir(f.u.From)) {
			t.Fatalf("pasted:\n%s\nit said:\n%s", d, p.text())
		}
	}
}
