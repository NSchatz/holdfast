//go:build unix

package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func withUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

func wantMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s is mode %04o, want %04o", filepath.Base(path), got, want)
	}
}

// wantLedgerModes opens the ledger as the daemon does, writes a row so that the -wal and
// the -shm exist, and checks the mode of all three files while they are in use.
func wantLedgerModes(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if ok, err := s.Claim(context.Background(), "/lib/new.mkv", "1:1", "w0", 3, sameConfig); err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		wantMode(t, path+suffix, want)
	}
}

func TestOpen_CreatesANewLedgerPrivateWhateverTheUmask(t *testing.T) {
	for name, mask := range map[string]int{
		"no umask": 0, "the usual umask": 0o022, "a umask that takes an owner bit": 0o200,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.db")
			withUmask(t, mask)
			wantLedgerModes(t, path, 0o600)
		})
	}
}

// A state_dir whose jobs.db is a symlink to a file that does not exist yet: SQLite follows
// it and creates the target, so the target is what has to be private.
func TestOpen_CreatesTheTargetOfADanglingSymlinkPrivate(t *testing.T) {
	withUmask(t, 0o022)
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.db")
	link := filepath.Join(dir, "jobs.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	s, err := Open(link)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	wantMode(t, target, 0o600)
}

// An existing ledger keeps the bits its operator has been reading it through, and the
// chmod docs/docker.md gives makes the -wal and the -shm private with it.
func TestOpen_LeavesAnExistingLedgersModeAlone(t *testing.T) {
	withUmask(t, 0o022)
	path := filepath.Join(t.TempDir(), "jobs.db")
	seedTwoTerminalRows(t, path)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	wantLedgerModes(t, path, 0o644)

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open after the documented chmod: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.RecoverStale(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		wantMode(t, path+suffix, 0o600)
	}
}

func TestOpen_AFilesystemThatRefusesChmodStillOpens(t *testing.T) {
	called := false
	old := chmodLedger
	chmodLedger = func(*os.File, fs.FileMode) error { called = true; return errors.ErrUnsupported }
	t.Cleanup(func() { chmodLedger = old })

	s, err := Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("Open where chmod is refused: %v", err)
	}
	defer func() { _ = s.Close() }()
	if !called {
		t.Error("the chmod was never attempted, so this proves nothing about a refusal")
	}
}

// The readers neither create a ledger nor change one's mode.
func TestReadOnlyOpens_NeitherCreateNorChmodALedger(t *testing.T) {
	withUmask(t, 0o022)
	for name, open := range map[string]func(string) (*SQLite, error){
		"OpenReadOnly": OpenReadOnly, "OpenSnapshot": OpenSnapshot,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "jobs.db")
			if s, err := open(path); err == nil {
				_ = s.Close()
				t.Fatal("opened a ledger that does not exist")
			}
			if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
				t.Fatalf("a read of a missing ledger left %v (err %v)", left, err)
			}

			seedTwoTerminalRows(t, path)
			for _, mode := range []fs.FileMode{0o644, 0o600} {
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				s, err := open(path)
				if err != nil {
					t.Fatalf("open at %04o: %v", mode, err)
				}
				rows := 0
				err = s.EachTerminal(context.Background(), func(Job) error { rows++; return nil })
				_ = s.Close()
				if err != nil || rows != 2 {
					t.Errorf("read %d row(s) at %04o, want 2 (err %v)", rows, mode, err)
				}
				wantMode(t, path, mode)
			}
		})
	}
}
