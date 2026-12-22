package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// openBesideAReader opens a ledger the way `serve` holds it: the write handle, and a
// read-only one with a connection open.
func openBesideAReader(t *testing.T) (write, read *SQLite, dbPath string) {
	t.Helper()
	dbPath = filepath.Join(t.TempDir(), "jobs.db")
	write, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = write.Close() })
	if ok, err := write.Claim(context.Background(), "/lib/a.mkv", "fp", "w0", 3, sameConfig); err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	read, err = OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = read.Close() })
	return write, read, dbPath
}

// wantLedgerInOneFile fails unless jobs.db holds the claimed row with no write-ahead log.
func wantLedgerInOneFile(t *testing.T, dbPath string) {
	t.Helper()
	if _, err := os.Stat(dbPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the write-ahead log is still there after the write handle closed last (stat: %v)", err)
	}
	// This door reads jobs.db alone and never the log.
	alone, err := OpenSnapshot(dbPath)
	if err != nil {
		t.Fatalf("jobs.db is not a whole ledger by itself: %v", err)
	}
	defer func() { _ = alone.Close() }()
	var n int
	if err := alone.db.QueryRow(`SELECT count(*) FROM jobs WHERE path = '/lib/a.mkv'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("jobs.db by itself holds %d of the 1 committed row (err %v)", n, err)
	}
}

// TestClose_AfterACancelledStatementLeavesNoWriteAheadLog: a shutdown that interrupts a
// statement on the write handle takes that handle's only connection with it, and the
// reader's would then be the last to close.
func TestClose_AfterACancelledStatementLeavesNoWriteAheadLog(t *testing.T) {
	write, read, dbPath := openBesideAReader(t)

	// It never ends by itself, so the deadline always lands inside it.
	const endless = `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c`
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var n int
	if err := write.db.QueryRowContext(ctx, endless).Scan(&n); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the interrupted statement returned %v, want the context's error", err)
	}
	if got := write.db.Stats().OpenConnections; got != 0 {
		t.Fatalf("the write handle has %d connections after the interrupt, want 0: this run proves nothing", got)
	}

	if err := read.Close(); err != nil {
		t.Fatalf("close the reader: %v", err)
	}
	if err := write.Close(); err != nil {
		t.Fatalf("close the write handle: %v", err)
	}
	wantLedgerInOneFile(t, dbPath)
}

// TestClose_WaitsForTheConnectionInUse: sql.DB.Close returns while a call still holds the
// connection, which then closes at some later moment.
func TestClose_WaitsForTheConnectionInUse(t *testing.T) {
	write, read, dbPath := openBesideAReader(t)
	if err := read.Close(); err != nil {
		t.Fatalf("close the reader: %v", err)
	}
	held, err := write.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("take the connection: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- write.Close() }()
	for write.db.Stats().WaitCount == 0 {
		select {
		case err := <-closed:
			_ = held.Close()
			t.Fatalf("Close returned (%v) with the connection still in use", err)
		default:
			runtime.Gosched()
		}
	}
	if err := held.Close(); err != nil {
		t.Fatalf("give the connection back: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := write.db.Stats().OpenConnections; got != 0 {
		t.Errorf("%d connections are open after Close, want 0", got)
	}
	wantLedgerInOneFile(t, dbPath)
}
