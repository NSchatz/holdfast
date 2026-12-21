package metrics

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/NSchatz/holdfast/internal/store"
)

// Retention past the undo window (docs/undo.md#retain-until-played), read from the ledger at
// scrape time. The series are absent unless SetUndoRetention was called, which `serve` does only
// when undo_retain_until_played is written: a configuration that holds nothing past its window
// publishes nothing about it. The held originals are already inside
// holdfast_bytes_held_by_undo_window; these say how much of that figure is there only because
// the retention kept it past its window.

// RetainedReader is the part of the ledger the retention series are read from.
type RetainedReader interface {
	ListRetained(ctx context.Context) ([]store.Retained, error)
}

// SetUndoRetention turns the retention series on, read through reads. `serve` passes the
// REPORTING door, as it does for the playback series.
func (m *Metrics) SetUndoRetention(reads RetainedReader) {
	m.undoRetain.reads.Store(&reads)
}

// undoRetainCollector reports the originals held past their undo window and their bytes.
type undoRetainCollector struct {
	log          *slog.Logger
	reads        atomic.Pointer[RetainedReader]
	now          func() time.Time
	count, bytes *prometheus.Desc
}

func newUndoRetainCollector(log *slog.Logger) *undoRetainCollector {
	return &undoRetainCollector{
		log: log,
		now: time.Now,
		count: prometheus.NewDesc("holdfast_undo_originals_held_past_window",
			"Retained originals whose undo window has closed and that are still held, until a playback passes undo_retain_until_played, undo_retain_ceiling_hours passes or the free-space floor releases them. Absent unless undo_retain_until_played is set.", nil, nil),
		bytes: prometheus.NewDesc("holdfast_bytes_held_past_undo_window",
			"Bytes of the originals counted by holdfast_undo_originals_held_past_window: the part of holdfast_bytes_held_by_undo_window that is held only because the retention kept it past its window. Absent unless undo_retain_until_played is set.", nil, nil),
	}
}

func (c *undoRetainCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.count
	ch <- c.bytes
}

func (c *undoRetainCollector) Collect(ch chan<- prometheus.Metric) {
	reads := c.reads.Load()
	if reads == nil {
		return
	}
	rows, err := (*reads).ListRetained(context.Background())
	if err != nil {
		c.log.Warn("the job store could not be read for the undo retention gauges, so they are omitted from this scrape; every other series is unaffected and the next scrape reads again",
			"dependency", "job store", "read", "ListRetained", "err", err)
		return
	}
	n, b := store.HeldPastWindow(rows, c.now().Unix())
	ch <- prometheus.MustNewConstMetric(c.count, prometheus.GaugeValue, float64(n))
	ch <- prometheus.MustNewConstMetric(c.bytes, prometheus.GaugeValue, float64(b))
}
