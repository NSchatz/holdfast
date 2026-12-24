package procwatch

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestWatch_EndsAProcessWhoseOutputIsOverMaxSize: one byte over is over, and an output of exactly
// that size is not. Only the output is asked, so a /proc that cannot be read changes nothing. A stall
// and an outgrown output are never taken for each other.
func TestWatch_EndsAProcessWhoseOutputIsOverMaxSize(t *testing.T) {
	const most = 1000
	for _, tc := range []struct {
		name, script string
		o            Options
		oversize     int64
		stuck        bool
	}{
		{name: "one byte over", script: "head -c 1001 /dev/zero > out; exec sleep 300", oversize: most + 1},
		{name: "exactly at it", script: "head -c 1000 /dev/zero > out; exec sleep 1"},
		{name: "it grows over it", oversize: most + 1,
			script: "head -c 1000 /dev/zero > out; sleep 0.3; echo >> out; exec sleep 300"},
		{name: "it ignores SIGTERM", oversize: most + 1,
			script: "trap '' TERM; head -c 1001 /dev/zero > out; sleep 300; sleep 300"},
		{name: "an unreadable /proc", oversize: most + 1, o: Options{ProcRoot: t.TempDir()},
			script: "head -c 1001 /dev/zero > out; exec sleep 300"},
		{name: "stuck at it", script: "head -c 1000 /dev/zero > out; exec sleep 300", stuck: true,
			o: Options{Limit: 600 * time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", tc.script)
			cmd.Dir = t.TempDir()
			Contain(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			tc.o.Output, tc.o.MaxSize = filepath.Join(cmd.Dir, "out"), most
			tc.o.Every, tc.o.Grace = 50*time.Millisecond, 300*time.Millisecond
			w := Start(cmd.Process, tc.o)
			err := cmd.Wait()
			stall := w.Stop()
			if ctx.Err() != nil {
				t.Fatal("the child was still running at the test's own deadline")
			}
			if got := w.Oversize(); got != tc.oversize {
				t.Errorf("ended for a size of %d, want %d", got, tc.oversize)
			}
			if (stall != nil) != tc.stuck {
				t.Errorf("stall %v, want one: %v", stall, tc.stuck)
			}
			if ended := tc.stuck || tc.oversize > 0; (err != nil) != ended {
				t.Errorf("Wait: %v; want the process ended: %v", err, ended)
			}
		})
	}
}
