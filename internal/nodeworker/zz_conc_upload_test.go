package nodeworker

import (
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/node"
)

// A server whose two transfer slots are busy says 503 transfers_full, with Retry-After. The encode is
// finished and its lease is alive (it is heartbeated): the output waits its turn.
func TestZZ_AFinishedEncodeWaitsForATransferSlot(t *testing.T) {
	ok := jsonReply(200, node.UploadResponse{State: "uploaded"})
	full := errReply(503, "transfers_full")
	full.retry = "5"
	r := newRig(t)
	r.f.queue("acquire", jsonReply(200, r.lease()))
	r.f.queue("output", full, full, full, full, full, full, ok)
	r.run()
	until(t, "the worker to ask again", func() bool { return len(r.f.seen("acquire")) >= 2 })
	r.mu.Lock()
	t.Logf("uploads=%d complete=%d failed=%v sleeps=%v", len(r.f.seen("output")), len(r.f.seen("complete")), r.f.failReasons(), r.sleeps)
	r.mu.Unlock()
	if got := strings.Join(r.f.failReasons(), ","); got != "" {
		t.Errorf("the finished encode was thrown away: lease failed with %q after %d uploads", got, len(r.f.seen("output")))
	}
	if len(r.f.seen("complete")) != 1 {
		t.Errorf("the lease was not completed")
	}
}
