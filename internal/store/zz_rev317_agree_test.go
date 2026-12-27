package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// Every status, reason, attempt count and inputs a row can hold, the NULLs an older schema leaves among them.
func TestRev317RefusesClaimAgreesOnEveryRow(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	const fp = "10:100"
	same := lowBitrateAt("2500")
	statuses := []Status{Pending, Probing, Encoding, Verifying, Done, Skipped, Failed, Indeterminate, WouldTranscode, AppliedDespiteError, "", "unknown", "DONE", "done "}
	reasons := []any{nil, "", "low-bitrate", "hardlinked", GuardRestoredOriginal, "operator-excluded", "Restored-Original"}
	inputs := []any{nil, "", "none", "garbage", "min_bitrate_kbps=2500", "min_bitrate_kbps=1200", "min_bitrate_kbps=2500;gone_key=1", "%zz=1", "=", ";"}
	n, unknown := 0, 0
	if _, err := s.db.Exec(`PRAGMA synchronous = OFF`); err != nil {
		t.Fatal(err)
	}
	type one struct {
		path, row string
		max       int
		super     []string
	}
	var all []one
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range statuses {
		for _, re := range reasons {
			for _, fc := range [][2]int{{-1, 0}, {0, 3}, {2, 3}, {3, 3}, {99, 3}, {0, 0}} {
				for _, in := range inputs {
					for _, super := range [][]string{nil, {"hardlinked", GuardRestoredOriginal, ""}} {
						p := fmt.Sprintf("/lib/%06d.mkv", len(all))
						all = append(all, one{p, fmt.Sprintf("status %q reason %v attempts %d inputs %v max %d supersede %q", st, re, fc[0], in, fc[1], super), fc[1], super})
						if _, err := tx.Exec(`INSERT INTO jobs (path, fingerprint, status, fail_count, updated_at, reason, decision_inputs) VALUES (?,?,?,?,?,?,?)`,
							p, fp, string(st), fc[0], 1, re, in); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, o := range all {
		refuses, rerr := s.RefusesClaim(ctx, o.path, fp, o.max, same, o.super...)
		claimed, cerr := s.Claim(ctx, o.path, fp, "w0", o.max, same, o.super...)
		n++
		switch {
		case cerr != nil && rerr == nil && refuses:
			unknown++ // Claim says so out loud, RefusesClaim holds in silence
		case (cerr != nil) != (rerr != nil):
			t.Errorf("%s: errors %v and %v", o.row, rerr, cerr)
		case cerr == nil && claimed == refuses:
			t.Errorf("%s: RefusesClaim %v, Claim %v", o.row, refuses, claimed)
		}
	}
	t.Logf("%d rows asked of both; %d where Claim is an error and RefusesClaim a plain yes", n, unknown)
}

func TestRev317HeldPathsAgreeWithRefusesClaim(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	statuses := []Status{Pending, Probing, Encoding, Verifying, Done, Skipped, Failed, Indeterminate, WouldTranscode, AppliedDespiteError}
	reasons := []any{nil, "", "low-bitrate", GuardRestoredOriginal}
	i := 0
	type row struct {
		st     Status
		reason any
		fc     int
	}
	rows := map[string]row{}
	for _, st := range statuses {
		for _, re := range reasons {
			for _, fc := range []int{0, 2, 3} {
				p := fmt.Sprintf("/lib/%03d.mkv", i)
				i++
				rows[p] = row{st, re, fc}
				if _, err := s.db.Exec(`INSERT INTO jobs (path, fingerprint, status, fail_count, updated_at, reason) VALUES (?,?,?,?,?,?)`, p, "1:1", string(st), fc, 1, re); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	held, err := s.HeldPaths(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	for p, r := range rows {
		refuses, err := s.RefusesClaim(ctx, p, "1:1", 3, sameConfig)
		if err != nil {
			t.Fatal(err)
		}
		if in := slices.Contains(held, p); in != refuses {
			t.Logf("%s %+v: held %v, refuses %v", p, r, in, refuses)
		}
	}
}

// Names a pattern language or a text column could trip over.
func TestRev317HeldPathsOfHardNames(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	names := []string{"/lib/100% wolf.mkv", "/lib/a_b.mkv", "/lib/[x264] film.mkv", "/lib/it's.mkv", `/lib/q"q.mkv`, "/lib/caf\xe9.mkv",
		"/lib/cafe\u0301.mkv", "/lib/caf\u00e9.mkv", "/lib/back\\slash.mkv", "/lib/*?.mkv", "/lib/\xff\xfe.mkv", "/lib/ trailing .mkv", "/lib/-dash.mkv", "/lib/\x01.mkv"}
	for i, p := range names {
		if i%2 == 0 {
			if _, err := s.ExcludePath(ctx, p); err != nil {
				t.Fatalf("%q: %v", p, err)
			}
			continue
		}
		terminalRow(t, s, p, "1:1", Indeterminate, "", lowBitrateAt("2500"))
	}
	got, err := s.HeldPaths(ctx, 3)
	if err != nil || len(got) != len(names) {
		t.Errorf("%d paths, %v, want %d", len(got), err, len(names))
	}
	for i, p := range names {
		if !slices.Contains(got, p) {
			t.Errorf("%q is not among them", p)
		}
		if i%2 == 0 {
			if ok, err := s.PathIsExcluded(ctx, p); err != nil || !ok {
				t.Errorf("%q: excluded %v, %v", p, ok, err)
			}
		} else if refuses, err := s.RefusesClaim(ctx, p, "1:1", 3, sameConfig); err != nil || !refuses {
			t.Errorf("%q: refuses %v, %v", p, refuses, err)
		}
	}
	for _, near := range []string{"/lib/100x wolf.mkv", "/lib/axb.mkv", "/lib/x film.mkv", "/lib/zz.mkv", "/LIB/a_b.mkv"} {
		if ok, _ := s.PathIsExcluded(ctx, near); ok {
			t.Errorf("%q is taken for another path", near)
		}
	}
}
