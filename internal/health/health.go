// Package health is the library health sweep (docs/design/health-sweep.md#health-sweep):
// on a schedule, under `holdfast serve`, it decodes the video of every source the enumeration
// offers and RECORDS what it found. It is report-only by construction. Nothing here
// writes, renames, moves, deletes, truncates or touches a library file, and nothing it
// records is read by the encode pipeline: the sweep reports and an operator decides.
//
// The sweep is resumable. Its progress is the ledger's (store.HealthLedger), so a restart
// mid-sweep resumes the same sweep and decodes only the files it has not yet checked, or
// whose size or modification time moved since it checked them.
package health

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// Decoder fully decodes one file. ok reports a clean decode to the end; when it is false,
// reason says what the decoder reported. A non-nil err means NO VERDICT was reached - the
// decoder could not be run, or ctx ended - and nothing is recorded for the file.
type Decoder interface {
	Decode(ctx context.Context, path string) (ok bool, reason string, err error)
}

// Reporter hears what a sweep found. Every method must be cheap and non-blocking: it runs
// on the sweep's own goroutines.
type Reporter interface {
	// HealthFileChecked is told of every result recorded.
	HealthFileChecked(result store.HealthResult)
	// HealthSweepFinished is told once per sweep that ran to the end, with the sweep's
	// counts and the files it found corrupt or unreadable.
	HealthSweepFinished(sweep store.HealthSweep, problems []store.HealthCheck)
}

// State is what the sweep is doing right now, as the read surface reports it.
type State string

const (
	// StateOff is a daemon whose configuration schedules no sweep.
	StateOff State = "off"
	// StateIdle is a sweep scheduled and not due.
	StateIdle State = "idle"
	// StateRunning is a sweep under way.
	StateRunning State = "running"
	// StateWaiting is a sweep that is due or under way and may not start a decode now: the
	// daemon is paused, the run window, the load cap or the streaming pause says no, or all
	// that is left to check is on storage that is away.
	StateWaiting State = "waiting"
)

// Live is the sweeper's in-memory state, which the ledger does not hold.
type Live struct {
	State State
	// Why is the reason while State is StateWaiting: the scheduler's, or the storage's.
	Why string
}

// maxReportedProblems bounds the problem list a finished sweep hands its reporters, so one
// notification cannot grow with the library.
const maxReportedProblems = 20

// DefaultPoll is how often an idle sweeper asks whether a sweep is due, and how often a
// waiting one asks the scheduler again. A minute is ASSUMED to be fine-grained enough for
// an interval measured in hours and for a run window measured in minutes.
const DefaultPoll = time.Minute

// Missed is what one pass over the library could not read. The zero value is nothing.
type Missed struct {
	// Away is where storage was away. It keeps the sweep from finishing: what was on it is
	// checked when it is back.
	Away []string
	// Unread is what could not be read on storage that is there. It does not hold the sweep:
	// the last results for it are kept, and it is reported as unreadable.
	Unread store.HealthUnread
}

// Sweeper runs the sweep. The zero value is not usable; set every field New sets.
type Sweeper struct {
	// Interval is the time from the end of one sweep to the start of the next.
	Interval time.Duration
	// Workers is how many decodes run at once. One is the default and the modest choice.
	Workers int
	// Ledger is where the sweep's progress and results are kept.
	Ledger store.HealthLedger
	// Sources hands every source the enumeration offers to offer, stopping when stop
	// returns true or offer returns false. It is the engine's own enumeration in the
	// daemon, so the sweep reads the set a scan would offer: the path filters, the
	// retention area and the work-in-progress names are kept out exactly as they are there.
	// It returns what it could not read.
	Sources func(stop func() bool, offer func(path string) bool) Missed
	// Away says where what holds a directory is not the storage it was when the daemon
	// started, and why; why is "" when it is. nil is storage that never goes away.
	Away func(dir string) (at, why string)
	// Decoder is the full decode.
	Decoder Decoder
	// MayRun answers whether a NEW decode may start now, and why not. nil always may.
	MayRun func(ctx context.Context) (bool, string)
	// Reporters hear what was found; nil entries are not allowed.
	Reporters []Reporter
	Log       *slog.Logger

	// Seams. Production uses the wall clock and the filesystem.
	Now  func() time.Time
	Wait func(ctx context.Context, d time.Duration) bool
	Poll time.Duration
	stat func(string) (fs.FileInfo, error)
	open func(string) error

	mu   sync.Mutex
	live Live
}

