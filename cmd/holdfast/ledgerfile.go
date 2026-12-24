package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// Only `run` and `serve` make a ledger, because a first start has none. Every other command reads
// or repairs what one already says, and a ledger it made for itself would answer "nothing" to an
// owner whose record is somewhere else: usually in another folder, since the default state_dir is
// taken from the folder the command runs in. So each of them finds the ledger here first.

// ledgerPath is where cfg puts the ledger, as an absolute path.
func ledgerPath(cfg *config.Config) string { return filepath.Join(stateDirPath(cfg), "jobs.db") }

// findLedger is ledgerPath, or an error that says there is no ledger there. so is what that means
// for the command.
func findLedger(cfg *config.Config, so string) (string, error) {
	path := ledgerPath(cfg)
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return path, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("cannot look for it: %w", err)
	}
	if dir := effectiveStateDir(cfg); !filepath.IsAbs(dir) {
		so += fmt.Sprintf(". state_dir is %q, which is taken from the folder this command runs in", dir)
	}
	return "", fmt.Errorf("there is none at %s, so %s", path, so)
}

// openLedger opens the ledger for a command that repairs what it says.
func openLedger(cfg *config.Config, so string) (*store.SQLite, error) {
	path, err := findLedger(cfg, so)
	if err != nil {
		return nil, fmt.Errorf("no ledger: %w", err)
	}
	st, err := store.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening job store: %w", err)
	}
	return st, nil
}

// startLedger opens the ledger for `run` and `serve`, and makes one where there is none.
func startLedger(cfg *config.Config, log *slog.Logger) (*store.SQLite, error) {
	path := ledgerPath(cfg)
	st, err := store.Open(path)
	if err == nil {
		if err = st.CheckWritable(context.Background()); err != nil {
			_ = st.Close()
		}
	}
	if store.Unwritable(err) {
		return nil, fmt.Errorf("refusing to start: the ledger %s cannot be written: %w. holdfast claims a file there "+
			"before it encodes it and records there what became of it, so it would do nothing. Give the account it runs "+
			"as (uid %d) write access to that file and to its folder, or mount the state volume read-write "+
			"(docs/docker.md#ledger-permissions)", path, err, os.Getuid())
	}
	if err != nil {
		// A step rolled back for moving rows it never declared is recorded before the
		// message: the daemon is not starting, and the counts are the finding.
		reportMigrationRefusal(log, err)
		return nil, fmt.Errorf("opening job store: %w", err)
	}
	// What this open DID to the ledger's shape, step by step, with every table's row count
	// on either side of each step. It is emitted before anything reads the ledger, because
	// it is the one moment the shape under that evidence moves.
	reportMigrations(log, st.MigrationReport())
	if madeLedger(st.MigrationReport()) {
		// At WARN for the reason logConfigWarnings gives: it is owed at any level but error.
		log.Warn("a new ledger was made, so nothing is known of earlier work: what was converted, skipped, excluded or "+
			"kept for undo. That is right on a first start. Otherwise stop holdfast and look at the state volume and at "+
			"state_dir, because the ledger it had is somewhere else (docs/docker.md#volumes-and-permissions)", "ledger", path)
	}
	return st, nil
}

// madeLedger reports whether the open that applied these steps had an empty file, or none, to start
// from: it ran the schema's first step, and over no row.
func madeLedger(applied []store.MigrationStep) bool {
	return len(applied) > 0 && applied[0].Version == 1 &&
		!slices.ContainsFunc(applied[0].Tables, func(t store.TableRows) bool { return t.Before > 0 })
}
