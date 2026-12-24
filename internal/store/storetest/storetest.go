// Package storetest gives a test a ledger without running every migration for it.
//
// Under the race detector the migrations cost a fifth of a second or more for each new ledger, and
// a table of cases opens one per case. Open runs them once per test process and hands each caller a
// copy of the result. A test about the migrations, the migration report or a ledger's creation
// opens its own with store.Open.
package storetest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/NSchatz/holdfast/internal/store"
)

// Open makes an empty ledger at the current schema at path, where no file may be yet, and opens it.
// It is closed when the test ends.
func Open(t testing.TB, path string) *store.SQLite {
	t.Helper()
	write(t, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// write puts a copy of the migrated ledger at path, with the mode store.Open creates a ledger with:
// store.Open leaves the mode of one that exists alone.
func write(t testing.TB, path string) {
	t.Helper()
	ledger, err := migrated()
	if err != nil {
		t.Fatalf("storetest: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("storetest: %v", err)
	}
	_, err = f.Write(ledger)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatalf("storetest: %v", err)
	}
}

// migrated is the content of a new ledger, read once it is closed: until then part of it is in the
// -wal file beside it. It is kept in memory, so no directory has to outlive the test that came first.
var migrated = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "holdfast-storetest-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "jobs.db")
	s, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	if err := s.Close(); err != nil {
		return nil, err
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if _, err := os.Stat(sidecar); !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s is still there after Close (%v): a copy of the ledger alone would lack what it holds", sidecar, err)
		}
	}
	return os.ReadFile(path)
})
