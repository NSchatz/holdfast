package main

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/store"
)

// The ledger survey a start makes: what the ledger was decided under, against the
// configuration in force. A scan offers every row whose recorded decision inputs have moved -
// and every row that records none - back to the guards, and an operator meeting a burst of
// activity they did not ask for is owed the reason in one place.
//
// It only REPORTS. Nothing decides on it, so a failure is logged and survived: refusing to
// start over an unreadable count would turn a reporting nicety into an outage. Its one
// constraint is what it reads - the ledger BEFORE anything re-opens a row, or its count is
// short by the rows already re-opened.

// ledgerInputs resolves the configuration a survey measures the rows against. It is a
// variable only so that a test can hold a survey still.
var ledgerInputs = engine.DecisionInputsPerPath

// surveyLedger surveys through the write handle and reports, before it returns. It is how
// `run` does it: nothing there is waiting but the scan, which has to come after.
func surveyLedger(ctx context.Context, cfg *config.Config, st store.Store, log *slog.Logger) {
	survey, err := decisionInputsReport(ctx, st, cfg)
	logLedgerAgainstConfig(log, surveyedLedger(cfg), survey, err)
}

func surveyedLedger(cfg *config.Config) string {
	return filepath.Join(effectiveStateDir(cfg), "jobs.db")
}

// ledgerSurvey is a survey running behind the listener.
type ledgerSurvey struct{ done chan struct{} }

// startLedgerSurvey is how `serve` does it, so that the listener does not wait for a read of
// every terminal row. The ORDER is settled before it returns: the view the survey reads is
// pinned here (store.PinLedger), so whatever writes to the ledger afterwards - the first scan,
// a submission, a webhook, a watch, a node lease taken back - cannot change what it counts, and
// waits for nothing. Call it before any of those is started.
//
// A view that cannot be pinned costs the listener the wait and never the order or the report:
// the survey is made the way `run` makes it, before this returns.
//
// Cancelling ctx stops the survey, and wait joins it. Do both before the store is closed.
func startLedgerSurvey(ctx context.Context, cfg *config.Config, st store.Store, log *slog.Logger) *ledgerSurvey {
	s := &ledgerSurvey{done: make(chan struct{})}
	pinned, err := store.PinLedger(surveyedLedger(cfg))
	if err != nil {
		defer close(s.done)
		log.Warn("the ledger could not be pinned for its survey, so the listener waits for the survey",
			"ledger", surveyedLedger(cfg),
			"tried", "a read transaction on a read-only handle of its own (store.PinLedger)",
			"next", "surveying through the engine's write handle before anything else starts",
			"err", err)
		surveyLedger(ctx, cfg, st, log)
		return s
	}
	go func() {
		defer close(s.done)
		defer func() { _ = pinned.Close() }()
		survey, err := decisionInputsReport(ctx, pinned, cfg)
		if err != nil && ctx.Err() != nil {
			// Cut off by the shutdown, which is not a ledger that could not be read.
			log.Info("the ledger survey was stopped by the shutdown, so it is not reported",
				"ledger", surveyedLedger(cfg))
			return
		}
		logLedgerAgainstConfig(log, surveyedLedger(cfg), survey, err)
	}()
	return s
}

// wait blocks until the survey has ended and let go of the ledger.
func (s *ledgerSurvey) wait() { <-s.done }
