package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// `holdfast run` exits 0 only where the ledger records every file it offered, and LedgerFailures is
// how it knows. Each case is a file on its way to another outcome, and a ledger that fails for it
// there.

var errFull = errors.New("database or disk is full")

// refusingStore fails the one method.
type refusingStore struct {
	store.Store
	method string
}

func (s refusingStore) PathIsExcluded(ctx context.Context, path string) (bool, error) {
	if s.method == "PathIsExcluded" {
		return false, errFull
	}
	return s.Store.PathIsExcluded(ctx, path)
}

func (s refusingStore) LiveRetentionsAt(ctx context.Context, path string) ([]store.Retained, error) {
	if s.method == "LiveRetentionsAt" {
		return nil, errFull
	}
	return s.Store.LiveRetentionsAt(ctx, path)
}

func (s refusingStore) RecordSkip(ctx context.Context, path, key, reason string, by store.Decision, profile string, src store.SourceFacts) (bool, error) {
	if s.method == "RecordSkip" {
		return false, errFull
	}
	return s.Store.RecordSkip(ctx, path, key, reason, by, profile, src)
}

func (s refusingStore) Claim(ctx context.Context, path, key, worker string, max int, in store.DecisionInputs, supersede ...string) (bool, error) {
	if s.method == "Claim" {
		return false, errFull
	}
	return s.Store.Claim(ctx, path, key, worker, max, in, supersede...)
}

func (s refusingStore) Finish(ctx context.Context, path, key string, st store.Status, o *store.Outcome, max int) error {
	if s.method == "Finish" {
		return errFull
	}
	return s.Store.Finish(ctx, path, key, st, o, max)
}

func (s refusingStore) RecordSwapIncident(ctx context.Context, in store.SwapIncident) error {
	if s.method == "RecordSwapIncident" {
		return errFull
	}
	return s.Store.RecordSwapIncident(ctx, in)
}

// failedEncode is an encoder that writes nothing and fails.
type failedEncode struct{}

func (failedEncode) Encode(context.Context, string, string, *probe.VideoProps) error {
	return errors.New("no encode")
}

func TestLedgerFailures_CountsEachFileOnce(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	film := filepath.Join(t.TempDir(), "film.mkv")
	mkH264(t, ffmpeg, film, "8M")
	h264, err := os.ReadFile(film)
	if err != nil {
		t.Fatal(err)
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, method string
		arrange      func(t *testing.T, ts *testStore, src string)
		cfg          func(*config.Config)
		rename       func(oldpath, newpath string) error
	}{
		{name: "nothing is refused"},
		{name: "whether the path is withheld", method: "PathIsExcluded"},
		{name: "that it is withheld", method: "RecordSkip", arrange: func(t *testing.T, ts *testStore, src string) {
			_, err := ts.ExcludePath(context.Background(), src)
			must(t, err)
		}},
		{name: "whether an earlier original is held", method: "LiveRetentionsAt"},
		{name: "that an earlier original is held", method: "RecordSkip", arrange: func(t *testing.T, ts *testStore, src string) {
			must(t, ts.Retain(context.Background(), store.Retained{SourcePath: src, SwappedPath: src, SwappedFingerprint: "1:1",
				RetainedPath: src + ".held", RetainedAt: 1, ExpiresAt: 1 << 40}))
		}},
		{name: "that it is hardlinked", method: "RecordSkip", arrange: func(t *testing.T, _ *testStore, src string) {
			must(t, os.Link(src, filepath.Join(t.TempDir(), "seed")))
		}},
		{name: "the claim", method: "Claim"},
		{name: "the claim of a file whose height is not known", method: "Claim",
			arrange: func(t *testing.T, _ *testStore, src string) { must(t, os.WriteFile(src, []byte("no film"), 0o644)) },
			cfg:     func(c *config.Config) { c.MaxHeight = 240 }},
		{name: "a skip", method: "Finish", cfg: func(c *config.Config) { c.MinBitrateKbps = 1 << 30 }},
		{name: "a failure", method: "Finish"},
		{name: "a swap that went wrong", method: "RecordSwapIncident", rename: applyingRename(errSwap)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "film.mkv")
			must(t, os.WriteFile(src, h264, 0o644))
			cfg := baseCfg(root)
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			ts := newTestStore(t, root)
			if tc.arrange != nil {
				tc.arrange(t, ts, src)
			}
			prober := probe.New(ffmpeg, ffprobe)
			var enc Encoder = failedEncode{}
			if tc.rename != nil {
				enc = FFmpegEncoder{FFmpeg: ffmpeg, Cfg: cfg, Probe: prober}
			}
			eng := New(cfg, prober, enc, refusingStore{Store: ts, method: tc.method}, discardLogger())
			eng.renameFn = tc.rename
			want, wantErr := 1, errFull
			if tc.method == "" {
				want, wantErr = 0, nil
			}
			must(t, eng.RunOneshot(context.Background()))
			if n, last := eng.LedgerFailures(); n != want || !errors.Is(last, wantErr) {
				t.Errorf("LedgerFailures = %d, %v, want %d, %v", n, last, want, wantErr)
			}
		})
	}

	// A pass that was stopped is not the ledger's failure.
	stopped := New(baseCfg(t.TempDir()), nil, nil, nil, discardLogger())
	stopped.ledgerFailed(fmt.Errorf("store: claim begin tx: %w", context.Canceled))
	if n, last := stopped.LedgerFailures(); n != 0 || last != nil {
		t.Errorf("a claim that was cancelled counts as %d, %v", n, last)
	}
}
