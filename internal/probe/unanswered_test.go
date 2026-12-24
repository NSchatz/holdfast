package probe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An ffprobe that gave no answer is told from an answer that could not be read, for each of the
// three questions a source is asked before its encode, with how it ended and the first line it wrote.
func TestUnanswered_IsToldFromAnAnswerThatCannotBeRead(t *testing.T) {
	const scalar, video, all = "*format=duration*", "*stream=index:stream_disposition=attached_pic*", "*" + StreamEntries + "*"
	ask := map[string]func(*VideoProps){
		scalar: func(*VideoProps) {},
		video:  func(vp *VideoProps) { vp.VideoStreams() },
		all:    func(vp *VideoProps) { vp.AllStreams() },
	}
	for _, tc := range []struct {
		name, does, said string // said is what Unanswered says, "" where ffprobe answered
		aboutTheFile     bool
	}{
		{"an answer nobody can read", "echo '?'; echo 'a remark' >&2", "", false},
		{"it refuses the file", "echo 'film.mkv: Invalid data' >&2; echo more >&2; exit 1", "ffprobe: exit status 1: film.mkv: Invalid data", true},
		{"it does not run", "echo 'cannot open a shared library' >&2; exit 127", "ffprobe: exit status 127: cannot open a shared library", false},
		{"it is killed", "kill -9 $$", "ffprobe: signal: killed", false},
		{"it says too much", "head -c 100000 /dev/zero | tr '\\0' x >&2; exit 1", "ffprobe: exit status 1: " + strings.Repeat("x", maxDiagnosticLine), true},
	} {
		for question, asked := range ask {
			t.Run(tc.name+" "+question, func(t *testing.T) {
				fake := filepath.Join(t.TempDir(), "ffprobe")
				script := "#!/bin/sh\ncase \"$*\" in\n" + question + ") " + tc.does + " ;;\n*) echo codec_name=h264 ;;\nesac\n"
				if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				props := (&Prober{FFprobe: fake}).VideoProps(context.Background(), "film.mkv")
				asked(props)
				failed := props.Unanswered()
				if tc.said == "" {
					if failed != nil {
						t.Fatalf("an answer counts as none: %v", failed)
					}
					return
				}
				if failed == nil || failed.Error() != tc.said || failed.AboutTheFile() != tc.aboutTheFile {
					t.Fatalf("Unanswered = %v, want %q, about the file: %v", failed, tc.said, tc.aboutTheFile)
				}
			})
		}
	}
	missing := (&Prober{FFprobe: filepath.Join(t.TempDir(), "gone")}).VideoProps(context.Background(), "film.mkv").Unanswered()
	if missing == nil || missing.AboutTheFile() || !strings.Contains(missing.Error(), "no such file") {
		t.Errorf("an ffprobe that is not there: %v", missing)
	}
}
