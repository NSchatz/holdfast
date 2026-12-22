//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/NSchatz/holdfast/internal/store"
)

// An export names the files in the library, as the ledger does, so like a new ledger it is
// private to the account that made it, whatever the umask.
func TestExport_ANewFileIsPrivateWhateverTheUmask(t *testing.T) {
	stateDir, cfgPath := exportFixture(t)
	st := openFixtureStore(t, stateDir)
	finishRow(t, st, "/lib/one.mkv", store.Done, &store.Outcome{Encoder: "cpu"})
	_ = st.Close()

	for name, mask := range map[string]int{"no umask": 0, "the usual umask": 0o022} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "ledger.ndjson")
			old := syscall.Umask(mask)
			defer syscall.Umask(old)
			if code, _, stderr := runExport(t, "--config", cfgPath, "--out", out); code != 0 {
				t.Fatalf("export exited %d: %s", code, stderr)
			}
			fi, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != 0o600 {
				t.Errorf("the export is mode %04o, want 0600", got)
			}
		})
	}
}
