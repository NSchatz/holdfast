package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// `serve` surveys the ledger behind its listener. Every case holds the survey still through
// ledgerInputs and moves it on by a channel, so none of them turns on which side is faster; the
// one timeout they share is a hang guard.

const surveyRecord = "ledger against this configuration"

// surveyLog keeps what a daemon logged and signals each finished scan and each survey report.
type surveyLog struct {
	slog.Handler
	scans, reports chan struct{}
}

func newSurveyLog(w io.Writer) *surveyLog {
	return &surveyLog{
		Handler: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}),
		scans:   make(chan struct{}, 64),
		reports: make(chan struct{}, 64),
	}
}

func (h *surveyLog) Handle(ctx context.Context, r slog.Record) error {
	err := h.Handler.Handle(ctx, r)
	switch {
	case r.Message == "scan finished":
		h.scans <- struct{}{}
	case isSurveyReport(r.Message):
		h.reports <- struct{}{}
	}
	return err
}

// isSurveyReport picks out the first record of a survey's report, whichever of its two it is.
func isSurveyReport(msg string) bool {
	return msg == surveyRecord || strings.HasPrefix(msg, "the ledger could not be read, so what it was decided under")
}

// holdSurvey makes every survey stop before it issues its read, until release is closed.
// entered receives one value per survey that got there.
func holdSurvey(t *testing.T) (entered, release chan struct{}) {
	t.Helper()
	entered, release = make(chan struct{}, 8), make(chan struct{})
	replaceLedgerInputs(t, func(cfg config.Config) store.InputsForPath {
		entered <- struct{}{}
		held(release)
		return engine.DecisionInputsPerPath(cfg)
	})
	return entered, release
}

// held waits for release. Its bound is a hang guard, past every wait these cases make, so that
// a survey nothing will release fails its test instead of stopping the run.
func held(release <-chan struct{}) {
	select {
	case <-release:
	case <-time.After(2 * waitHTTPFloor):
	}
}

func replaceLedgerInputs(t *testing.T, with func(config.Config) store.InputsForPath) {
	t.Helper()
	was := ledgerInputs
	ledgerInputs = with
	t.Cleanup(func() { ledgerInputs = was })
}

func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitHTTPFloor):
		t.Fatalf("%s never happened", what)
		panic("unreachable")
	}
}

