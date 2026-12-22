package engine

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/procwatch"
	"github.com/NSchatz/holdfast/internal/store"
)

// stallHelper is what the stand-in for ffmpeg does beside holding still (s0157Script).
func stallHelper(s s0157Script, out string) {
	progress := os.NewFile(3, "progress")
	if s.Orphan {
		cmd := exec.Command("sh", "-c", "sleep 120 &")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.ExtraFiles = []*os.File{progress}
		_ = cmd.Run()
	}
	every := func(d time.Duration, do func()) {
		go func() {
			for {
				do()
				time.Sleep(d)
			}
		}()
	}
	if s.Report {
		every(50*time.Millisecond, func() {
			_, _ = fmt.Fprint(progress, "out_time_us=1000000\nprogress=continue\n")
		})
	}
	if s.Append {
		every(100*time.Millisecond, func() {
			if f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				_, _ = f.WriteString("x")
				_ = f.Close()
			}
		})
	}
}

// stallSetup is s0157Setup with a stall limit of a second and a half.
func stallSetup(t *testing.T, script *s0157Script, mutate func(*config.Config)) *s0157Rig {
	t.Helper()
	r := s0157Setup(t, script, MemoryBound{}, mutate)
	enc := r.eng.Enc.(FFmpegEncoder)
	enc.stall = procwatch.Options{Limit: 1500 * time.Millisecond, Every: 50 * time.Millisecond,
		Grace: 500 * time.Millisecond}
	r.eng.Enc = enc
	return r
}

const stallMsg = "FAIL (encode stalled, source untouched)"

// TestEncodeStall_AStuckEncodeIsEndedAndFailsItsJob: an ffmpeg that stops moving, though it goes on
// reporting the position it stopped at, is ended; its job fails at the encode gate with a reason
// that says so, and the source is left as it was. It counts as a failure even where ffmpeg had
// written a whole output and exits 0 when asked to stop.
func TestEncodeStall_AStuckEncodeIsEndedAndFailsItsJob(t *testing.T) {
	for name, script := range map[string]s0157Script{
		"it goes when asked":         {Report: true},
		"it ignores SIGTERM":         {Report: true, IgnoreTerm: true},
		"it exits 0 when asked":      {EncodeFirst: true, TermExit0: true},
		"a process it left behind":   {Report: true, Orphan: true},
		"it says nothing whatsoever": {},
	} {
		t.Run(name, func(t *testing.T) {
			r := stallSetup(t, &script, nil)
			before := s0157Identify(t, r.src)
			r.process(t)
			j := r.row(t)
			if j.Status != store.Failed || !strings.Contains(j.Outcome.Reason, "stalled: for ") {
				t.Fatalf("status %q, reason %q; want failed for a stall", j.Status, j.Outcome.Reason)
			}
			if j.Outcome.FailureClass != store.FailureTransient {
				t.Errorf("failure class %q, want %q", j.Outcome.FailureClass, store.FailureTransient)
			}
			if ev := r.failedEvent(t); ev.Gate != GateEncode {
				t.Errorf("the failed event names gate %q, want %q", ev.Gate, GateEncode)
			}
			if n := len(r.records(t, stallMsg)); n != 1 {
				t.Errorf("%d stall records, want 1", n)
			}
			r.assertSourceUntouched(t, before)
		})
	}
}

// TestEncodeStall_ALiveEncodeIsNotEnded: longer than the limit is not stuck. The position stands
// still while the output grows; then the real encode runs and the job is done.
func TestEncodeStall_ALiveEncodeIsNotEnded(t *testing.T) {
	r := stallSetup(t, &s0157Script{Report: true, Append: true, Hold: "4s", Then: "exec"}, nil)
	r.process(t)
	if j := r.row(t); j.Status != store.Done {
		t.Fatalf("status %q (%s), want done", j.Status, j.Outcome.Reason)
	}
	if n := len(r.records(t, stallMsg)); n != 0 {
		t.Errorf("%d stall records for a live encode", n)
	}
}
