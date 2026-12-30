package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/playability"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// ONE PACKET LISTING OF THE OUTPUT (docs/design/swap.md#one-listing): the timing check, the
// closed-GOP check and the playability gate's cold starts read one ffprobe run over it. What
// each reads of it is held to what each read alone in internal/playability; here are the runs a
// job makes, the file the listing answers for, and a listing that failed.

// listingLog is an ffprobe that answers as the real one does and logs the file of every
// listing of a video's packets it is asked for. The interleave gate's listing, of every stream,
// is its own and is not one of them.
func listingLog(t *testing.T, real string) (wrapper, log string) {
	t.Helper()
	d := t.TempDir()
	wrapper, log = filepath.Join(d, "ffprobe"), filepath.Join(d, "log")
	script := "#!/bin/sh\nlisting=0 video=0\nfor a; do\n  case \"$a\" in *packet=*) listing=1 ;; V:0) video=1 ;; esac\ndone\n" +
		"[ $listing$video = 11 ] && printf '%s\\n' \"$a\" >> '" + log + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper, log
}

// listingsOf is how many packet listings the log holds of src, and of any other file: the
// job's working file is the only other one a job lists.
func listingsOf(t *testing.T, log, src string) (source, output int) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, l := range strings.Fields(string(b)) {
		if strings.TrimPrefix(l, "file:") == src {
			source++
		} else {
			output++
		}
	}
	return source, output
}

// TestOutputListing_AJobListsItsOutputOnce counts the packet listings of whole jobs that
// replace their source. Each gate used to run its own: two reads of the output wherever the
// playability gate runs cold starts or the plan declares closed GOPs. A job none of whose gates
// but the timing check reads a listing still runs the one it always ran.
func TestOutputListing_AJobListsItsOutputOnce(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	off, zero := false, 0
	for name, mutate := range map[string]func(*config.Config){
		"defaults":                     nil,
		"closed GOPs declared":         closedGOPs,
		"closed GOPs, no cold start":   func(c *config.Config) { closedGOPs(c); c.PlayabilityColdStarts = &zero },
		"cold starts off, segments on": func(c *config.Config) { c.PlayabilityColdStarts = &zero },
		"playability off": func(c *config.Config) {
			c.PlayabilityColdStarts, c.PlayabilitySegments = &zero, &off
		},
	} {
		t.Run(name, func(t *testing.T) {
			wrapper, log := listingLog(t, ffprobe)
			t.Setenv("HOLDFAST_FFPROBE", wrapper)
			src, _, st, _ := gopRun(t, "movie.mkv", gopEncoder(ffmpeg, closedGOPParams, "matroska", nil), mutate)
			requireDone(t, src, st)
			if source, output := listingsOf(t, log, src); source != 1 || output != 1 {
				t.Errorf("the job listed its source %d times and its output %d, want once each", source, output)
			}
		})
	}
	t.Run("a remux", func(t *testing.T) {
		wrapper, log := listingLog(t, ffprobe)
		_, roots := twoRoots(t, "tv")
		src := filepath.Join(roots[0], "ep.mkv")
		mkSourceWithStreams(t, ffmpeg, src, audioStream("eng"), audioStream("jpn"))
		run := runSelection(t, ffmpeg, wrapper,
			selectionCfg(t, roots[0], "    remux_only: true\n    audio_languages: [eng]\n"), nil)
		if row := run.rowFor(t, src); row.Status != store.Done {
			t.Fatalf("row %s %q, want done", row.Status, row.Outcome.Reason)
		}
		if source, output := listingsOf(t, log, src); source != 1 || output != 1 {
			t.Errorf("the remux listed its source %d times and its output %d, want once each", source, output)
		}
	})
}

