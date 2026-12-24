package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// takesPath are the commands that read an argument which is not a flag, and refuse a second one
// themselves. Every other command reads none, a command added later included.
var takesPath = map[string]bool{"restore": true, "requeue": true}

// refuseArguments refuses arguments a command does not read, and says what to write instead.
// The flag package stops at the first argument that is not a flag, so that one and every flag
// after it would be dropped: `run film.mkv --limit 1` was a run over the whole library.
func refuseArguments(stderr io.Writer, command string, args []string, instead string) int {
	got := strconv.Quote(args[0])
	if more := len(args) - 1; more > 0 {
		got += fmt.Sprintf(" and %d more", more)
	}
	fmt.Fprintf(stderr, "holdfast: %s takes no positional argument (got %s), and nothing was done: that argument and "+
		"everything after it, flags included, would be ignored. %s\n", command, got, instead)
	return exitUsage
}

// insteadOfArgument is what to write in place of fs's first argument, given the --config that
// was read before it.
func insteadOfArgument(fs *flag.FlagSet, config string) string {
	arg := fs.Arg(0)
	info, err := os.Stat(arg)
	switch ext := filepath.Ext(arg); {
	case config == "" && (ext == ".yaml" || ext == ".yml"):
		return fmt.Sprintf("The configuration is named with a flag: --config %q", arg)
	case fs.Lookup("file") == nil:
		return fmt.Sprintf("`holdfast %s -h` lists its flags", fs.Name())
	case err == nil && !info.IsDir():
		return fmt.Sprintf("To process that one file, write --file %q", arg)
	default:
		return "One file is named with --file, in quotes when its path has a space. The folders a run covers are " +
			"library_roots in the configuration"
	}
}
