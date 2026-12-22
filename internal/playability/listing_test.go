package playability

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
)

// ONE LISTING FOR TWO READERS (docs/design/swap.md#one-listing). The timing check and this
// package read one ffprobe run (probe.Prober.VideoTimestampsShared with a Listing beside it);
// these cases hold what each reads of it to what each read of a run of its own.

// parseStream reads a whole listing as a Listing whose ffprobe exited 0.
func parseStream(out string) (*Stream, error) {
	var l Listing
	_, _ = l.Write([]byte(out))
	return l.Stream(context.Background(), nil)
}

// parseStreamWhole is the reader Listing replaced, kept as the oracle: the listing collected as
// one string and split into lines.
func parseStreamWhole(out string) (*Stream, error) {
	s := &Stream{}
	streams := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		section, rest, _ := strings.Cut(line, "|")
		fields := map[string]string{}
		for _, f := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(f, "="); ok {
				fields[k] = v
			}
		}
		switch section {
		case "packet":
			p, err := parsePacket(fields)
			if err != nil {
				return nil, fmt.Errorf("packet %d: %w", len(s.Packets)+1, err)
			}
			s.Packets = append(s.Packets, p)
		case "stream":
			streams++
			tb, ok := parseRational(fields["time_base"])
			if !ok {
				return nil, fmt.Errorf("time base %q does not read", fields["time_base"])
			}
			s.TimeBase = tb
		}
	}
	if streams != 1 {
		return nil, fmt.Errorf("%d video streams listed, want 1", streams)
	}
	return s, nil
}

// readStreamAlone is ReadStream as it was: its own ffprobe over its own two packet fields, the
// output collected whole and read by parseStreamWhole.
func readStreamAlone(ctx context.Context, c Checker, file string) (*Stream, error) {
	cmd, out, errs := command(ctx, c.FFprobe, "-v", "error", "-select_streams", "V:0",
		"-show_entries", "stream=time_base:packet=pts,flags", "-of", "compact=p=1:nk=0", "file:"+file)
	runErr := cmd.Run()
	stderr := ""
	if runErr != nil {
		stderr = errs.String()
	}
	reason, unrun := verdict(ctx, "the packet listing", runErr, stderr)
	if unrun != nil {
		return nil, unrun
	}
	if reason != "" {
		return nil, &Failure{Check: "stream", Reason: "ffprobe could not list the video stream's packets: " + reason}
	}
	s, err := parseStreamWhole(out.String())
	if err != nil {
		return nil, &Unrun{What: "the packet listing", Err: err}
	}
	if len(s.Packets) == 0 {
		return nil, &Failure{Check: "stream", Reason: "the file carries no video packet a player could start at"}
	}
	return s, nil
}

// readShared is both readers over one ffprobe, as the engine runs them.
func readShared(ctx context.Context, ffprobe, file string) (probe.Timestamps, error, *Stream, error) {
	var l Listing
	ts, ran, tsErr := probe.New("", ffprobe).VideoTimestampsShared(ctx, file, &l, l.Messages())
	s, err := l.Stream(ctx, ran)
	return ts, tsErr, s, err
}

// same reports whether two errors read the same and are the same kind of answer.
func same(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Error() == b.Error() && IsFailure(a) == IsFailure(b) &&
		errors.Is(a, probe.ErrTimestampsUnanswered) == errors.Is(b, probe.ErrTimestampsUnanswered)
}