// TestOutputListing_PlayabilityReadsItOnlyWhereAGateAsks: the plans whose gates read the
// output's packets as playability does, and no other: a gate turned off is not paid for.
func TestOutputListing_PlayabilityReadsItOnlyWhereAGateAsks(t *testing.T) {
	zero, one := 0, 1
	closed, open := GOP{Set: true}, GOP{Set: true, Open: true}
	for _, tc := range []struct {
		name   string
		starts *int
		gop    GOP
		remux  bool
		want   bool
	}{
		{"defaults", nil, GOP{}, false, true},
		{"one cold start", &one, GOP{}, false, true},
		{"cold starts off", &zero, GOP{}, false, false},
		{"cold starts off, open GOPs declared", &zero, open, false, false},
		{"cold starts off, closed GOPs declared", &zero, closed, false, true},
		{"a remux", nil, closed, true, false},
	} {
		job := &EncodePlan{Profile: config.Profile{PlayabilityColdStarts: tc.starts}, Video: VideoPlan{GOP: tc.gop, Copy: tc.remux}}
		if got := job.readsOutputStream(); got != tc.want {
			t.Errorf("%s: readsOutputStream = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// listedClip writes a clip of the seconds given, at 10 fps, to path.
func listedClip(t *testing.T, ffmpeg, path, seconds string) {
	t.Helper()
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i",
		"testsrc2=duration="+seconds+":size=160x120:rate=10", "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "log-level=error", "--", path)
}

// TestOutputListing_AnswersOnlyForTheFileItListed: a listing is handed back only while the file
// on disk is the one it was taken of. One rewritten in place or replaced under its name is
// listed again, a cancelled run is answered by neither reading, and two files, or two attempts
// at one path, never share a listing.
func TestOutputListing_AnswersOnlyForTheFileItListed(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	short, long := filepath.Join(d, "short.mkv"), filepath.Join(d, "long.mkv")
	listedClip(t, ffmpeg, short, "1")
	listedClip(t, ffmpeg, long, "2")
	ctx := context.Background()
	for name, change := range map[string]func(t *testing.T, out string){
		"rewritten in place": func(t *testing.T, out string) {
			b, err := os.ReadFile(long)
			if err == nil {
				err = os.WriteFile(out, b, 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		},
		"replaced by a rename, its size and time kept": func(t *testing.T, out string) {
			fi, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			next := out + ".next"
			if err := os.WriteFile(next, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(next, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, out); err != nil {
				t.Fatal(err)
			}
		},
		"another time, its inode and size kept": func(t *testing.T, out string) {
			fi, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(out, fi.ModTime(), fi.ModTime().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
		},
		"another size, its inode and time kept": func(t *testing.T, out string) {
			fi, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			// An empty Matroska Void element after the last: the same packets in a longer file.
			if err := os.WriteFile(out, append(b, 0xEC, 0x80), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(out, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := keepCopy(t, short)
			wrapper, log := listingLog(t, ffprobe)
			eng := buildEngine(t, ffmpeg, wrapper, d, nil, nil)
			l := eng.outputListing(out, true)
			if ts, err := l.timestamps(ctx); err != nil || len(ts.Packets) != 10 {
				t.Fatalf("listed %d packets, %v", len(ts.Packets), err)
			}
			if s, err := l.stream(ctx); err != nil || len(s.Packets) != 10 {
				t.Fatalf("the unchanged file: %+v, %v", s, err)
			}
			if _, n := listingsOf(t, log, ""); n != 1 {
				t.Fatalf("%d listings of an unchanged file, want 1", n)
			}
			change(t, out)
			want := timesOf(t, ffprobe, out)
			s, err := l.stream(ctx)
			if err != nil || len(s.Packets) != len(want.Packets) {
				t.Errorf("after the change: %v, want the %d packets now there", err, len(want.Packets))
			}
			if _, n := listingsOf(t, log, ""); n != 2 {
				t.Errorf("%d listings, want the changed file listed again", n)
			}
		})
	}

	eng := buildEngine(t, ffmpeg, ffprobe, d, nil, nil)
	l := eng.outputListing(short, true)
	if _, err := l.stream(ctx); err != nil {
		t.Fatal(err)
	}
	if s, err := eng.outputListing(long, true).stream(ctx); err != nil || len(s.Packets) != 20 {
		t.Errorf("a second file's listing: %v, want its own 20 packets", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if ts, err := l.timestamps(cancelled); err == nil || len(ts.Packets) != 0 || listingClass(err) != store.FailureTransient {
		t.Errorf("the timing check of a cancelled run read %d packets, %v", len(ts.Packets), err)
	}
	if s, err := l.stream(cancelled); err == nil || s != nil || playability.IsFailure(err) {
		t.Errorf("playability of a cancelled run read %+v, %v", s, err)
	}

	// A gate that asks for a reading the listing was not taken for is still answered.
	l = eng.outputListing(short, false)
	if _, err := l.timestamps(ctx); err != nil || l.streamed {
		t.Fatalf("%v, read for playability unasked: %v", err, l.streamed)
	}
	if s, err := l.stream(ctx); err != nil || len(s.Packets) != 10 {
		t.Errorf("a reading not taken at first: %v", err)
	}
}

// TestOutputListing_AnswersNotForAFileChangedWhileItWasListed: a file rewritten after its packets
// were read and before its ffprobe exited is not the file the listing describes, so the next
// gate to ask lists it again.
func TestOutputListing_AnswersNotForAFileChangedWhileItWasListed(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	out, long := filepath.Join(d, "out.mkv"), filepath.Join(d, "long.mkv")
	listedClip(t, ffmpeg, out, "1")
	listedClip(t, ffmpeg, long, "2")
	fake := filepath.Join(d, "ffprobe")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n'"+ffprobe+"' \"$@\" || exit 1\ncat '"+long+"' > '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	l := buildEngine(t, ffmpeg, fake, d, nil, nil).outputListing(out, true)
	if ts, err := l.timestamps(context.Background()); err != nil || len(ts.Packets) != 10 {
		t.Fatalf("the first listing: %d packets, %v, want the 10 there when it was read", len(ts.Packets), err)
	}
	if s, err := l.stream(context.Background()); err != nil || len(s.Packets) != 20 {
		t.Errorf("the next reading: %v, want the 20 packets now there", err)
	}
}

// TestOutputListing_AFailedListingPassesNeitherGate: an ffprobe that listed all or part of the
// output and then failed refuses at both gates, each with the class and words it gave its own
// failed listing, whichever gate asks first; and one that exits cleanly a packet short is
// refused by both for the packet it lacks.
func TestOutputListing_AFailedListingPassesNeitherGate(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	out := filepath.Join(d, "out.mkv")
	listedClip(t, ffmpeg, out, "1")
	const unanswered = "timing parity could not be established: the output's video timestamps could not be listed (ffprobe did not answer: "
	const t10, p10 = store.FailureTransient, store.FailureDeterministic
	for _, tc := range []struct {
		name, script          string
		timing, play          store.FailureClass
		wantTiming, wantPlays string
	}{
		{"all of it, then an error", "'" + ffprobe + "' \"$@\"; echo 'out.mkv: read error' >&2; exit 1", t10, p10,
			unanswered + "exit status 1)", "playability stream: ffprobe could not list the video stream's packets: out.mkv: read error"},
		{"all of it, then a silent failure", "'" + ffprobe + "' \"$@\"; exit 1", t10, t10,
			unanswered + "exit status 1)", "playability: the packet listing could not be run: it exited with status 1 and printed no error"},
		{"half of it, then killed", "'" + ffprobe + "' \"$@\" | head -n 5; kill -KILL $$", t10, t10,
			unanswered + "signal: killed)", "playability: the packet listing could not be run: signal: killed"},
		{"a packet short, exiting cleanly", "'" + ffprobe + "' \"$@\" | sed 2d", p10, t10,
			"timing parity failed: the output's video shows 9 frames and the source's 10",
			"the remux carried 10 pictures and the stream lists 9 packets"},
	} {
		for _, playFirst := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				fake := filepath.Join(t.TempDir(), "ffprobe")
				// Only the output's listing fails: the source is listed by its plain path.
				if err := os.WriteFile(fake, []byte("#!/bin/sh\nfor a; do :; done\ncase \"$a\" in file:*) ;; *) exec '"+
					ffprobe+"' \"$@\" ;; esac\n"+tc.script+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				eng := buildEngine(t, ffmpeg, fake, d, nil, nil)
				job := &EncodePlan{Source: out, Output: out, Profile: eng.Cfg.TopLevelProfile()}
				l := eng.outputListing(out, true)
				check := func(gate string, class, want store.FailureClass, err error, words string) {
					t.Helper()
					if err == nil || class != want || !strings.Contains(err.Error(), words) {
						t.Errorf("%s: %q %v; want %q naming %q", gate, class, err, want, words)
					}
				}
				play := func() {
					class, err := eng.playabilityGate(context.Background(), job, l)
					check("playability", class, tc.play, err, tc.wantPlays)
				}
				if playFirst {
					play()
				}
				class, err := eng.timingParity(context.Background(), out, l)
				check("timing", class, tc.timing, err, tc.wantTiming)
				if !playFirst {
					play()
				}
			})
		}
	}
}

// TestOutputListing_TheTimingFixturesReadAsTheyDidAlone runs the timing cases' files - a
// variable frame rate in every container they are written in, and the sources that start where
// a decoder cannot show every packet - through the shared listing and through one ffprobe per
// reader: the same packets for both, so the same verdict from each.
func TestOutputListing_TheTimingFixturesReadAsTheyDidAlone(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	d := t.TempDir()
	files := map[string]string{}
	for _, ext := range []string{"mkv", "mp4", "mov", "flv", "ts", "m2ts", "avi", "wmv"} {
		files[ext] = filepath.Join(d, "vfr."+ext)
		mkVFR(t, ffmpeg, files[ext])
	}
	for _, src := range leadingSources {
		dir := t.TempDir()
		files[src.name] = filepath.Join(dir, "movie."+src.ext)
		src.make(t, ffmpeg, t.TempDir(), files[src.name])
	}
	eng := buildEngine(t, ffmpeg, ffprobe, d, nil, nil)
	ctx := context.Background()
	for name, file := range files {
		t.Run(name, func(t *testing.T) {
			wantTS, err := probe.New(ffmpeg, ffprobe).VideoTimestamps(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			want, err := eng.playabilityChecker().ReadStream(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			l := eng.outputListing(file, true)
			if ts, err := l.timestamps(ctx); err != nil || !reflect.DeepEqual(ts, wantTS) {
				t.Errorf("the timing check's reading differs from its own listing's (%v)", err)
			}
			if s, err := l.stream(ctx); err != nil || !reflect.DeepEqual(s, want) {
				t.Errorf("playability's reading differs from its own listing's (%v)", err)
			}
		})
	}
}
