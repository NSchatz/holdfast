package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// Going back to this build with the ledger copied before the upgrade: the record of an original the
// newer build kept, because its copy is gone, has its old expiry here.
func TestRev330Old_AKeptOriginalAfterGoingBack(t *testing.T) {
	d := t.TempDir()
	root := filepath.Join(d, "media")
	src := filepath.Join(root, "film.mkv")
	kept := retainedPathFor(src, "300-1700000000")
	if err := os.MkdirAll(filepath.Dir(kept), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, make([]byte, 300), 0o600); err != nil { // the last copy: nothing is at src
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(d, "state", "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Now().Add(-30 * time.Hour)
	if err := st.Retain(context.Background(), store.Retained{SourcePath: src, SwappedPath: src, RetainedPath: kept, SourceBytes: 300,
		SwappedFingerprint: "100:1700000100", RetainedAt: at.Unix(), ExpiresAt: at.Add(24 * time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	u := NewUndoWindow(undoCfg(root, 24), st, discardLogger())
	rep := u.ReleaseExpired(context.Background())
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the first scan of the old build deleted the last copy: %v, %+v", err, rep)
	}
}