// TestListing_ReadsAsTheWholeReaderDid: over listings good and bad, handed over in pieces of
// every size, Listing answers what the reader over the collected text answered, error for error.
func TestListing_ReadsAsTheWholeReaderDid(t *testing.T) {
	for _, in := range []string{
		"packet|pts=0|dts=-83|flags=K__\npacket|pts=N/A|dts=N/A|flags=___|side_datum/x:side_data_type=y\nstream|time_base=1/1000\n",
		"packet|pts=0|flags=K__\n\nstream|time_base=1/1000|side_datum/a=b",
		"packet|pts=133500|dts=126000|flags=KD_|\r\nprogram|stream|time_base=1/90000\nstream|time_base=1/90000\r\n",
		"stream_group|stream|time_base=1/16000\nstream|time_base=1/16000\npacket|pts=0|flags=__K\n",
		"packet|pts=0|pts=7|flags=K__|flags=___\nframe|pts=x\nstream|time_base=1/1000\n",
		"packet|pts=1|dts=x|flags=K__\nstream|time_base=1/1000\n",
		"packet|pts=1|flags=K__\npacket|pts=x|flags=K__\npacket|flags=\nstream|time_base=1/0\n",
		"packet|pts=1|flags=\nstream|time_base=1/1000\n",
		"packet|pts=1\nstream|time_base=1/1000\n",
		"packet|pts=" + strings.Repeat("1", 70000) + "|flags=K__\nstream|time_base=1/1000\n",
		"stream|time_base=1/0\npacket|pts=0|flags=K__\n",
		"stream|time_base=1/1000\nstream|time_base=1/1000\npacket|pts=0|flags=K__\n",
		"packet|pts=0|flags=K__\n",
		"packet|pts=0|flags=K__\nstream|time_ba",
		"",
	} {
		want, wantErr := parseStreamWhole(in)
		if wantErr != nil {
			wantErr = &Unrun{What: "the packet listing", Err: wantErr}
		}
		for _, size := range []int{1, 2, 3, 7, 64, len(in) + 1} {
			var l Listing
			for rest := in; rest != ""; {
				n := min(size, len(rest))
				if m, err := l.Write([]byte(rest[:n])); m != n || err != nil {
					t.Fatalf("Write = %d, %v", m, err)
				}
				rest = rest[n:]
			}
			got, err := l.Stream(context.Background(), nil)
			if !reflect.DeepEqual(got, want) || !same(err, wantErr) {
				t.Errorf("%.80q in pieces of %d = %+v, %v; want %+v, %v", in, size, got, err, want, wantErr)
			}
		}
	}
}

// TestListing_AFailedRunIsNeverAStream: whatever was listed - here a listing complete to its
// last line - a run that did not end at its own exit 0 is an error, classified by how it ended.
func TestListing_AFailedRunIsNeverAStream(t *testing.T) {
	exit1 := exec.Command("sh", "-c", "exit 1").Run()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name, printed string
		ctx           context.Context
		ran           error
		failure       bool
		want          string
	}{
		{"it exited 1 naming an error", "file:/x.mkv: Invalid data\n", context.Background(), exit1, true,
			"playability stream: ffprobe could not list the video stream's packets: file:/x.mkv: Invalid data"},
		{"it exited 1 and said nothing", "", context.Background(), exit1, false,
			"playability: the packet listing could not be run: it exited with status 1 and printed no error"},
		{"its output could not be read to the end", "", context.Background(), os.ErrClosed, false, "the packet listing could not be run"},
		{"the run was cancelled", "", cancelled, nil, false, "the packet listing could not be run: context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var l Listing
			_, _ = l.Write([]byte("packet|pts=0|flags=K__\nstream|time_base=1/1000\n"))
			_, _ = l.Messages().Write([]byte(tc.printed))
			s, err := l.Stream(tc.ctx, tc.ran)
			if s != nil || err == nil || IsFailure(err) != tc.failure || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Stream = %+v, %v; want failure=%v naming %q", s, err, tc.failure, tc.want)
			}
		})
	}
}

