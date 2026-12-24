package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"modernc.org/sqlite"
)

// ledgerMode is the mode a NEW ledger is created with: its rows name files in the
// operator's library, which is the account running holdfast's business and nobody
// else's by default.
const ledgerMode fs.FileMode = 0o600

// chmodLedger is a seam for tests: a filesystem that refuses chmod.
var chmodLedger = (*os.File).Chmod

// createLedgerFile creates an empty ledger at path with ledgerMode, whatever the umask,
// when there is none; SQLite reads a zero-byte file as a new database. Left to create the
// file itself, SQLite asks for 0644. It gives a -wal and a -shm the database file's own
// mode, so this one file decides all three.
//
// An EXISTING ledger is never touched. Another account may be reading it on purpose (the
// copy docs/reroot.md describes, a backup), and tightening it here would break that
// silently; docs/docker.md#ledger-permissions gives the chmod instead.
//
// A refused chmod is not an error. The file was already asked for at 0600, so what is
// left is a filesystem that decides its own modes, or a umask that took the owner's bits,
// and SQLite reports the second one itself when it cannot open the file.
func createLedgerFile(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil // it exists, or it cannot be inspected and SQLite's own open says why
	}
	// O_EXCL, so a ledger that appeared since the Stat is not opened here: closing any
	// descriptor on a file drops the POSIX locks this process holds on it, SQLite's
	// included.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, ledgerMode)
	if errors.Is(err, fs.ErrExist) {
		if _, serr := os.Stat(path); serr == nil {
			return nil
		}
		// A symlink whose target does not exist yet, which SQLite would create.
		f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE, ledgerMode)
	}
	if err != nil {
		return fmt.Errorf("store: create %q: %w", path, err)
	}
	_ = chmodLedger(f, ledgerMode)
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: create %q: %w", path, err)
	}
	return nil
}

// CheckWritable reports why the ledger refuses a write, and changes nothing. SQLite opens a
// file it may only read without an error, and refuses each write afterwards. A ledger that
// another process has locked can be written, so that is not reported.
func (s *SQLite) CheckWritable(ctx context.Context) error {
	// It matches no row: SQLite refuses the statement itself.
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET status = status WHERE 0`); err != nil && !busy(err) {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// Unwritable reports whether err, of Open or CheckWritable, says that this process may not write
// the ledger or its folder.
func Unwritable(err error) bool {
	var se *sqlite.Error
	if errors.As(err, &se) {
		code := se.Code() & 0xff       // the primary result code under any extended one
		return code == 8 || code == 14 // SQLITE_READONLY, SQLITE_CANTOPEN
	}
	return errors.Is(err, fs.ErrPermission)
}