// New builds a Sweeper with the production seams.
func New(interval time.Duration, workers int, ledger store.HealthLedger,
	sources func(stop func() bool, offer func(path string) bool) Missed, dec Decoder, log *slog.Logger) *Sweeper {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Sweeper{
		Interval: interval, Workers: workers, Ledger: ledger, Sources: sources, Decoder: dec,
		Log: log.With("component", "health-sweep"), Now: time.Now, Wait: sleep, Poll: DefaultPoll,
		stat: os.Stat, open: openForRead, live: Live{State: StateIdle},
	}
}

// sleep waits d or until ctx ends, reporting whether the wait ran its course.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// openForRead proves this process may READ the file, and closes it at once. It opens for
// reading only; nothing is written.
func openForRead(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// Live is the sweeper's current state.
func (s *Sweeper) Live() Live {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live
}

func (s *Sweeper) setLive(l Live) {
	s.mu.Lock()
	s.live = l
	s.mu.Unlock()
}

// Run asks whether a sweep is due every Poll, and runs one whenever it is, until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	s.Log.Info("health sweep scheduled: the video of every source is decoded to its end and the result recorded; no file is ever changed",
		"interval", s.Interval.String(), "workers", s.Workers)
	for {
		if _, err := s.RunDue(ctx); err != nil && ctx.Err() == nil {
			s.Log.Warn("the health sweep stopped before it finished; it resumes from where it got to on the next attempt",
				"err", err, "next", "asked again in "+s.Poll.String())
		}
		if !s.Wait(ctx, s.Poll) {
			return
		}
	}
}

// RunDue starts a sweep, or resumes the one a restart interrupted, when one is due, and
// runs it until it finishes or ctx ends. ran reports whether a sweep was due.
func (s *Sweeper) RunDue(ctx context.Context) (ran bool, err error) {
	sw, due, err := s.due(ctx)
	if err != nil || !due {
		return false, err
	}
	err = s.run(ctx, sw)
	s.setLive(Live{State: StateIdle})
	return true, err
}

// due decides from the LEDGER, never from memory, so a restart neither resets the
// interval nor forgets a sweep it interrupted. An unfinished sweep is always due: it is
// resumed. A finished one makes the next due Interval after it finished. With no sweep
// recorded at all, the first one is due now.
func (s *Sweeper) due(ctx context.Context) (store.HealthSweep, bool, error) {
	latest, ok, err := s.Ledger.LatestHealthSweep(ctx)
	if err != nil {
		return store.HealthSweep{}, false, err
	}
	if !ok {
		return store.HealthSweep{}, true, nil
	}
	if !latest.Finished() {
		return latest, true, nil
	}
	return store.HealthSweep{}, !s.Now().Before(latest.FinishedAt.Add(s.Interval)), nil
}

// permitted waits until a new decode may start, reporting false only when ctx ended
// first. While it waits the live state says why, and the reason is logged once per wait.
func (s *Sweeper) permitted(ctx context.Context) bool {
	if s.MayRun == nil {
		return ctx.Err() == nil
	}
	logged := false
	for {
		if ctx.Err() != nil {
			return false
		}
		ok, why := s.MayRun(ctx)
		if ok {
			if logged {
				s.Log.Info("health sweep continuing: new decodes may start again")
			}
			s.setLive(Live{State: StateRunning})
			return true
		}
		s.setLive(Live{State: StateWaiting, Why: why})
		if !logged {
			s.Log.Info("health sweep waiting: no new decode starts until this clears; a decode already running finishes",
				"why", why)
			logged = true
		}
		if !s.Wait(ctx, s.Poll) {
			return false
		}
	}
}

// run starts (sw.ID == 0) or resumes a sweep and drives it to the end of the enumeration.
// A sweep is FINISHED only when every offered source was checked: a cancelled one, or one
// whose decoder or ledger failed, stays unfinished and is resumed next time.
//
// Nor is it finished while library storage it should have read is away. It checks what is
// there, waits, and reads the library again once the storage is back; what it has checked
// already is not decoded again. Until then the last finished sweep stays the last full
// results, in the report and in the ledger, which drops the checks before the newest
// FINISHED sweep.
func (s *Sweeper) run(ctx context.Context, sw store.HealthSweep) error {
	if sw.ID == 0 {
		// A new sweep is not even opened until a decode could start, so a sweep that
		// falls due outside the run window leaves no row until the window opens.
		if !s.permitted(ctx) {
			return ctx.Err()
		}
		started, err := s.Ledger.StartHealthSweep(ctx, s.Now())
		if err != nil {
			return err
		}
		sw = started
		s.Log.Info("health sweep started", "sweep", sw.ID)
	} else {
		if err := s.Ledger.DropKeptHealthChecks(ctx, sw.ID); err != nil {
			return err
		}
		s.Log.Info("health sweep resumed: files it already checked are not decoded again unless they changed",
			"sweep", sw.ID, "started_at", sw.StartedAt.UTC().Format(time.RFC3339))
	}
	for {
		s.setLive(Live{State: StateRunning})
		missed, err := s.pass(ctx, sw)
		if err != nil {
			return err
		}
		if len(missed.Away) == 0 {
			return s.finish(ctx, sw, missed.Unread)
		}
		if !s.storageBack(ctx, sw.ID, missed.Away) {
			return ctx.Err()
		}
	}
}