// surveyServeConfig is a serve configuration over an empty library, with the control token
// "tok", and the ledger path it names.
func surveyServeConfig(t *testing.T) (cfg *config.Config, lib, dbPath, base string) {
	t.Helper()
	addr := freeAddr(t)
	cfgPath, state := writeServeConfig(t, addr)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("tok\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	body := string(readAll(t, cfgPath)) + "server_auth_token: file:" + token + "\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = loadConfigFile(t, cfgPath)
	return cfg, cfg.LibraryRoots[0], filepath.Join(state, "jobs.db"), "http://" + addr
}

// movedRow writes a file at path and a done row for it, taken under inputs no configuration
// here offers, so that the next scan re-opens it.
func movedRow(t *testing.T, st *store.SQLite, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("not a video"), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	ctx, fp := context.Background(), probe.Fingerprint(path)
	if ok, err := st.Claim(ctx, path, fp, "seed", 3, store.DecisionInputs{}); err != nil || !ok {
		t.Fatalf("seed claim: ok=%v err=%v", ok, err)
	}
	if err := st.Finish(ctx, path, fp, store.Done, &store.Outcome{
		DecisionInputs: store.InputsRead(map[string]string{engine.InputCRF: "1"}),
	}, 3); err != nil {
		t.Fatalf("seed finish: %v", err)
	}
}

// movedNow is how many rows a survey of the ledger as it stands NOW counts as moved.
func movedNow(t *testing.T, dbPath string, cfg *config.Config) int64 {
	t.Helper()
	got, err := store.SurveyLedgerDecisionInputs(context.Background(), dbPath, engine.DecisionInputsPerPath(*cfg))
	if err != nil {
		t.Fatalf("survey the live ledger: %v", err)
	}
	return got.Moved
}

// surveyReports is the first record of every survey report in logs.
func surveyReports(t *testing.T, logs string) []map[string]any {
	t.Helper()
	return slices.DeleteFunc(logRecords(t, bytes.NewBufferString(logs)),
		func(r map[string]any) bool { return !isSurveyReport(r["msg"].(string)) })
}

// TestServe_ListensWhileTheLedgerSurveyRuns holds the survey before it has read anything. The
// listener answers, the first scan re-opens one row and a scan asked for over the API re-opens
// another, and the survey still reports the ledger as it was before either: two moved rows, in
// the records `run` writes, each once.
//
// A survey ahead of the listener never lets it answer. A view fixed any later than the start of
// the survey counts neither row.
func TestServe_ListensWhileTheLedgerSurveyRuns(t *testing.T) {
	cfg, lib, dbPath, base := surveyServeConfig(t)
	first, later := filepath.Join(lib, "first.mkv"), filepath.Join(lib, "later.mkv")
	seedLedger(t, filepath.Dir(dbPath), func(st *store.SQLite) {
		movedRow(t, st, first)
		movedRow(t, st, later)
	})
	// The second file is away for the first scan and back, unchanged, for the one asked for.
	away := filepath.Join(t.TempDir(), "later.mkv")
	if err := os.Rename(later, away); err != nil {
		t.Fatal(err)
	}
	if got := movedNow(t, dbPath, cfg); got != 2 {
		t.Fatalf("the seeded ledger holds %d moved row(s), want 2", got)
	}

	entered, release := holdSurvey(t)
	logs := &lockedBuffer{}
	handler := newSurveyLog(logs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- runServer(ctx, cfg, slog.New(handler), io.Discard) }()

	await(t, entered, "the survey")
	waitHTTP(t, base+"/api/summary", 0)
	await(t, handler.scans, "the first scan's end")
	if got := movedNow(t, dbPath, cfg); got != 1 {
		t.Fatalf("after the first scan the ledger holds %d moved row(s), want 1: the scan re-opened "+
			"nothing, so this run proves nothing:\n%s", got, logs)
	}
	if err := os.Rename(away, later); err != nil {
		t.Fatal(err)
	}
	if code := httpPostCode(t, base+"/api/rescan", "tok"); code/100 != 2 {
		t.Fatalf("POST /api/rescan = %d", code)
	}
	await(t, handler.scans, "the requested scan's end")
	if got := movedNow(t, dbPath, cfg); got != 0 {
		t.Fatalf("after the requested scan the ledger holds %d moved row(s), want 0:\n%s", got, logs)
	}
	if strings.Contains(logs.String(), surveyRecord) {
		t.Fatal("the survey reported while it was held")
	}

	close(release)
	await(t, handler.reports, "the survey's report")
	cancel()
	if code := await(t, done, "serve's exit"); code != 0 {
		t.Fatalf("runServer = %d, want 0:\n%s", code, logs)
	}
	got := surveyReports(t, logs.String())
	if len(got) != 1 || got[0]["rows_taken_under_a_moved_configuration"] != float64(2) {
		t.Errorf("the survey reported %v, want one report of the 2 rows that had moved when it started", got)
	}
}

// TestLedgerSurvey_CountsTheLedgerAsItStoodWhenItStarted is the same order on the survey alone,
// held before its read while a row is re-opened through the write handle, and it grades what is
// written: exactly the records surveyLedger, which is what `run` calls, writes for the same
// ledger.
func TestLedgerSurvey_CountsTheLedgerAsItStoodWhenItStarted(t *testing.T) {
	cfg, lib, dbPath, _ := surveyServeConfig(t)
	film := filepath.Join(lib, "film.mkv")
	seedLedger(t, filepath.Dir(dbPath), func(st *store.SQLite) { movedRow(t, st, film) })
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var want bytes.Buffer
	surveyLedger(context.Background(), cfg, st, slog.New(slog.NewJSONHandler(&want, nil)))

	entered, release := holdSurvey(t)
	got := &lockedBuffer{}
	survey := startLedgerSurvey(context.Background(), cfg, st, slog.New(slog.NewJSONHandler(got, nil)))
	await(t, entered, "the survey")
	now, _, _ := engine.DecisionInputsPerPath(*cfg)(film, nil)
	if ok, err := st.Claim(context.Background(), film, probe.Fingerprint(film), "w", 3, now); err != nil || !ok {
		t.Fatalf("the row was not re-opened while the survey was held: ok=%v err=%v", ok, err)
	}
	if got := movedNow(t, dbPath, cfg); got != 0 {
		t.Fatalf("the re-opened row still counts as moved (%d)", got)
	}
	close(release)
	survey.wait()

	w := surveyReports(t, want.String())
	if len(w) != 1 || w[0]["rows_taken_under_a_moved_configuration"] != float64(1) {
		t.Fatalf("the reference survey did not count one moved row: %v", w)
	}
	if stripTime(want.String()) != stripTime(got.String()) {
		t.Errorf("serve's survey wrote\n%s\nwant, byte for byte, what run's writes\n%s", got, &want)
	}
}

// stripTime drops the leading time field of each JSON record.
func stripTime(logs string) string {
	lines := strings.Split(logs, "\n")
	for i, l := range lines {
		if _, rest, ok := strings.Cut(l, `,"level"`); ok {
			lines[i] = `{"level"` + rest
		}
	}
	return strings.Join(lines, "\n")
}

// TestServe_ShutdownJoinsTheLedgerSurvey: a daemon told to stop while its survey is held waits
// for it, with the job store still open, and exits 0 once it has gone.
func TestServe_ShutdownJoinsTheLedgerSurvey(t *testing.T) {
	cfg, _, dbPath, base := surveyServeConfig(t)
	entered, release := holdSurvey(t)
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- runServer(ctx, cfg, slog.New(newSurveyLog(logs)), io.Discard) }()
	await(t, entered, "the survey")
	waitHTTP(t, base+"/", 0)
	cancel()

	// The daemon is AT the join, read off its own stack, or it has returned without one.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	hang := time.After(waitHTTPFloor)
	stacks := make([]byte, 8<<20)
	for !bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte("main.(*ledgerSurvey).wait")) {
		select {
		case <-done:
			close(release)
			t.Fatalf("serve returned, and closed the job store, with the survey still running:\n%s", logs)
		case <-hang:
			t.Fatalf("serve neither returned nor waited for the survey:\n%s", logs)
		case <-tick.C:
		}
	}
	if _, err := os.Stat(dbPath + "-wal"); err != nil {
		t.Errorf("the job store is not open while the survey still runs: %v", err)
	}
	close(release)
	if code := await(t, done, "serve's exit"); code != 0 {
		t.Errorf("runServer = %d, want 0:\n%s", code, logs)
	}
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Errorf("a handle on the ledger outlived serve (stat of its write-ahead log: %v)", err)
	}
}

