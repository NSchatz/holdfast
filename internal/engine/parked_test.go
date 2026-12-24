package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// A film that is given up is said, whatever its failures were: once, when it happens, with the
// reason and the command that takes it up again, and as a number on every pass after that.
//
// Only a worker node's failures were said. Any other film got one line for each failure, and after
// the last of them nothing at all: not that it was the last, and not on any later pass.
func TestParked_AFilmThatIsGivenUpIsSaid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		max     int
		class   store.FailureClass
		parks   int // the attempt that parks it
		command string
	}{
		{"after max_failures attempts", 2, store.FailureTransient, 2, "`holdfast requeue --failed`"},
		{"at once, for a verdict that is final", 3, store.FailureDeterministic, 1, "`holdfast requeue --failed`"},
		{"with no bound, under which nothing is tried twice", 0, store.FailureTransient, 1, "`holdfast requeue <path>`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			film := filepath.Join(root, "film.mkv")
			if err := os.WriteFile(film, []byte("a film"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := baseCfg(root)
			cfg.MaxFailures = tc.max
			ts := newTestStore(t, root)
			eng := toollessEngine(t, cfg, ts, discardLogger())
			key := probe.Fingerprint(film)
			for attempt := 1; attempt <= tc.parks; attempt++ {
				logs := captureLogs(eng)
				if ok, err := ts.Claim(context.Background(), film, key, "w0", tc.max, store.DecisionInputs{}); err != nil || !ok {
					t.Fatalf("attempt %d: claimed = %v, %v", attempt, ok, err)
				}
				eng.fail(context.Background(), film, key, GateEncode, &store.Outcome{Reason: "the encoder broke", FailureClass: tc.class})
				var said []map[string]any
				for _, line := range jsonRecords(t, logs.String()) {
					if msg, _ := line["msg"].(string); strings.Contains(msg, "parked") {
						said = append(said, line)
					}
				}
				if attempt < tc.parks {
					if len(said) != 0 {
						t.Fatalf("attempt %d of %d is said to be the last: %v", attempt, tc.parks, said)
					}
					continue
				}
				if len(said) != 1 || said[0]["level"] != "WARN" || said[0]["file"] != film || said[0]["reason"] != "the encoder broke" ||
					!strings.Contains(said[0]["next"].(string), tc.command) {
					t.Fatalf("said %v, want one warning naming the file, the reason and %s", said, tc.command)
				}
			}
			for range 2 {
				logs := captureLogs(eng)
				if err := eng.RunOneshot(context.Background()); err != nil {
					t.Fatal(err)
				}
				var counted []map[string]any
				for _, line := range jsonRecords(t, logs.String()) {
					if _, ok := line["parked_files"]; ok {
						counted = append(counted, line)
					}
				}
				if len(counted) != 1 || counted[0]["parked_files"] != float64(1) || !strings.Contains(counted[0]["next"].(string), tc.command) {
					t.Fatalf("a pass over one parked film said %v", counted)
				}
			}
		})
	}
}

// A pass that meets no parked film says nothing about any.
func TestParked_APassWithoutOneSaysNothing(t *testing.T) {
	r := newHostRig(t, "film.mkv", nil)
	r.eng.Enc = EncoderFunc(func(context.Context, string, string, *probe.VideoProps) error { return errors.New("the encoder broke") })
	r.pass(t)
	if logs := r.logs.String(); strings.Contains(logs, "parked") {
		t.Errorf("a first failure of %d is reported as given up:\n%s", r.eng.Cfg.MaxFailures, logs)
	}
}