// pass offers every source to the checks once, and returns what could not be read: what the
// enumeration says, and where storage was away for a file it offered.
func (s *Sweeper) pass(ctx context.Context, sw store.HealthSweep) (missed Missed, err error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu     sync.Mutex
		failed error
		lost   []string
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if gone := (*storageAwayError)(nil); errors.As(err, &gone) {
			if !slices.Contains(lost, gone.at) {
				lost = append(lost, gone.at)
			}
			return
		}
		if failed == nil {
			failed = err
		}
		cancel()
	}

	paths := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < max(s.Workers, 1); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range paths {
				if runCtx.Err() != nil {
					continue
				}
				if err := s.check(runCtx, sw, p); err != nil {
					fail(err)
				}
			}
		}()
	}
	missed = s.Sources(func() bool { return runCtx.Err() != nil }, func(p string) bool {
		select {
		case paths <- p:
			return true
		case <-runCtx.Done():
			return false
		}
	})
	close(paths)
	wg.Wait()

	if ctx.Err() != nil {
		return Missed{}, ctx.Err()
	}
	if failed != nil {
		return Missed{}, failed
	}
	missed.Away = append(missed.Away, lost...)
	return missed, nil
}

// storageBack waits until the storage at every one of these paths is what it was at the
// start, reporting false only when ctx ended first. It asks about those paths alone, so a
// long outage costs a few looks a minute and not a walk of the library. It always waits
// once, or storage that comes and goes would have the library walked without a pause.
func (s *Sweeper) storageBack(ctx context.Context, sweepID int64, away []string) bool {
	for waited := false; ; waited = true {
		why := ""
		for _, dir := range away {
			if at, w := s.away(dir); w != "" {
				why = "library storage is not what it was at the start: " + at + ": " + w +
					" (put it back as it was; if it is back already, or the change is meant, restart holdfast)"
				break
			}
		}
		if why == "" {
			if waited {
				s.Log.Info("health sweep continuing: the library storage is back", "sweep", sweepID)
				return true
			}
			why = "library storage was away for part of this sweep; the library is read again for what it held"
		}
		s.setLive(Live{State: StateWaiting, Why: why})
		if !waited {
			s.Log.Warn("health sweep not finished: library storage was away, so the last finished sweep stays the last full results; "+
				"what was there has been checked, and the rest is checked when the storage is back",
				"sweep", sweepID, "why", why,
				"next", "put the storage back as it was at the start; if it is back already, as another device say, "+
					"or the change is meant, restart holdfast")
		}
		if !s.Wait(ctx, s.Poll) {
			return false
		}
	}
}

func (s *Sweeper) away(dir string) (at, why string) {
	if s.Away == nil {
		return "", ""
	}
	return s.Away(dir)
}

// storageAwayError is a file nothing can be said about, because its storage is away.
type storageAwayError struct{ at string }

func (e *storageAwayError) Error() string { return "library storage is away at " + e.at }

// storageLost is a *storageAwayError where the storage path is on is away, and nil otherwise.
func (s *Sweeper) storageLost(path string) error {
	if at, why := s.away(filepath.Dir(path)); why != "" {
		return &storageAwayError{at: at}
	}
	return nil
}

// finish marks the sweep finished and tells the reporters.
func (s *Sweeper) finish(ctx context.Context, sw store.HealthSweep, unread store.HealthUnread) error {
	if err := s.Ledger.FinishHealthSweep(ctx, sw.ID, s.Now(), unread); err != nil {
		return err
	}
	done, ok, err := s.Ledger.LatestHealthSweep(ctx)
	if err != nil {
		return err
	}
	if !ok || done.ID != sw.ID {
		return fmt.Errorf("health sweep %d was finished and is not the newest sweep", sw.ID)
	}
	problems, err := s.Ledger.HealthProblems(ctx, sw.ID, maxReportedProblems)
	if err != nil {
		return err
	}
	s.Log.Info("health sweep finished", "sweep", done.ID, "checked", done.Counts.Checked(),
		"ok", done.Counts.OK, "corrupt", done.Counts.Corrupt, "unreadable", done.Counts.Unreadable)
	for _, r := range s.Reporters {
		r.HealthSweepFinished(done, problems)
	}
	return nil
}

// fingerprint is the pair a check is keyed against: the size and the modification time.
type fingerprint struct{ size, mtimeNS int64 }

