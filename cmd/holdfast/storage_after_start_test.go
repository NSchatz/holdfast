package main

import (
	"bytes"
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// mountedOver is the host with other storage mounted over one directory.
type mountedOver struct {
	startup.Platform
	dir string
}

func (m mountedOver) Inspect(path string) (startup.Info, error) {
	info, err := m.Platform.Inspect(path)
	if path == m.dir {
		info.DevID, info.Region.FS = "dev:late", "dev:late"
	}
	return info, err
}

func (m mountedOver) FSType(path string) (string, error) {
	if path == m.dir {
		return "nfs4", nil
	}
	return m.Platform.FSType(path)
}

func (m mountedOver) MountPoint(path string) (bool, error) { return path == m.dir, nil }

// The command hands the engine the storage its start accepted and a way to look at the host
// again. The start sees one layout and every later look sees a NAS mounted over a covered
// directory: the file there is not processed, and the one beside it is.
func TestRun_StorageMountedAfterTheStartIsNotProcessed(t *testing.T) {
	cfgPath, lib, state := boundedLayout(t, "")
	late := touch(t, filepath.Join(lib, "nas", "late.mkv"))
	beside := touch(t, filepath.Join(lib, "tv", "beside.mkv"))

	old := startupPlatform
	t.Cleanup(func() { startupPlatform = old })
	var looks atomic.Int64
	startupPlatform = func() startup.Platform {
		if looks.Add(1) == 1 {
			return old()
		}
		return mountedOver{Platform: old(), dir: filepath.Join(lib, "nas")}
	}

	var out, errOut bytes.Buffer
	if code := dispatch([]string{"run", "--config", cfgPath}, &out, &errOut); code != exitOK {
		t.Fatalf("run exited %d: %s", code, errOut.String())
	}
	st, err := store.Open(filepath.Join(state, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.List(context.Background(), []store.Status{store.Pending, store.Probing, store.Skipped, store.Failed, store.Done}, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		seen[row.Path] = true
	}
	if seen[late] || !seen[beside] {
		t.Errorf("the ledger holds %v, want %s and not %s", seen, beside, late)
	}
}
