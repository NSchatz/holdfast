package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// The engine a daemon runs knows every mount the startup walk found, a bind mount on the
// library's own filesystem included, which only the mount table shows. Without it, that mount
// going away reads as an ordinary folder somebody emptied, and its rows are pruned.
func TestBuildEngine_TheDaemonKnowsTheMountsTheStartupWalkFound(t *testing.T) {
	cfgPath, lib, _, src := preflightLibrary(t, "history_retention_rows: 1\n")
	tv := filepath.Join(lib, "tv")
	old := startupPlatform
	startupPlatform = func() startup.Platform {
		return startup.System(fixedType("ext4"), func(p string) (bool, error) { return p == tv, nil })
	}
	t.Cleanup(func() { startupPlatform = old })

	// No source for the pass to encode; the file keeps the root itself from being empty.
	if err := os.Rename(src, filepath.Join(lib, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	files := []string{filepath.Join(tv, "a.dat"), filepath.Join(tv, "b.dat"), filepath.Join(tv, "c.dat")}
	if err := os.Mkdir(tv, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	log, _ := jsonLog()
	eng, st, code := buildEngine(cfg, log, io.Discard, classifyScope{})
	if code != 0 {
		t.Fatalf("buildEngine exit code = %d", code)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	for _, f := range files {
		key := probe.Fingerprint(f)
		if _, err := st.Claim(ctx, f, key, "w0", 3, store.DecisionInputs{}); err != nil {
			t.Fatal(err)
		}
		if err := st.Finish(ctx, f, key, store.Skipped, &store.Outcome{Reason: "low-bitrate"}, 3); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f); err != nil { // the mount goes away: its bare mountpoint is left
			t.Fatal(err)
		}
	}

	if err := eng.RunOneshot(ctx); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
	rows, err := st.List(ctx, []store.Status{store.Skipped}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(files) {
		t.Errorf("%d of %d rows are left for files on a mount that went away", len(rows), len(files))
	}
}
