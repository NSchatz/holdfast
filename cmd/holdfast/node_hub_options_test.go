package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
)

// TestHubOptions_CarryJobMinFreeGB: the server's node hub is built with job_min_free_gb as
// its upload margin, so a node's upload leaves the same room free a local job does. Without
// it the hub's MinFree is zero and an upload can take the filesystem to its last byte.
func TestHubOptions_CarryJobMinFreeGB(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, gb := range []int{0, 1, 7} {
		cfg := &config.Config{JobMinFreeGB: gb}
		o := hubOptions(context.Background(), cfg, nil, log)
		if want := uint64(gb) << 30; o.MinFree != want {
			t.Errorf("job_min_free_gb %d: the hub's MinFree is %d, want %d", gb, o.MinFree, want)
		}
		if o.FreeSpace == nil {
			t.Errorf("job_min_free_gb %d: the hub has no free-space func, so the upload check is skipped", gb)
		}
	}
}
