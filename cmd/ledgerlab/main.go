// Command ledgerlab is an EXPERIMENT (find-ledger). Never pushed.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func path(i int) string {
	return fmt.Sprintf("/media/library/Series %05d (2011)/Season %02d/Series %05d (2011) - S%02dE%02d - An Episode Title [WEBDL-1080p][EAC3 5.1][h264]-GRP.mkv",
		i/40, (i/10)%4+1, i/40, (i/10)%4+1, i%10+1)
}

func seed(db *sql.DB, files, churn, live, sessions, leases int, health bool) {
	t0 := int64(1_700_000_000)
	tx, err := db.Begin()
	must(err)
	st, err := tx.Prepare(`INSERT INTO jobs
		(path, fingerprint, status, fail_count, worker, updated_at, reason, encoder, vmaf_mean, vmaf_min, vmaf_model, vmaf_pix_fmt, vmaf_chroma, vmaf_chroma_metric, vmaf_stream,
		 source_bytes, output_bytes, encode_ms, guard_attributes, guard_time_resolution, guard_residual_window, source_codec, decision_inputs, library_root, profile_digest, schema_version,
		 dropped_streams, source_width, source_height, output_width, output_height, deinterlaced, downscaled)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	must(err)
	ins := func(i int, p, fp string) {
		at := t0 + int64(i)*37
		src := int64(1_500_000_000) + int64(i)*1013
		switch {
		case i%100 < 45: // done
			_, err = st.Exec(p, fp, "done", 0, "w0", at, nil, "cpu", 95.1+float64(i%400)/100, 84.0+float64(i%900)/100, "version=vmaf_v0.6.1", "yuv420p10le", 38.5, "psnr_cb/psnr_cr min (dB)", "v:0",
				src, src/3, 3_600_000+i%100000, "size,mtime", "1s", "residual-window-local", "h264", "crf=22;encoder=cpu;preset=slow;target_codec=hevc", "/media/library", "75fd9eaeea871f0e", 28, "none", 1920, 1080, 1920, 1080, 0, 0)
		case i%100 < 90: // skipped
			_, err = st.Exec(p, fp, "skipped", 0, "w0", at, []string{"already-target-codec", "low-bitrate"}[i%2], nil, nil, nil, nil, nil, nil, nil, nil,
				src/3, nil, nil, nil, nil, nil, "hevc", "encoder=cpu;min_bitrate_kbps=2500;target_codec=hevc", "/media/library", "75fd9eaeea871f0e", 28, nil, 1920, 1080, nil, nil, nil, nil)
		case i%100 < 95: // hardlinked
			_, err = st.Exec(p, fp, "skipped", 0, nil, at, "hardlinked", nil, nil, nil, nil, nil, nil, nil, nil,
				nil, nil, nil, nil, nil, nil, nil, nil, "/media/library", "75fd9eaeea871f0e", 28, nil, nil, nil, nil, nil, nil, nil)
		default:
			_, err = st.Exec(p, fp, "failed", 3, "w0", at, "vmaf: pooled harmonic mean 93.1 is below min_vmaf 95", "cpu", 93.1, 60.0, "version=vmaf_v0.6.1", "yuv420p10le", 36.0, "psnr_cb/psnr_cr min (dB)", "v:0",
				src, src/3, 3_600_000, nil, nil, nil, "h264", "crf=22;encoder=cpu;min_vmaf=95;preset=slow;target_codec=hevc", "/media/library", "75fd9eaeea871f0e", 28, "none", 1920, 1080, 1920, 1080, 0, 0)
		}
		must(err)
	}
	for i := 0; i < churn; i++ { // older bytes at the same paths
		ins(i, path(i%files), fmt.Sprintf("%d:%d", 3_000_000_000+i, 1_600_000_000+i))
	}
	for i := 0; i < files; i++ {
		ins(i, path(i), fmt.Sprintf("%d:%d", 1_500_000_000+i, 1_650_000_000+i))
	}
	must(st.Close())
	for i := 0; i < live; i++ {
		p := path(i)
		_, err = tx.Exec(`INSERT INTO retained_originals (source_path, swapped_path, retained_path, source_bytes, swapped_fingerprint, retained_at, expires_at, schema_version) VALUES (?,?,?,?,?,?,?,28)`,
			p, p, strings.Replace(p, "/Series", "/.holdfast-undo/Series", 1)+".holdfast-undo", 1_500_000_000, fmt.Sprintf("%d:%d", 1_500_000_000+i, 1_650_000_000+i), time.Now().Unix(), time.Now().Unix()+86400*30)
		must(err)
	}
	if health {
		for sw := 1; sw <= 2; sw++ {
			var fin any
			if sw == 1 {
				fin = t0 + 100
			}
			_, err = tx.Exec(`INSERT INTO health_sweeps (id, started_at, finished_at, ok_count, corrupt_count, unreadable_count, schema_version) VALUES (?,?,?,?,0,0,28)`, sw, t0, fin, files)
			must(err)
			h, err := tx.Prepare(`INSERT INTO health_checks (sweep_id, path, size, mtime_ns, checked_at, result, reason, schema_version) VALUES (?,?,?,?,?,'ok','',28)`)
			must(err)
			for i := 0; i < files; i++ {
				_, err = h.Exec(sw, path(i), 1_500_000_000+i, int64(1_650_000_000+i)*1e9, t0+int64(i))
				must(err)
			}
			_ = h.Close()
		}
	}
	for i := 0; i < sessions; i++ {
		j := (i * 100) % files // a done one
		_, err = tx.Exec(`INSERT INTO playback_sessions (source, session_id, path, fingerprint, started_at, stopped_at, offset_ms, offset_derived, duration_ms, played_seconds, client, platform, player, decision, recorded_at, schema_version)
			VALUES ('tautulli',?,?,?,?,?,?,0,?,?,'client','Android','Shield','direct play',?,28)`, fmt.Sprint(i), path(j), fmt.Sprintf("%d:%d", 1_500_000_000+j, 1_650_000_000+j), t0+int64(i)*1000, t0+int64(i)*1000+3000, 2_900_000, 3_000_000, 2900, t0)
		must(err)
	}
	for i := 0; i < leases; i++ {
		_, err = tx.Exec(`INSERT INTO node_leases (id, path, job_key, node, epoch, state, expires_at, temp_path, reserved_bytes, args_digest, source_size, source_mtime_ns, upload_attempts, reason, granted_at, updated_at, ended_at, schema_version)
			VALUES (?,?,?,'node1',1,'accepted',?,?,1,'x',1,1,1,'',?,?,?,28)`, fmt.Sprintf("%032d", i), path(i), "k", t0, path(i)+".part", t0, t0, t0)
		must(err)
	}
	must(tx.Commit())
}

func cpu() time.Duration {
	var r syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &r)
	return time.Duration(r.Utime.Nano() + r.Stime.Nano())
}

var lastCPU time.Duration

func report(db *sql.DB, name string, wall time.Duration, explain bool) {
	c := cpu()
	defer func() { lastCPU = cpu() }()
	fmt.Printf("\n== %-28s wall %8.1f ms  cpu %8.1f ms\n", name, float64(wall.Microseconds())/1000, float64((c-lastCPU).Microseconds())/1000)
	st := store.LabStats()
	sort.SliceStable(st, func(i, j int) bool { return st[i].Dur > st[j].Dur })
	for _, s := range st {
		q := strings.Join(strings.Fields(s.SQL), " ")
		fmt.Printf("   n=%-6d total %8.1f ms  max %8.1f ms rows=%-7d %.170s\n", s.N, float64(s.Dur.Microseconds())/1000, float64(s.Max.Microseconds())/1000, s.Rows, q)
		if explain && (strings.HasPrefix(q, "SELECT") || strings.HasPrefix(q, "UPDATE") || strings.HasPrefix(q, "DELETE") || strings.HasPrefix(q, "INSERT")) {
			args := make([]any, len(s.Args))
			for i, a := range s.Args {
				args[i] = a.Value
			}
			rows, err := db.Query("EXPLAIN QUERY PLAN "+s.SQL, args...)
			if err != nil {
				fmt.Println("      explain:", err)
				continue
			}
			for rows.Next() {
				var a, b, c int
				var d string
				must(rows.Scan(&a, &b, &c, &d))
				fmt.Println("      -", d)
			}
			_ = rows.Close()
		}
	}
	store.LabReset()
}

func main() {
	ctx := context.Background()
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	dbp := fs.String("db", "", "")
	files := fs.Int("files", 200000, "")
	churn := fs.Int("churn", 90000, "")
	live := fs.Int("live", 1500, "")
	sessions := fs.Int("sessions", 20000, "")
	leases := fs.Int("leases", 90000, "")
	health := fs.Bool("health", true, "")
	explain := fs.Bool("explain", true, "")
	must(fs.Parse(os.Args[2:]))
	switch os.Args[1] {
	case "seed":
		st, err := store.Open(*dbp)
		must(err)
		t := time.Now()
		seed(st.LabDB(), *files, *churn, *live, *sessions, *leases, *health)
		fmt.Println("seeded in", time.Since(t))
		must(st.Close())
		fi, _ := os.Stat(*dbp)
		fmt.Println("size", fi.Size())
	case "reads":
		t := time.Now()
		st, err := store.OpenReadOnly(*dbp)
		must(err)
		raw := st.LabDB()
		fmt.Println("OpenReadOnly", time.Since(t))
		store.LabReset()
		do := func(name string, f func() error) {
			t := time.Now()
			err := f()
			d := time.Since(t)
			if err != nil {
				fmt.Println(name, "ERR", err)
			}
			report(raw, name, d, *explain)
		}
		active := []store.Status{store.Pending, store.Probing, store.Encoding, store.Verifying}
		term := []store.Status{store.Done, store.Skipped, store.Failed, store.WouldTranscode, store.Indeterminate, store.AppliedDespiteError}
		lastCPU = cpu()
		do("Summary", func() error { _, e := st.Summary(ctx); return e })
		do("Aggregates", func() error { st.Aggregates(ctx); return nil })
		do("CountRows active", func() error { return st.CountRows(ctx, active).Err })
		do("CountRows terminal", func() error { return st.CountRows(ctx, term).Err })
		do("List active 500", func() error { _, e := st.List(ctx, active, 500); return e })
		do("ListPage terminal 200", func() error { _, _, e := st.ListPage(ctx, term, nil, 200); return e })
		do("ListPage terminal deep", func() error {
			_, _, e := st.ListPage(ctx, term, &store.PagePosition{UpdatedAt: 1_700_000_000 + 100000*37, Path: path(100000), Fingerprint: "0"}, 200)
			return e
		})
		do("RootTotals", func() error { _, e := st.RootTotals(ctx); return e })
		do("HeldBySource", func() error { _, e := st.HeldBySource(ctx); return e })
		do("HeldByUndoWindow", func() error { _, e := st.HeldByUndoWindow(ctx); return e })
		do("ReclaimedTotal", func() error { _, e := st.ReclaimedTotal(ctx); return e })
		do("ListRetained", func() error { _, e := st.ListRetained(ctx); return e })
		do("SearchPath hit", func() error { _, _, e := st.SearchPath(ctx, nil, "Series 00100", 200); return e })
		do("SearchPath miss", func() error { _, _, e := st.SearchPath(ctx, nil, "no such film", 200); return e })
		do("ExcludedPaths", func() error { _, e := st.ExcludedPaths(ctx); return e })
		do("PathIsExcluded", func() error { _, e := st.PathIsExcluded(ctx, path(5)); return e })
		do("LiveRetentionsAt", func() error { _, e := st.LiveRetentionsAt(ctx, path(5)); return e })
		do("Get", func() error { _, _, _, e := st.Get(ctx, path(5), "x"); return e })
		do("ParkedIncidents", func() error { _, e := st.ParkedIncidents(ctx); return e })
		do("ExcludedReplacementPaths", func() error { _, e := st.ExcludedReplacementPaths(ctx); return e })
		do("LatestHealthSweep", func() error { _, _, e := st.LatestHealthSweep(ctx); return e })
		do("HealthCountsOf", func() error { _, e := st.HealthCountsOf(ctx, 2); return e })
		do("HealthProblems", func() error { _, e := st.HealthProblems(ctx, 1, 200); return e })
		do("PlaybackSwaps", func() error { _, e := st.PlaybackSwaps(ctx); return e })
		do("PlaybackEvidence", func() error { _, e := st.PlaybackEvidence(ctx); return e })
		do("RecentLeases", func() error { _, e := st.RecentLeases(ctx, 200); return e })
		do("CountLeases", func() error { return st.CountLeases(ctx).Err })
		do("LiveLeases", func() error { _, e := st.LiveLeases(ctx); return e })
		do("SizeRatios", func() error { st.SizeRatios(ctx); return nil })
		do("EachTerminal(export)", func() error { return st.EachTerminal(ctx, func(store.Job) error { return nil }) })
		must(st.Close())
	case "writes":
		st, err := store.Open(*dbp)
		must(err)
		raw := st.LabDB()
		store.LabReset()
		do := func(name string, f func() error) {
			t := time.Now()
			err := f()
			d := time.Since(t)
			if err != nil {
				fmt.Println(name, "ERR", err)
			}
			report(raw, name, d, *explain)
		}
		lastCPU = cpu()
		do("RecordSwaps first", func() error { a, b, e := st.RecordSwaps(ctx, time.Now().Unix()); fmt.Println("added", a, "superseded", b); return e })
		do("RecordSwaps again", func() error { a, b, e := st.RecordSwaps(ctx, time.Now().Unix()); fmt.Println("added", a, "superseded", b); return e })
		do("PlaybackSwaps", func() error { _, e := st.PlaybackSwaps(ctx); return e })
		do("PlaybackEvidence", func() error { _, e := st.PlaybackEvidence(ctx); return e })
		do("RecoverStale", func() error { _, e := st.RecoverStale(ctx); return e })
		do("Claim held", func() error {
			_, e := st.Claim(ctx, path(0), "1500000000:1650000000", "w0", 3, store.DecisionInputs{})
			return e
		})
		do("Claim new+Advance+Finish+Delete", func() error {
			for i := 0; i < 200; i++ {
				p := fmt.Sprintf("/media/library/new %d.mkv", i)
				if ok, e := st.Claim(ctx, p, "1:1", "w0", 3, store.DecisionInputs{}); e != nil || !ok {
					return fmt.Errorf("claim %v %v", ok, e)
				}
				if e := st.Advance(ctx, p, "1:1", store.Encoding); e != nil {
					return e
				}
				if e := st.Finish(ctx, p, "1:1", store.Done, &store.Outcome{Encoder: "cpu"}, 3); e != nil {
					return e
				}
				if e := st.Delete(ctx, p, "1:1"); e != nil {
					return e
				}
			}
			return nil
		})
		do("FinishHealthSweep 2", func() error { return st.FinishHealthSweep(ctx, 2, time.Now(), store.HealthUnread{}) })
		do("StartHealthSweep (drops sweep 1)", func() error { _, e := st.StartHealthSweep(ctx, time.Now()); return e })
		do("PruneLeases", func() error { n, e := st.PruneLeases(ctx, time.Now()); fmt.Println("pruned", n); return e })
		do("PruneTerminal 100k", func() error {
			p, e := st.PruneTerminal(ctx, 100000, 3, nil)
			fmt.Printf("%+v\n", p)
			return e
		})
		t := time.Now()
		must(st.Close())
		fmt.Println("Close", time.Since(t))
	case "busy-daemon":
		// What one worker does per file, N times, counting what the store refuses.
		st, err := store.Open(*dbp)
		must(err)
		n, errs := *files, map[string]int{}
		lostDone := 0
		note := func(what string, err error) bool {
			if err != nil {
				errs[what+": "+err.Error()]++
				return true
			}
			return false
		}
		t := time.Now()
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("/media/busy/%d.mkv", i)
			ok, err := st.Claim(ctx, p, "2:2", "w0", 3, store.DecisionInputs{})
			if note("claim source", err) || !ok {
				continue
			}
			note("advance", st.Advance(ctx, p, "2:2", store.Verifying))
			note("retain", st.Retain(ctx, store.Retained{SourcePath: p, SwappedPath: p, RetainedPath: p + ".undo", SourceBytes: 2, SwappedFingerprint: "1:2", RetainedAt: 1, ExpiresAt: 2}))
			_, err = st.Claim(ctx, p, "1:2", "w0", 3, store.DecisionInputs{})
			note("claim final", err)
			note("finish done", st.Finish(ctx, p, "1:2", store.Done, &store.Outcome{Encoder: "cpu"}, 3))
			note("delete old", st.Delete(ctx, p, "2:2"))
			if s, _, exists, err := st.Get(ctx, p, "1:2"); err != nil || !exists || s != store.Done {
				lostDone++
			}
		}
		fmt.Println("files", n, "in", time.Since(t), "done rows missing", lostDone)
		for k, v := range errs {
			fmt.Println("  ", v, k)
		}
	case "busy-cli":
		// `holdfast requeue --guard X` beside it: one UPDATE per row, in a loop.
		st, err := store.Open(*dbp)
		must(err)
		errs := map[string]int{}
		t := time.Now()
		n := 0
		for time.Since(t) < time.Duration(*live)*time.Second {
			p := fmt.Sprintf("/media/cli/%d.mkv", n%5000)
			if _, err := st.Reopen(ctx, p, "1:1", true); err != nil {
				errs[err.Error()]++
			}
			n++
		}
		fmt.Println("cli reopened", n)
		for k, v := range errs {
			fmt.Println("  ", v, k)
		}
	case "busy-seed":
		st, err := store.Open(*dbp)
		must(err)
		tx, err := st.LabDB().Begin()
		must(err)
		for i := 0; i < 5000; i++ {
			_, err := tx.Exec(`INSERT INTO jobs (path, fingerprint, status, fail_count, updated_at, reason) VALUES (?, '1:1', 'skipped', 0, 1, 'low-bitrate')`, fmt.Sprintf("/media/cli/%d.mkv", i))
			must(err)
		}
		must(tx.Commit())
		must(st.Close())
	case "tables":
		st, err := store.OpenReadOnly(*dbp)
		must(err)
		rows, err := st.LabDB().Query(`SELECT name, SUM(pgsize) FROM dbstat GROUP BY name ORDER BY 2 DESC`)
		if err != nil {
			fmt.Println(err)
			return
		}
		for rows.Next() {
			var n string
			var b int64
			must(rows.Scan(&n, &b))
			fmt.Printf("%-40s %8.1f MB\n", n, float64(b)/1e6)
		}
	}
}
