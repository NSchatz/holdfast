package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
)

// scanHold is a log handler used as the seam into a running daemon: it keeps the listener
// from being tried until a scan is in progress, and keeps that scan in progress until the
// daemon says it is shutting down. A record is handled on the goroutine that logs it, so
// blocking here blocks exactly the step the record announces.
type scanHold struct {
	wal string // the job store's write-ahead log, which exists exactly while the store is open

	started     chan struct{} // closed when the scan goroutine is running
	release     chan struct{} // closed to let that scan go on
	finished    chan struct{} // closed when it has ended
	releaseOnce sync.Once

	openAtFinish bool // the store was still open when the scan ended; read after finished
}

func (h *scanHold) Enabled(context.Context, slog.Level) bool { return true }
func (h *scanHold) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *scanHold) WithGroup(string) slog.Handler            { return h }

func (h *scanHold) letGo() { h.releaseOnce.Do(func() { close(h.release) }) }

func (h *scanHold) Handle(_ context.Context, r slog.Record) error {
	switch {
	case r.Message == "scan started":
		close(h.started)
		<-h.release
	case r.Message == "scan finished":
		_, err := os.Stat(h.wal)
		h.openAtFinish = err == nil
		close(h.finished)
	case r.Message == "serve listening":
		<-h.started
	case strings.HasPrefix(r.Message, "shutting down"):
		h.letGo()
	}
	return nil
}

// TestServe_ListenerFailureJoinsTheScanBeforeTheStoreCloses: the address is taken, so the
// daemon exits 1, and it does so through the shutdown a signal takes. The scan already in
// progress ends first, against a store that is still open.
//
// A daemon that returns without that shutdown never releases the scan, so it returns with
// the scan still held: the failure does not depend on which of the two is faster.
func TestServe_ListenerFailureJoinsTheScanBeforeTheStoreCloses(t *testing.T) {
	if _, err := exec.LookPath(envOr("HOLDFAST_FFMPEG", "ffmpeg")); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()

	dir := t.TempDir()
	lib, state := filepath.Join(dir, "media"), filepath.Join(dir, "state")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "library_roots:\n  - " + lib + "\nstate_dir: " + state +
		"\nserver_addr: " + taken.Addr().String() + "\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	hold := &scanHold{
		wal:     filepath.Join(state, "jobs.db-wal"),
		started: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- runServer(ctx, cfg, slog.New(hold), &stderr) }()

	var code int
	select {
	case code = <-done:
	case <-time.After(60 * time.Second):
		hold.letGo()
		t.Fatal("serve did not exit after its listener failed")
	}
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "holdfast: server error: ") {
		t.Errorf("stderr does not carry the listener's error:\n%s", stderr.String())
	}
	select {
	case <-hold.started:
	default:
		t.Fatalf("no scan was in progress, so this run proves nothing; stderr:\n%s", stderr.String())
	}
	select {
	case <-hold.finished:
		if !hold.openAtFinish {
			t.Error("the job store was closed before the scan ended")
		}
	default:
		t.Error("serve returned, and closed the job store, with a scan still in progress")
		// Let the abandoned scan end before the temporary directory goes.
		cancel()
		hold.letGo()
		<-hold.finished
	}
	// The probe above only means something if closing the store removes the file it looks for.
	if _, err := os.Stat(hold.wal); !os.IsNotExist(err) {
		t.Errorf("the write-ahead log is still there after serve returned (stat: %v), so its presence does "+
			"not show an open store", err)
	}
}
