package main

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/startup"
)

// What each command says about the path patterns a configuration carries: the encode profiles
// and a match that can select nothing (`validate`, and the start of a run), and every pattern
// that matched nothing in a library that was walked (`plan`, and the start of a run).

// printEncodeProfiles lists the encode profiles in the order a file meets them, each with its
// match. A profile is printed nowhere else, so without this a match that selects nothing
// leaves no trace. With no profile it prints nothing.
func printEncodeProfiles(w io.Writer, cfg *config.Config) {
	if len(cfg.EncodeProfiles) == 0 {
		return
	}
	fmt.Fprintf(w, "\nencode profiles: %d, the first whose match selects a file decides it\n", len(cfg.EncodeProfiles))
	for i, p := range cfg.EncodeProfiles {
		every := ""
		if p.Match == "" {
			every = " (every file)"
		}
		fmt.Fprintf(w, "  [%d] %-16s match %q%s\n", i, p.Name, p.Match, every)
	}
}

// printUnreachableMatches is `validate`'s warning for each encode profile whose match can
// select no file, which the configuration alone gives away.
func printUnreachableMatches(w io.Writer, cfg *config.Config) {
	for _, u := range cfg.UnreachableMatches() {
		fmt.Fprintf(w, "warning: %s %q SELECTS NOTHING: %s. The files it was written for keep the settings "+
			"they inherit\n", u.Key, u.Pattern, u.Hint)
	}
}

// logUnreachableMatches is the same warning at the start of a run, one for a single file
// included.
func logUnreachableMatches(cfg *config.Config, log *slog.Logger) {
	for _, u := range cfg.UnreachableMatches() {
		log.Warn("an encode profile SELECTS NOTHING: no file under a library root can match it. The run "+
			"continues, and the files it was written for keep the settings they inherit",
			"key", u.Key, "pattern", u.Pattern, "library_roots", u.Roots, "hint", u.Hint)
	}
}

// unmatchedPatterns is every configured pattern that matched nothing in the library the
// startup walk met. It reads the walk's own listings, so it is asked BEFORE an engine takes
// them (engine.SetWalk), and it lists nothing itself.
func unmatchedPatterns(cfg *config.Config, res startup.Result) []config.UnmatchedPattern {
	watch := cfg.WatchPatterns()
	for _, dir := range res.Uncovered {
		watch.Folder(dir)
	}
	for _, dir := range res.Coverage {
		watch.Folder(dir)
		for _, ent := range res.Entries[dir] {
			if !ent.IsDir && !ent.ResolvesToDir && engine.IsSourceName(ent.Name, cfg.VideoExts) {
				watch.Source(filepath.Join(dir, ent.Name))
			}
		}
	}
	return watch.Unmatched()
}

// logUnmatchedPatterns names them once, at the start of a run that walked the whole library.
// A pattern the configuration alone gives away was named before the walk, by logPathFilters.
func logUnmatchedPatterns(cfg *config.Config, res startup.Result, log *slog.Logger) {
	said := map[string]bool{}
	for _, u := range cfg.UnreachablePatterns() {
		said[u.Key+u.Pattern] = true
	}
	for _, u := range cfg.UnreachableMatches() {
		said[u.Key+u.Pattern] = true
	}
	for _, u := range unmatchedPatterns(cfg, res) {
		if said[u.Key+u.Pattern] {
			continue
		}
		log.Warn("a configured pattern matched NOTHING in this library: no folder and no source the startup "+
			"walk met. The run continues; if this was meant to protect a folder or to choose its settings, "+
			"it is doing neither",
			"key", u.Key, "pattern", u.Pattern, "library_roots", u.Roots, "hint", u.Hint)
	}
}

// unmatchedNote is what `plan` says beneath the patterns it names.
const unmatchedNote = "an exclude_paths pattern listed here protects nothing, and an encode profile listed " +
	"here applies to no file. Every folder the startup walk met was weighed, and every source in the " +
	"folders it listed. Nothing was looked for inside a folder it did not list, so a pattern for " +
	"something in there is listed too."
