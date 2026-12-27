package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// trackFixture writes a short real clip whose audio and subtitle tracks carry the given tags. A
// track is "audio:ger", "subtitle:ger" or "commentary:eng", an audio track the container marks.
func trackFixture(t *testing.T, path, codec string, tracks ...string) {
	t.Helper()
	srt := filepath.Join(t.TempDir(), "s.srt")
	writeCensusFile(t, srt, "1\n00:00:00,000 --> 00:00:01,000\nHello\n\n")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=duration=1:size=256x144:rate=5",
		"-f", "lavfi", "-i", "sine=duration=1", "-f", "srt", "-i", srt, "-map", "0:v"}
	input := map[string]string{"audio": "1:a", "commentary": "1:a", "subtitle": "2:s"}
	for i, track := range tracks {
		kind, lang, _ := strings.Cut(track, ":")
		args = append(args, "-map", input[kind], fmt.Sprintf("-metadata:s:%d", i+1), "language="+lang)
		if kind == "commentary" {
			args = append(args, fmt.Sprintf("-disposition:%d", i+1), "comment")
		}
	}
	args = append(args, "-c:v", codec, "-preset", "ultrafast", "-c:a", "aac", "-c:s", "srt", "--", path)
	if out, err := exec.Command(envOr("HOLDFAST_FFMPEG", "ffmpeg"), args...).CombinedOutput(); err != nil {
		t.Fatalf("build fixture %s: %v\n%s", path, err, out)
	}
}

// TestPlan_CountsTheTracksASelectionLeavesOut: before a run removes a track for good, the plan
// says how many go, by type and language, of the files that run would transcode. The two codes
// of a language are counted together, and where every track is kept nothing is said.
func TestPlan_CountsTheTracksASelectionLeavesOut(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "media")
	trackFixture(t, filepath.Join(lib, "a.mkv"), "libx264", "audio:eng", "audio:ger", "commentary:eng", "subtitle:ger", "subtitle:eng")
	trackFixture(t, filepath.Join(lib, "b.mkv"), "libx264", "audio:en", "audio:deu", "audio:deu", "audio:fre", "audio:und")
	// Already HEVC, so a guard skips it and nothing of it is removed.
	trackFixture(t, filepath.Join(lib, "c.mkv"), "libx265", "audio:eng", "audio:ger")
	substitute(t, fixedType("ext4"))
	config := func(name, extra string) string {
		path := filepath.Join(dir, name)
		writeCensusFile(t, path, "library_roots:\n  - "+lib+"\nstate_dir: "+filepath.Join(dir, "state")+
			"\nmin_bitrate_kbps: 0\nvmaf_enable: false\n"+extra)
		return path
	}

	selects := config("selects.yaml", "audio_languages: [eng]\nsubtitle_languages: [eng]\nkeep_commentary: false\n")
	p := planJSON(t, selects)
	if len(p.Profiles) != 1 || p.Total.Eligible.Files != 2 {
		t.Fatalf("%d profile(s), %d eligible file(s), want 1 and 2", len(p.Profiles), p.Total.Eligible.Files)
	}
	for name, g := range map[string]*planGroup{"the profile": p.Profiles[0], "the total": p.Total} {
		var got []string
		for _, d := range g.DroppedTracks {
			got = append(got, fmt.Sprintf("%s %s %v %d", d.Type, strings.Join(d.Tags, "/"), d.Commentary, d.Tracks))
		}
		if want := "audio deu/ger false 3, audio eng true 1, audio fre false 1, subtitle ger false 1"; strings.Join(got, ", ") != want {
			t.Errorf("%s counts\n  %s\nwant\n  %s", name, strings.Join(got, ", "), want)
		}
	}
	report := planReport(t, selects)
	for _, line := range []string{"audio    deu/ger 3, eng commentary 1, fre 1\n", "subtitle ger 1\n"} {
		if n := strings.Count(report, line); n != 2 {
			t.Errorf("the report has %q %d time(s), want it for the profile and for the total:\n%s", line, n, report)
		}
	}

	keeps := config("keeps.yaml", "audio_languages: [eng, deu, fre]\nsubtitle_languages: [eng, deu]\n")
	if d := planJSON(t, keeps).Total.DroppedTracks; d == nil || len(d) != 0 {
		t.Errorf("with every language listed the plan counts %+v, want an empty list", d)
	}
	if report := planReport(t, keeps); strings.Contains(report, "leaves out") {
		t.Errorf("the report speaks of dropped tracks where none is:\n%s", report)
	}
}