// TestSharedListing_EachReaderReadsWhatItReadAlone runs every fixture of this package through
// one shared ffprobe and through the two it replaced: the same packets, the same time base, for
// both readers. The checks' verdicts are functions of what is read here.
func TestSharedListing_EachReaderReadsWhatItReadAlone(t *testing.T) {
	c := tools(t)
	ctx := context.Background()
	for _, name := range []string{openGOP, closedGOP, openMP4, openTS, closedMP4, h264, h264AVI, h264WMV, av1, noBFrames,
		crafted, craftedMK, vfrMKV, vfrMP4, vfrTS, hdr10, dv81, mislabelMKV, mislabelMP4, mislabelTS, leading} {
		t.Run(name, func(t *testing.T) {
			file := fixture(t, name)
			wantS, err := readStreamAlone(ctx, c, file)
			if err != nil {
				t.Fatal(err)
			}
			wantTS, err := probe.New("", c.FFprobe).VideoTimestamps(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			ts, tsErr, s, sErr := readShared(ctx, c.FFprobe, file)
			if tsErr != nil || !reflect.DeepEqual(ts, wantTS) {
				t.Errorf("the timing check's reading differs from its own listing's (%v)", tsErr)
			}
			if sErr != nil || !reflect.DeepEqual(s, wantS) {
				t.Errorf("playability's reading differs from its own listing's (%v)", sErr)
			}
			if got, err := c.ReadStream(ctx, file); err != nil || !reflect.DeepEqual(got, wantS) {
				t.Errorf("ReadStream differs from the reader it replaced (%v)", err)
			}
		})
	}
}

// TestSharedListing_EachReaderRefusesAsItDidAlone: a listing that is missing, broken, cut short
// or empty is refused by both readers, each in the words and the class of its own run, and
// neither is handed a stream.
func TestSharedListing_EachReaderRefusesAsItDidAlone(t *testing.T) {
	c := tools(t)
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	junk := write("junk.mkv", strings.Repeat("not a video ", 100), 0o644)
	audio := filepath.Join(dir, "audio.mka")
	if err := run(c.FFmpeg, "-f", "lavfi", "-i", "sine=duration=1", "-c:a", "flac", audio); err != nil {
		t.Fatal(err)
	}
	whole := "packet|pts=0|dts=0|flags=K__\\npacket|pts=1|dts=1|flags=___\\nstream|time_base=1/1000\\n"
	good := fixture(t, closedGOP)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name          string
		ctx           context.Context
		ffprobe, file string
	}{
		{"a file that is not media", nil, c.FFprobe, junk},
		{"a file that is not there", nil, c.FFprobe, filepath.Join(dir, "missing.mkv")},
		{"a file with no video stream", nil, c.FFprobe, audio},
		{"an ffprobe that does not start", nil, filepath.Join(dir, "no-such-ffprobe"), good},
		{"a whole listing, then an error and exit 1", nil,
			write("fails", "#!/bin/sh\nprintf '"+whole+"'\necho 'read error' >&2\nexit 1\n", 0o755), good},
		{"a whole listing, then a silent exit 1", nil, write("silent", "#!/bin/sh\nprintf '"+whole+"'\nexit 1\n", 0o755), good},
		{"a listing cut short by a kill", nil,
			write("killed", "#!/bin/sh\nprintf 'packet|pts=0|dts=0|flags=K__\\npacket|pts=1'\nkill -KILL $$\n", 0o755), good},
		{"a listing with no packet", nil, write("empty", "#!/bin/sh\necho 'stream|time_base=1/1000'\n", 0o755), good},
		{"no output at all", nil, write("mute", "#!/bin/sh\nexit 0\n", 0o755), good},
		{"a cancelled run", cancelled, c.FFprobe, good},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			_, wantTS := probe.New("", tc.ffprobe).VideoTimestamps(ctx, tc.file)
			_, wantS := readStreamAlone(ctx, Checker{FFprobe: tc.ffprobe}, tc.file)
			if wantTS == nil || wantS == nil {
				t.Fatalf("the case is not refused alone: %v, %v", wantTS, wantS)
			}
			ts, tsErr, s, sErr := readShared(ctx, tc.ffprobe, tc.file)
			if !same(tsErr, wantTS) || len(ts.Packets) != 0 {
				t.Errorf("the timing check's reading = %+v, %v; alone %v", ts, tsErr, wantTS)
			}
			if !same(sErr, wantS) || s != nil {
				t.Errorf("playability's reading = %+v, %v; alone %v", s, sErr, wantS)
			}
		})
	}
}

// TestSharedListing_ALineOnlyTheTimingReaderRefuses: a line the timing check does not know is a
// refusal of its own, and the rest of the listing still reaches playability's reader, which
// ignores the line as it always has: every packet after it, past what a pipe holds.
func TestSharedListing_ALineOnlyTheTimingReaderRefuses(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "ffprobe")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho 'chapter|id=1'\necho 'stream|time_base=1/1000'\n"+
		"seq 0 19999 | sed 's/.*/packet|pts=&|dts=&|flags=K__/'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ts, tsErr, s, sErr := readShared(context.Background(), fake, "/any")
	if tsErr == nil || errors.Is(tsErr, probe.ErrTimestampsUnanswered) || len(ts.Packets) != 0 ||
		!strings.Contains(tsErr.Error(), "a line this reader does not know") {
		t.Errorf("the timing check's reading = %d packets, %v; want the unknown line refused", len(ts.Packets), tsErr)
	}
	if sErr != nil || len(s.Packets) != 20000 || s.Packets[19999].PTS != 19999 {
		t.Errorf("playability's reading: %v, want all 20000 packets", sErr)
	}
}
