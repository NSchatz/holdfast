package engine

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// TestLowBitrate_ASmallVideoBesideALargeSoundTrackIsLeftAlone: Matroska states no rate for a
// track, so the floor used to read the whole file's, lossless sound included, and the file was
// encoded in full for nothing. The rate mkvmerge writes on the track is read instead wherever
// it is the smaller of the two, and the record says that is where the number came from.
func TestLowBitrate_ASmallVideoBesideALargeSoundTrackIsLeftAlone(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	root := t.TempDir()
	in := func(name string) string { return filepath.Join(root, name) }
	ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=duration=2:size=320x240:rate=10",
		"-f", "lavfi", "-i", "anoisesrc=duration=2:sample_rate=48000",
		"-c:v", "libx264", "-preset", "ultrafast", "-b:v", "300k", "-pix_fmt", "yuv420p",
		"-c:a", "flac", "--", in("b-untagged.mkv"))
	for name, bps := range map[string]string{"a-tagged.mkv": "300000", "c-stale.mkv": "9000000"} {
		ff(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", in("b-untagged.mkv"),
			"-map", "0", "-c", "copy", "-metadata:s:v:0", "BPS="+bps, "--", in(name))
	}

	ts := newTestStore(t, root)
	eng := engineOver(t, ffmpeg, ffprobe, root, ts, refusingEncoder{t}, func(c *config.Config) {
		c.MinBitrateKbps, c.DryRun, c.QueueOrder = 1000, true, config.QueueOrderSavingsPerHour
	})
	logs := captureLogs(eng)
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := skipReason(t, ts, "a-tagged"); got != SkipLowBitrate {
		t.Errorf("the tagged file is %q, want %q", got, SkipLowBitrate)
	}
	for _, name := range []string{"b-untagged.mkv", "c-stale.mkv"} {
		if !ledgerHas(t, ts, store.WouldTranscode, name) {
			t.Errorf("%s was not taken: it is read as before, by the whole file's rate", name)
		}
	}
	var said map[string]any
	for _, rec := range logRecords(t, bytes.NewBufferString(logs.String())) {
		if rec["msg"] == "skip (low bitrate)" {
			said = rec
		}
	}
	if said["kbps"] != 300.0 || said["kbps_from"] != "the video track's BPS tag" {
		t.Errorf("the skip does not name the number and where it came from: %v", said)
	}

	// The same number orders the queue: the file with little to save comes last.
	eng.EnsureHoldBacks(context.Background())
	if got := enumerated(t, eng, root); !slices.Equal(got, []string{"b-untagged.mkv", "c-stale.mkv", "a-tagged.mkv"}) {
		t.Errorf("savings_per_hour offers %v, want the tagged file last", got)
	}
}