func fingerprintOf(fi fs.FileInfo) fingerprint {
	return fingerprint{size: fi.Size(), mtimeNS: fi.ModTime().UnixNano()}
}

// errVanished is a file that was offered and is not there any more.
var errVanished = errors.New("the file is gone")

// check decides one file and records the result. It returns an error only for a fault
// that should stop the sweep (the decoder could not run, the ledger failed, ctx ended) and
// for a file whose storage is away; every property of the FILE is a recorded result instead.
func (s *Sweeper) check(ctx context.Context, sw store.HealthSweep, path string) error {
	fi, err := s.stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := s.storageLost(path); err != nil {
			return err
		}
		// Gone between the listing and now - replaced through a swap's rename is not this,
		// that leaves a file at the path. Nothing is there to report on.
		s.Log.Debug("health sweep: an offered file is gone; nothing to check", "file", path)
		return nil
	}
	if err != nil {
		return s.record(ctx, sw, path, fingerprint{}, store.HealthUnreadable,
			"could not read its attributes: "+err.Error())
	}
	fp := fingerprintOf(fi)
	if !fi.Mode().IsRegular() {
		// Never opened: opening a FIFO for reading blocks, and a device is not media.
		return s.record(ctx, sw, path, fp, store.HealthUnreadable, "not a regular file ("+fi.Mode().Type().String()+")")
	}
	prior, ok, err := s.Ledger.HealthCheckOf(ctx, sw.ID, path)
	if err != nil {
		return err
	}
	if ok && !prior.CheckedAt.Before(sw.StartedAt) && prior.Size == fp.size && prior.MtimeNS == fp.mtimeNS {
		// Checked already in this sweep, and the bytes are the ones it checked. A result from
		// before the sweep started is one an interrupted finish was keeping, and is not a check.
		return nil
	}
	if !s.permitted(ctx) {
		return ctx.Err()
	}
	result, reason, fp, err := s.decode(ctx, path, fp)
	if errors.Is(err, errVanished) {
		if err := s.storageLost(path); err != nil {
			return err
		}
		s.Log.Debug("health sweep: a file went away while it was being checked", "file", path)
		return nil
	}
	if err != nil {
		return err
	}
	return s.record(ctx, sw, path, fp, result, reason)
}

// decode reads the file through the decoder and makes sure the verdict is about ONE set of
// bytes: the fingerprint is taken again afterwards and, if it moved, the decode is run once
// more. A file that changes under both attempts is reported unreadable, never ok.
func (s *Sweeper) decode(ctx context.Context, path string, fp fingerprint) (store.HealthResult, string, fingerprint, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := s.open(path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", "", fp, errVanished
			}
			return store.HealthUnreadable, "could not open it for reading: " + err.Error(), fp, nil
		}
		ok, reason, err := s.Decoder.Decode(ctx, path)
		if err != nil {
			return "", "", fp, err
		}
		after, err := s.stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", "", fp, errVanished
		}
		if err != nil {
			return store.HealthUnreadable, "could not read its attributes after decoding: " + err.Error(), fp, nil
		}
		if now := fingerprintOf(after); now != fp {
			fp = now
			continue
		}
		if ok {
			return store.HealthOK, "", fp, nil
		}
		return store.HealthCorrupt, reason, fp, nil
	}
	return store.HealthUnreadable, "the file changed while it was being decoded, twice", fp, nil
}

// record writes one result and tells the reporters. A file that could not be read or decoded
// while its storage is away is not a damaged file, and nothing is recorded for it.
func (s *Sweeper) record(ctx context.Context, sw store.HealthSweep, path string, fp fingerprint,
	result store.HealthResult, reason string) error {
	if result != store.HealthOK {
		if err := s.storageLost(path); err != nil {
			s.Log.Warn("health sweep: a source did not pass while its storage was away; it is not recorded, and is checked again when the storage is back",
				"file", path, "result", string(result), "reason", reason, "err", err)
			return err
		}
	}
	// Never before the sweep started, whatever the clock did since: that is what a kept result is.
	at := s.Now()
	if at.Before(sw.StartedAt) {
		at = sw.StartedAt
	}
	if err := s.Ledger.RecordHealthCheck(ctx, store.HealthCheck{
		SweepID: sw.ID, Path: path, Size: fp.size, MtimeNS: fp.mtimeNS,
		CheckedAt: at, Result: result, Reason: reason,
	}); err != nil {
		return err
	}
	if result != store.HealthOK {
		s.Log.Warn("health sweep: a source did not pass a full decode; it is reported and nothing is done to it",
			"file", path, "result", string(result), "reason", reason)
	}
	for _, r := range s.Reporters {
		r.HealthFileChecked(result)
	}
	return nil
}
