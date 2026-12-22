package store

import (
	"context"
	"testing"
	"time"
)

func TestZZPlan(t *testing.T) {
	s := openTest(t)
	bulkTerminalRows(t, s, 100000, sameConfig)
	if _, err := s.db.Exec(`UPDATE jobs SET library_root='/lib', source_codec='h264', source_width=1920, source_height=1080, source_bytes=3000000000, output_bytes=1100000000, encode_ms=600000, vmaf_mean=95.5, vmaf_min=90.5, vmaf_model='version=vmaf_v0.6.1', encoder='cpu'`); err != nil {
		t.Fatal(err)
	}
	where, args := surveyedRows(true)
	show := func(name string) {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT path, decision_inputs, source_height FROM jobs WHERE `+where, args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var a, b, c int
			var d string
			_ = rows.Scan(&a, &b, &c, &d)
			t.Logf("%s plan: %s", name, d)
		}
		_ = rows.Close()
		for range 5 {
			at := time.Now()
			if _, err := s.SurveyDecisionInputs(context.Background(), everyPath(sameConfig)); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s survey: %v", name, time.Since(at))
		}
	}
	var v string
	_ = s.db.QueryRow(`SELECT sqlite_version()`).Scan(&v)
	t.Log("sqlite", v)
	show("v28")
	at := time.Now()
	if _, err := s.db.Exec(`CREATE INDEX zz ON jobs(status, reason, path, decision_inputs, source_height)`); err != nil {
		t.Fatal(err)
	}
	t.Logf("index build: %v", time.Since(at))
	show("covering")
}
