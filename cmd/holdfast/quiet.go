package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The quiet stretch of `serve` (docs/quiet.md): on SIGUSR1 it takes no new file, lets the
// ones at work finish, and then says so in its log and in its process name. Whoever wants to
// stop it reads that name, needs no credential for it, and interrupts nothing.
//
// It only ever DELAYS work. It holds the feed exactly as POST /api/pause does and touches no
// file, no ledger row, no gate and no setting; nothing about it is stored, so any start of the
// process begins as usual.

// cmdQuiet sends the signal, for a container that has nothing else to send it with:
// `docker exec holdfast holdfast quiet`. It signals a `holdfast serve` and nothing else.
func cmdQuiet(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("quiet", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pid := fs.Int("pid", 1, "the process id of the serve to ask; in a container it is 1")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "holdfast: quiet takes no argument, got %q\n", fs.Args())
		return 2
	}
	if *pid < 1 {
		fmt.Fprintf(stderr, "holdfast: %d is no process id\n", *pid)
		return 2
	}
	argv, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", *pid))
	if err != nil {
		fmt.Fprintf(stderr, "holdfast: process %d cannot be looked at: %v\n", *pid, err)
		return 1
	}
	words := bytes.Split(argv, []byte{0})
	if len(words) < 2 || !strings.HasPrefix(filepath.Base(string(words[0])), "holdfast") || string(words[1]) != "serve" {
		fmt.Fprintf(stderr, "holdfast: process %d is no `holdfast serve`; nothing was sent\n", *pid)
		return 1
	}
	if err := syscall.Kill(*pid, syscall.SIGUSR1); err != nil {
		fmt.Fprintf(stderr, "holdfast: process %d could not be signalled: %v\n", *pid, err)
		return 1
	}
	fmt.Fprintf(stdout, "asked. It takes no new file and finishes the ones at work, which can take hours; "+
		"then its process name is %s\n", quietName)
	return 0
}

// quietName is the process name (/proc/<pid>/comm) that says a stop interrupts nothing. The
// kernel keeps 15 bytes of a name.
const quietName = "holdfast-quiet"

// quietTimes is how long each part takes. A test shortens it.
var quietTimes = struct {
	// rest is how long it stays quiet, counted from the moment it is.
	rest time.Duration
	// grace is how long it still takes no file once its own name is back, so a reader that
	// saw the quiet name just before has that long to act on it.
	grace time.Duration
	// poll is how often it looks whether the files at work have finished.
	poll time.Duration
}{rest: 2 * time.Hour, grace: time.Minute, poll: time.Second}

// restController is the part of server.Controller a rest drives.
type restController interface {
	Rest()
	EndRest()
	Scanning() bool
	Rescan() (started bool, reason string)
}

// quietRest is one serve's answer to SIGUSR1.
type quietRest struct {
	ctrl restController
	// jobs is how many files are in the pipeline outside a scan (engine.JobsInFlight).
	jobs func() int
	log  *slog.Logger

	signals chan os.Signal
	// readName and writeName are the process's own name.
	readName  func() (string, error)
	writeName func(string) error
}

// newQuietRest takes SIGUSR1 from here on. A signal that comes before run is kept for it.
func newQuietRest(ctrl restController, jobs func() int, log *slog.Logger) *quietRest {
	q := &quietRest{
		ctrl: ctrl, jobs: jobs, log: log,
		signals:   make(chan os.Signal, 1),
		readName:  readProcessName,
		writeName: writeProcessName,
	}
	signal.Notify(q.signals, syscall.SIGUSR1)
	return q
}

// run answers signals until ctx ends.
func (q *quietRest) run(ctx context.Context) {
	defer signal.Stop(q.signals)
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.signals:
			q.rest(ctx)
		}
	}
}

// rest is one whole answer: stop the feed, wait, say it, rest, take the name back, and only
// then take files again. Every way out but ctx's ends with the process's own name and the feed
// as it was. ctx's leaves both, because the process is ending.
func (q *quietRest) rest(ctx context.Context) {
	name, err := q.readName()
	if err != nil {
		q.log.Warn("SIGUSR1: this process cannot read its own name, so it could not say when it is quiet; "+
			"nothing changes and files are taken as before", "err", err)
		return
	}
	q.ctrl.Rest()
	q.log.Info("SIGUSR1: no new file is taken; the files at work finish first", "in_flight", q.jobs())

	for again := true; again; {
		if !q.untilNothingRuns(ctx) {
			return
		}
		if err := q.writeName(quietName); err != nil {
			q.log.Warn("SIGUSR1: this process cannot change its name, so it could not say that it is quiet; "+
				"files are taken again", "err", err)
			break
		}
		q.log.Info("quiet: no file is at work and none is taken, so a stop interrupts nothing",
			"process_name", quietName, "until", time.Now().Add(quietTimes.rest).Format(time.RFC3339))
		if !q.pass(ctx, quietTimes.rest) {
			return
		}
		// The name first. While it cannot be put back no file is taken, since a reader would
		// still be told that a stop interrupts nothing.
		for q.writeName(name) != nil {
			q.log.Warn("the quiet stretch is over but this process cannot put its own name back; "+
				"no file is taken until it can", "process_name", name)
			if !q.pass(ctx, quietTimes.grace) {
				return
			}
		}
		q.log.Info("the quiet stretch is over; files are taken again shortly", "in", quietTimes.grace.String())
		// Asked again before a file was taken: quiet once more, for its full length.
		if again, err = q.asked(ctx, quietTimes.grace); err != nil {
			return
		}
	}

	q.ctrl.EndRest()
	if started, reason := q.ctrl.Rescan(); !started {
		q.log.Info("no scan started after the quiet stretch", "reason", reason)
	}
}

// untilNothingRuns waits until no scan runs and no file is in the pipeline, and reports false
// when ctx ended first. The scan is asked first: none starts while the feed is held, so once it
// is over the jobs that are left are the only ones there can be.
func (q *quietRest) untilNothingRuns(ctx context.Context) bool {
	for q.ctrl.Scanning() || q.jobs() > 0 {
		if !q.pass(ctx, quietTimes.poll) {
			return false
		}
	}
	return ctx.Err() == nil
}

// pass waits for d, in which a signal changes nothing, and reports false when ctx ended first.
func (q *quietRest) pass(ctx context.Context, d time.Duration) bool {
	over := time.NewTimer(d)
	defer over.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-q.signals:
			q.log.Info("SIGUSR1 again: already asked, nothing changes")
		case <-over.C:
			return true
		}
	}
}

// asked waits for d or a signal, and reports whether one came; its error is ctx's.
func (q *quietRest) asked(ctx context.Context, d time.Duration) (bool, error) {
	over := time.NewTimer(d)
	defer over.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-q.signals:
		return true, nil
	case <-over.C:
		return false, nil
	}
}

// processName is this process's name as `ps` and /proc/<pid>/comm give it, on Linux.
const processName = "/proc/self/comm"

func readProcessName() (string, error) {
	b, err := os.ReadFile(processName)
	return strings.TrimSuffix(string(b), "\n"), err
}

func writeProcessName(name string) error {
	f, err := os.OpenFile(processName, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(name); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
