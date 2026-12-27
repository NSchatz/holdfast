package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/secret"
)

// scan_interval_sec: 0 is "scan once on startup". A run window that is closed at that moment only
// DELAYS work, so the scan is still owed once it opens.
func TestZZ_AStartScanRefusedByTheWindowIsStillOwed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var scans atomic.Int32
	var open atomic.Bool
	st := newStore(t)
	ctrl := NewController(ctx, func(context.Context) error { scans.Add(1); return nil }, discard())
	ctrl.SetGate(func() (bool, string) {
		if open.Load() {
			return true, ""
		}
		return false, "outside run window"
	})
	srv := New(ctx, config.Config{}, secret.Value{}, secret.Value{}, st, ctrl, NewHub(st, ctrl, discard()), nil, discard())
	returned := make(chan struct{})
	go func() { srv.StartScanLoop(ctx, 0); close(returned) }()
	select {
	case <-returned:
		t.Log("StartScanLoop returned while the window was still closed")
	case <-time.After(300 * time.Millisecond):
		t.Log("StartScanLoop is still waiting")
	}
	open.Store(true)
	deadline := time.Now().Add(20 * time.Second)
	for scans.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if scans.Load() == 0 {
		t.Error("the window opened and no scan ever started")
	}
}
