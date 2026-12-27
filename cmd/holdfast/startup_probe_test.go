package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
)

// The probe every start makes of the encoders it will use (docs/design/hardware.md#probe).

// TestStartupProbe_Libx265RunsAsAJobDoes: the two probe encodes of a start carry the -x265-params of
// the job that follows them, from x265_cpus and from a cgroup quota alike.
func TestStartupProbe_Libx265RunsAsAJobDoes(t *testing.T) {
	for _, tc := range []struct{ name, quota, extra, want string }{
		{"x265_cpus", "max 100000\n", "x265_cpus: 3\n", "log-level=error:pools=3:frame-threads=1"},
		{"a cgroup quota", "200000 100000\n", "", "log-level=error:pools=2:frame-threads=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, runs, src, code := s0161RunAll(t, map[string]string{"cpu.max": tc.quota}, tc.extra)
			if code != 0 {
				t.Fatalf("the run exited %d", code)
			}
			probes, jobs := 0, 0
			for _, args := range runs {
				if !slices.Contains(args, "libx265") {
					continue
				}
				what := "a probe"
				if slices.Contains(args, src) {
					what = "the job"
					jobs++
				} else {
					probes++
				}
				if got := s0161X265Params(args); got != tc.want {
					t.Errorf("%s ran with -x265-params %q, want %q", what, got, tc.want)
				}
			}
			if probes != 2 || jobs != 1 {
				t.Errorf("libx265 ran for %d probes and %d jobs, want 2 and 1", probes, jobs)
			}
		})
	}
}

// everyAudioKey is every audio key away from its default.
const everyAudioKey = "audio_reencode: on\naudio_codec: eac3\naudio_mono_kbps: 96\naudio_stereo_kbps: 192\n" +
	"audio_51_kbps: 640\naudio_71_kbps: 640\nkeep_original_audio: true\naudio_downmix: stereo\n" +
	"audio_loudness: ebu_r128\naudio_languages: [eng]\ndefault_audio_language: eng\n"

// TestStartupProbe_TopLevelAudioKeysDoNotStopAStart: the audio keys ask nothing of the video encoder,
// so none of them, set at the top level, can make its probe fail.
func TestStartupProbe_TopLevelAudioKeysDoNotStopAStart(t *testing.T) {
	requireWorkingEncoder(t)
	profile := reflect.TypeOf(config.Profile{})
	for i := range profile.NumField() {
		if key := profile.Field(i).Tag.Get("yaml"); strings.Contains(key, "audio") && !strings.Contains("\n"+everyAudioKey, "\n"+key+": ") {
			t.Errorf("%s is not one of the keys this test sets", key)
		}
	}
	for name, keys := range map[string]string{
		"a re-encode": "audio_reencode: on\naudio_codec: aac\n",
		"a downmix":   "audio_downmix: stereo\naudio_codec: aac\n",
		"every key":   everyAudioKey,
	} {
		t.Run(name, func(t *testing.T) {
			cfgPath := emptyLibraryConfig(t, oneFrameThread+"preset: ultrafast\n"+keys)
			if code, said := dispatchWith(t, envOr("HOLDFAST_FFMPEG", "ffmpeg"), "run", "--config", cfgPath); code != 0 {
				t.Errorf("run exited %d:\n%s", code, said)
			}
		})
	}
}

// TestRun_TopLevelAudioReencodeTransformsTheTrack: the key does at the top level what it does on a
// library root.
func TestRun_TopLevelAudioReencodeTransformsTheTrack(t *testing.T) {
	cfgPath, _, _, film := preflightLibrary(t, "vmaf_enable: false\npreset: ultrafast\naudio_reencode: on\naudio_codec: eac3\n")
	ffmpeg, ffprobe := envOr("HOLDFAST_FFMPEG", "ffmpeg"), envOr("HOLDFAST_FFPROBE", "ffprobe")
	withAudio := filepath.Join(t.TempDir(), "film.mkv")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", film,
		"-f", "lavfi", "-i", "sine=duration=2", "-map", "0:v", "-map", "1:a", "-c:v", "copy", "-c:a", "flac",
		"-ac", "2", "--", withAudio).CombinedOutput(); err != nil {
		t.Fatalf("giving the film a lossless track: %v\n%s", err, out)
	}
	if err := os.Rename(withAudio, film); err != nil {
		t.Fatal(err)
	}
	if code, said := dispatchWith(t, ffmpeg, "run", "--config", cfgPath); code != 0 {
		t.Fatalf("run exited %d:\n%s", code, said)
	}
	streams, ok := probe.New(ffmpeg, ffprobe).Streams(context.Background(), film)
	if !ok {
		t.Fatalf("ffprobe could not list the streams of %s", film)
	}
	var codecs []string
	for _, s := range streams {
		codecs = append(codecs, s.Codec)
	}
	if !slices.Equal(codecs, []string{"hevc", "eac3"}) {
		t.Errorf("the film's streams are %v, want hevc and eac3", codecs)
	}
}

// TestStartupProbe_AnEncoderThatFailsAtOneDepthIsSaid: a start that goes on with a software encoder
// whose probe failed at one depth says so, once, with the reason.
func TestStartupProbe_AnEncoderThatFailsAtOneDepthIsSaid(t *testing.T) {
	requireWorkingEncoder(t)
	real, err := exec.LookPath(envOr("HOLDFAST_FFMPEG", "ffmpeg"))
	if err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in *libx265*yuv420p10le*) ;; *libx265*) echo no 8-bit encoder >&2; exit 1 ;; esac\n" +
		"exec " + real + " \"$@\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for ffmpeg, want := range map[string]int{stub: 1, real: 0} {
		code := -1
		logged := captureStderr(t, func() {
			code, _ = dispatchWith(t, ffmpeg, "run", "--config", emptyLibraryConfig(t, oneFrameThread+"preset: ultrafast\n"))
		})
		if code != 0 {
			t.Fatalf("run exited %d:\n%s", code, logged)
		}
		said := 0
		for _, line := range strings.Split(logged, "\n") {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "encoder=cpu") && strings.Contains(line, "no 8-bit encoder") {
				said++
			}
		}
		if said != want {
			t.Errorf("%d records name the failed depth, want %d:\n%s", said, want, logged)
		}
	}
}
