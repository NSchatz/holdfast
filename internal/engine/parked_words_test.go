package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// TestParked_NothingPromisesTheFileToAChangedConfiguration: what holds a parked file is its
// attempt count, so another configuration leaves it exactly where it is, and neither its row
// nor the submission that finds it may say otherwise. A skipped row is one a configuration can
// re-open, and its line goes on saying so.
func TestParked_NothingPromisesTheFileToAChangedConfiguration(t *testing.T) {
	root := t.TempDir()
	ts := newTestStore(t, root)
	engineAt := func(crf int) *Engine {
		return engineOver(t, "no-such-ffmpeg", "no-such-ffprobe", root, ts, refusingEncoder{t},
			func(c *config.Config) { c.CRF, c.MinSavingsPercent = crf, crf })
	}
	eng := engineAt(22)
	parked, skipped := filepath.Join(root, "parked.mkv"), filepath.Join(root, "skipped.mkv")
	mustWrite(t, parked)
	mustWrite(t, skipped)
	seedRowForRealFile(t, ts, parked, store.Failed, &store.Outcome{FailureClass: store.FailureDeterministic,
		Reason: failureReason(store.FailureDeterministic, "size-increase reject")})
	seedRowForRealFile(t, ts, skipped, store.Skipped, &store.Outcome{
		Reason: SkipLowBitrate, DecisionInputs: DecisionInputsFor(eng.Cfg)})

	moved := engineAt(14)
	logs := captureLogs(moved)
	if !submit(t, moved, parked).Results()[0].HeldByTerminalRow() {
		t.Fatal("another configuration re-opened the parked row, so the words below are the wrong ones")
	}
	reason := failedRow(t, ts, parked).Outcome.Reason
	for what, said := range map[string]string{"the row": reason, "the submission's line": logs.String()} {
		if strings.Contains(said, "configuration change") || !strings.Contains(said, "only") ||
			!strings.Contains(said, "`holdfast requeue`") {
			t.Errorf("%s does not say that only `holdfast requeue` offers the file again: %s", what, said)
		}
	}

	logs = captureLogs(eng)
	submit(t, eng, skipped)
	if !strings.Contains(logs.String(), "re-opened by a configuration change") {
		t.Errorf("the line about a skipped row no longer names a configuration change: %s", logs.String())
	}
}
