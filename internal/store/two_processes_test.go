package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// `holdfast requeue`, `restore` and `resolve` write to the ledger of a daemon that is running. Each
// case here has two handles on one ledger file, as those two processes do.

func twoProcesses(t *testing.T) (daemon, command *SQLite, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "jobs.db")
	for _, s := range []**SQLite{&daemon, &command} {
		opened, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = opened.Close() })
		*s = opened
	}
	return daemon, command, path
}

// holdTheLedger leaves a write of s's uncommitted, which keeps every other write out of the file.
func holdTheLedger(t *testing.T, s *SQLite) *sql.Tx {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.Exec(`UPDATE ledger_totals SET reclaimed_pruned = reclaimed_pruned + 1`); err != nil {
		t.Fatal(err)
	}
	return tx
}

// SQLite waits for a lock only where the transaction has read nothing yet. One that reads first and
// writes later is refused at once, whatever the busy timeout says.
func TestOpen_AWriteWaitsForAnotherProcesssWrite(t *testing.T) {
	ctx := context.Background()
	daemon, command, path := twoProcesses(t)
	if ok, err := daemon.Claim(ctx, "/lib/swapped.mkv", "9:1", "w0", 3, sameConfig); err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	for name, write := range map[string]func() error{
		"Claim": func() error {
			_, err := daemon.Claim(ctx, "/lib/new.mkv", "1:1", "w0", 3, sameConfig)
			return err
		},
		"RecordRestored": func() error { return daemon.RecordRestored(ctx, "/lib/swapped.mkv", "9:1") },
		"GrantLease": func() error {
			_, err := daemon.GrantLease(ctx, "/lib/new.mkv", func([]Lease, int64) (Lease, error) {
				return Lease{ID: "l1", State: LeaseGranted}, nil
			})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			held := holdTheLedger(t, command)
			done := make(chan error, 1)
			go func() { done <- write() }()
			select {
			case err := <-done:
				t.Fatalf("it did not wait for the other process: %v", err)
			case <-time.After(100 * time.Millisecond): // long enough for one that does not wait to fail
			}
			// A reader waits for nobody.
			pinned, err := PinLedger(path)
			if err != nil {
				t.Fatalf("PinLedger beside an open write: %v", err)
			}
			_ = pinned.Close()

			if err := held.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Errorf("after the other process had finished: %v", err)
			}
		})
	}
}

// A job whose claim was refused has no row, and neither has one whose row another process has taken
// away. The outcome of either would be lost without a word.
func TestFinish_SaysThatThereWasNoRow(t *testing.T) {
	ctx := context.Background()
	daemon, command, _ := twoProcesses(t)
	err := daemon.Finish(ctx, "/lib/a.mkv", "1:1", Done, &Outcome{Encoder: "cpu"}, 3)
	if !errors.Is(err, ErrNoJob) || !strings.Contains(err.Error(), "/lib/a.mkv") {
		t.Errorf("Finish of a job without a row = %v, want ErrNoJob and its path", err)
	}
	if ok, err := daemon.Claim(ctx, "/lib/a.mkv", "1:1", "w0", 3, sameConfig); err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	if err := command.Delete(ctx, "/lib/a.mkv", "1:1"); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Finish(ctx, "/lib/a.mkv", "1:1", Done, nil, 3); !errors.Is(err, ErrNoJob) {
		t.Errorf("Finish of a row another process removed = %v, want ErrNoJob", err)
	}
}

func TestCheckWritable_SaysWhatWouldRefuseEveryWrite(t *testing.T) {
	ctx := context.Background()
	daemon, command, path := twoProcesses(t)
	if ok, err := daemon.Claim(ctx, "/lib/a.mkv", "1:1", "w0", 3, sameConfig); err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	before, err := daemon.List(ctx, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.CheckWritable(ctx); err != nil {
		t.Errorf("a ledger that can be written: %v", err)
	}
	if after, err := daemon.List(ctx, nil, 0); err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("the check changed the ledger: %+v -> %+v (%v)", before, after, err)
	}

	// Another process is writing just now, so the ledger can be written.
	if _, err := daemon.db.Exec(`PRAGMA busy_timeout = 0`); err != nil {
		t.Fatal(err)
	}
	held := holdTheLedger(t, command)
	if err := daemon.CheckWritable(ctx); err != nil {
		t.Errorf("a ledger another process is writing to: %v", err)
	}
	_ = held.Rollback()

	readable, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readable.Close() }()
	if err := readable.CheckWritable(ctx); !Unwritable(err) {
		t.Errorf("a ledger opened for reading only: %v, want the refusal every write would get", err)
	}
}
