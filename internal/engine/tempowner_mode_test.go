//go:build unix

package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// An owner record holds the path of the file being encoded, so like the ledger it is private
// to the account holdfast runs as.
func TestTempOwner_ANewRecordIsPrivate(t *testing.T) {
	o := &tempOwners{dir: filepath.Join(t.TempDir(), TempOwnersDirName)}
	own, err := o.take("/lib/film.tmp.mkv", "/lib/film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = own.f.Close() }()
	fi, err := os.Stat(own.path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("the owner record is mode %04o, want 0600", got)
	}
}