// TestLedgerSurvey_ACancelledSurveyStopsAtTheRowItIsOn: cancelled inside the first of three
// rows, the survey reads no other, and what it says is that it was stopped, not that the ledger
// could not be read.
func TestLedgerSurvey_ACancelledSurveyStopsAtTheRowItIsOn(t *testing.T) {
	cfg, lib, dbPath, _ := surveyServeConfig(t)
	seedLedger(t, filepath.Dir(dbPath), func(st *store.SQLite) {
		for _, name := range []string{"a.mkv", "b.mkv", "c.mkv"} {
			movedRow(t, st, filepath.Join(lib, name))
		}
	})
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	reading, release := make(chan struct{}, 3), make(chan struct{})
	rows := 0
	replaceLedgerInputs(t, func(cfg config.Config) store.InputsForPath {
		inputs := engine.DecisionInputsPerPath(cfg)
		return func(path string, height *int) (store.DecisionInputs, bool, bool) {
			rows++
			reading <- struct{}{}
			held(release)
			return inputs(path, height)
		}
	})
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	survey := startLedgerSurvey(ctx, cfg, st, slog.New(slog.NewJSONHandler(logs, nil)))
	await(t, reading, "the survey's first row")
	cancel()
	close(release)
	survey.wait()

	if rows != 1 {
		t.Errorf("the cancelled survey read %d rows, want the 1 it was on", rows)
	}
	recs := logRecords(t, bytes.NewBufferString(logs.String()))
	if len(recs) != 1 || recs[0]["level"] != "INFO" || !strings.Contains(recs[0]["msg"].(string), "stopped by the shutdown") {
		t.Errorf("a survey cut off by the shutdown wrote %v, want the one record saying so", recs)
	}
}

