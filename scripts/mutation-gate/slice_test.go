package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/scripts/mutation"
)

func sliceCfg() mutation.Config {
	var c mutation.Config
	c.Unleash.Threshold.Efficacy = 70
	c.Unleash.ExcludeFiles = []string{"^internal/engine/"}
	c.Slices = []mutation.Slice{{Package: "internal/engine", Files: []string{"verify.go", "swap.go"}, Tests: []string{"TestA"}}}
	return c
}

func TestSliceReports_EachSliceIsScoredFromItsOwnFilesOnly(t *testing.T) {
	files := []mutation.FileReport{
		{FileName: "internal/engine/verify.go", Killed: 6, Lived: 1, NotCovered: 3, NotViable: 1, TimedOut: 2},
		{FileName: "internal/engine/swap.go", Killed: 1, Lived: 2},
		{FileName: "internal/engine/encode.go", Killed: 100},
		{FileName: "internal/node/hub.go", Lived: 100},
	}
	got := sliceReports(sliceCfg(), files, 70)
	if len(got) != 1 {
		t.Fatalf("got %d slice reports, want 1", len(got))
	}
	sr := got[0]
	if sr.Package != "internal/engine" || sr.Killed != 7 || sr.Lived != 3 || sr.NotCovered != 3 || sr.NotViable != 1 || sr.TimedOut != 2 {
		t.Fatalf("slice counts = %+v, want only verify.go and swap.go summed", sr)
	}
	if sr.Score == nil || *sr.Score != 70 || sr.Verdict != mutation.VerdictPass {
		t.Errorf("7 killed of 10 run against a floor of 70: score %v verdict %q, want 70 and a pass (the floor is a floor)", sr.Score, sr.Verdict)
	}

	below := sliceReports(sliceCfg(), files, 70.5)
	if below[0].Verdict != mutation.VerdictBelowFloor {
		t.Errorf("70%% against a floor of 70.5%%: verdict %q, want %q", below[0].Verdict, mutation.VerdictBelowFloor)
	}

	none := sliceReports(sliceCfg(), files[2:], 70)
	if none[0].Score != nil || none[0].Verdict != mutation.VerdictNoMutants {
		t.Errorf("a slice that ran no mutant: score %v verdict %q, want null and %q", none[0].Score, none[0].Verdict, mutation.VerdictNoMutants)
	}
}

func TestGradeReport_ASliceBelowTheFloorRedsADomainAboveIt(t *testing.T) {
	var rr runnerReport
	rr.MutantsKilled, rr.MutantsLived = 95, 5
	add := func(name string, killed, lived int) {
		f := struct {
			FileName  string `json:"file_name"`
			Mutations []struct {
				Line   int    `json:"line"`
				Column int    `json:"column"`
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"mutations"`
		}{FileName: name}
		for i := 0; i < killed+lived; i++ {
			st := "KILLED"
			if i >= killed {
				st = "LIVED"
			}
			f.Mutations = append(f.Mutations, struct {
				Line   int    `json:"line"`
				Column int    `json:"column"`
				Type   string `json:"type"`
				Status string `json:"status"`
			}{Line: i + 1, Column: 1, Type: "CONDITIONALS_BOUNDARY", Status: st})
		}
		rr.Files = append(rr.Files, f)
	}
	add("internal/schedule/window.go", 90, 0)
	add("internal/engine/verify.go", 5, 5)

	out := filepath.Join(t.TempDir(), "report.json")
	var stdout, stderr strings.Builder
	code := gradeReport(sliceCfg(), rr, gradeInput{mode: mutation.ModeFull, outPath: out}, &stdout, &stderr)
	if code != exitBelowFloor {
		t.Fatalf("exit %d, want %d: the domain scores 95%% but its engine slice 50%%\nstdout: %s\nstderr: %s", code, exitBelowFloor, stdout.String(), stderr.String())
	}
	for _, want := range []string{"internal/engine SLICE", "50.00%", "70.00%"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, stderr.String())
		}
	}
	if !strings.Contains(stdout.String(), "slice internal/engine: score 50.00% - killed 5, lived 5") {
		t.Errorf("the summary does not carry the slice's own figure:\n%s", stdout.String())
	}
	rep, err := mutation.ReadReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdict != mutation.VerdictBelowFloor || len(rep.Slices) != 1 || rep.Slices[0].Verdict != mutation.VerdictBelowFloor {
		t.Errorf("report verdict %q slices %+v, want both below the floor", rep.Verdict, rep.Slices)
	}
	if strings.Join(rep.Domain.SliceFiles, " ") != "internal/engine/verify.go internal/engine/swap.go" {
		t.Errorf("report slice files = %v", rep.Domain.SliceFiles)
	}

	// The same slice at the floor passes.
	rr.Files = rr.Files[:1]
	rr.MutantsKilled, rr.MutantsLived = 97, 3
	add("internal/engine/verify.go", 7, 3)
	stdout.Reset()
	stderr.Reset()
	if code := gradeReport(sliceCfg(), rr, gradeInput{mode: mutation.ModeFull, outPath: out}, &stdout, &stderr); code != exitOK {
		t.Fatalf("a slice exactly at the floor: exit %d, want 0\n%s", code, stderr.String())
	}
}

func TestInSlice_OnlyTheSlicesOwnFiles(t *testing.T) {
	cfg := sliceCfg()
	for path, want := range map[string]bool{
		"internal/engine/verify.go":      true,
		"internal/engine/encode.go":      false,
		"internal/engine/sub/verify.go":  false,
		"internal/node/verify.go":        false,
		"internal/engine/verify_test.go": false,
	} {
		if got := inSlice(cfg, path); got != want {
			t.Errorf("inSlice(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestOtherFiles_KeepsTheSliceAndDropsTheRestOfThePackage(t *testing.T) {
	root := t.TempDir()
	pkg := filepath.Join(root, "internal", "engine")
	if err := os.MkdirAll(filepath.Join(pkg, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"verify.go", "swap.go", "encode.go", "verify_test.go", "notes.txt", "sub/x.go"} {
		if err := os.WriteFile(filepath.Join(pkg, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := otherFiles(root, "internal/engine", sliceCfg().SliceFiles())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "encode.go" {
		t.Errorf("otherFiles = %v, want only encode.go (tests, non-Go files and subdirectories are not the runner's to mutate here)", got)
	}
}
