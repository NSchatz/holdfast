package store

import (
	"context"
	"testing"
	"time"
)

func TestZZPlan(t *testing.T) {}

func BenchmarkZZRootTotals(b *testing.B) {
	st := seedLedger(b, 100_000)
	ctx := context.Background()
	if _, err := st.db.Exec(`UPDATE jobs SET library_root='/lib/'||(rowid%3), status=CASE WHEN rowid%20 IN (6,7) THEN 'would-transcode' ELSE status END, source_bytes=COALESCE(source_bytes,1000)`); err != nil {
		b.Fatal(err)
	}
	size := func() (n int64) {
		_ = st.db.QueryRow(`SELECT page_count*page_size FROM pragma_page_count, pragma_page_size`).Scan(&n)
		return
	}
	plan := func() {
		rows, err := st.db.Query(`EXPLAIN QUERY PLAN SELECT COALESCE(library_root, '') AS root,
			COUNT(CASE WHEN status = ?1 AND source_bytes IS NOT NULL THEN 1 END),
			COALESCE(SUM(CASE WHEN status = ?2 AND source_bytes IS NOT NULL AND output_bytes IS NOT NULL THEN source_bytes - output_bytes END), 0)
		 FROM jobs WHERE status IN (?1, ?2) GROUP BY root ORDER BY root`, "would-transcode", "done")
		if err != nil {
			b.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var a, c, d int
			var s string
			_ = rows.Scan(&a, &c, &d, &s)
			b.Log(s)
		}
	}
	run := func(name string) {
		plan()
		b.Logf("%s size %d", name, size())
		b.Run(name, func(b *testing.B) {
			for range b.N {
				if _, err := st.RootTotals(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	run("without")
	start := time.Now()
	if _, err := st.db.Exec(`CREATE INDEX idx_zz ON jobs(status, library_root, source_bytes, output_bytes)`); err != nil {
		b.Fatal(err)
	}
	b.Logf("build %s", time.Since(start))
	run("with")
	b.Run("aggregates", func(b *testing.B) {
		for range b.N {
			st.Aggregates(ctx)
		}
	})
}