// TestServe_AFailedLedgerSurveyIsReportedAndSurvived: a row the survey cannot read costs the
// report, said once at WARN as it always was, and neither the start nor the exit code.
func TestServe_AFailedLedgerSurveyIsReportedAndSurvived(t *testing.T) {
	cfg, lib, dbPath, base := surveyServeConfig(t)
	seedLedger(t, filepath.Dir(dbPath), func(st *store.SQLite) { movedRow(t, st, filepath.Join(lib, "film.mkv")) })
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE jobs SET path = '/gone/film.mkv', source_height = 'tall'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	entered, release := holdSurvey(t)
	logs := &lockedBuffer{}
	handler := newSurveyLog(logs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- runServer(ctx, cfg, slog.New(handler), io.Discard) }()
	await(t, entered, "the survey")
	waitHTTP(t, base+"/", 0)
	close(release)
	await(t, handler.reports, "the survey's report")
	waitHTTP(t, base+"/", 0)
	cancel()
	if code := await(t, done, "serve's exit"); code != 0 {
		t.Errorf("runServer = %d after a failed survey, want 0", code)
	}

	got := surveyReports(t, logs.String())
	if len(got) != 1 || got[0]["level"] != "WARN" || got[0]["ledger"] != dbPath ||
		got[0]["next"] != "the scan runs unaffected" || got[0]["err"] == nil {
		t.Errorf("a failed survey wrote %v, want one WARN naming the ledger, the error and what happens next", got)
	}
}

// TestLedgerSurvey_WithNoPinnedViewItIsMadeBeforeTheStart: where the view cannot be pinned the
// survey is made on the write handle and has reported by the time startLedgerSurvey returns, so
// the order holds without one.
func TestLedgerSurvey_WithNoPinnedViewItIsMadeBeforeTheStart(t *testing.T) {
	cfg, lib, _, _ := surveyServeConfig(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "elsewhere.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	movedRow(t, st, filepath.Join(lib, "film.mkv"))

	logs := &lockedBuffer{}
	survey := startLedgerSurvey(context.Background(), cfg, st, slog.New(slog.NewJSONHandler(logs, nil)))
	recs := logRecords(t, bytes.NewBufferString(logs.String()))
	survey.wait()
	if len(recs) < 2 || recs[0]["level"] != "WARN" || recs[0]["err"] == nil {
		t.Fatalf("the survey that could not be pinned wrote %v, want a WARN and then the report", recs)
	}
	i := slices.IndexFunc(recs, func(r map[string]any) bool { return r["msg"] == surveyRecord })
	if i != 1 || recs[i]["rows_taken_under_a_moved_configuration"] != float64(1) {
		t.Errorf("the report is record %d of %v, want the second, counting 1 moved row", i, recs)
	}
}
