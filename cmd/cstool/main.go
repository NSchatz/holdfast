// cstool: throwaway measurement tool (never pushed). It drives holdfast's own encoder,
// timing gate and whole pass from the command line.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
	"github.com/NSchatz/holdfast/internal/timing"
)

func cfgFor(root, enc, preset string, crf int, ext string, vmaf bool) config.Config {
	f := vmaf
	return config.Config{
		LibraryRoots: []string{root},
		VideoExts:    []string{"mkv", "mp4", "avi", "mov", "m4v", "ts", "m2ts", "wmv", "flv", "webm", "mpg", "mpeg", "vob", "3gp"},
		Encoder:      enc, CRF: crf, Preset: preset, PixelFormat: "auto", ContainerExt: ext,
		DurationToleranceSec: 1, MaxFailures: 1, VmafEnable: &f,
	}
}

func main() {
	mode := os.Args[1]
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	in := fs.String("in", "", "")
	out := fs.String("out", "", "")
	enc := fs.String("encoder", "cpu", "")
	preset := fs.String("preset", "slow", "")
	crf := fs.Int("crf", 22, "")
	pools := fs.Int("pools", 2, "")
	ff := fs.String("ffmpeg", "ffmpeg", "")
	fp := fs.String("ffprobe", "ffprobe", "")
	ext := fs.String("ext", "source", "")
	remux := fs.Bool("remux", false, "")
	fault := fs.String("fault", "", "")
	_ = fs.Parse(os.Args[2:])
	ctx := context.Background()
	p := probe.New(*ff, *fp)
	switch mode {
	case "enc":
		cfg := cfgFor(filepath.Dir(*in), *enc, *preset, *crf, *ext, false)
		prof := cfg.TopLevelProfile()
		if *remux {
			t := true
			prof.RemuxOnly = &t
		}
		streams, ok := p.Streams(ctx, *in)
		if !ok {
			fmt.Fprintln(os.Stderr, "streams not enumerated")
			os.Exit(3)
		}
		plan := engine.DeriveStreamPlan(streams, prof, p.VideoCodec(ctx, *in))
		e := engine.FFmpegEncoder{FFmpeg: *ff, Cfg: cfg, Probe: p, X265: encoder.X265ParallelismFor(*pools)}.
			ForProfile(prof).(engine.FFmpegEncoder).ForStreamPlan(plan)
		if err := e.Encode(ctx, *in, *out, nil); err != nil {
			fmt.Fprintln(os.Stderr, "ENCODE:", err)
			os.Exit(1)
		}
	case "timing":
		src, err := p.VideoTimestamps(ctx, *in)
		if err != nil {
			fmt.Println("SRC:", err)
			os.Exit(1)
		}
		got, err := p.VideoTimestamps(ctx, *out)
		if err != nil {
			fmt.Println("OUT:", err)
			os.Exit(1)
		}
		err = timing.Check(src, got, nil)
		var need *timing.NeedsStart
		if errors.As(err, &need) {
			start, serr := p.VideoStart(ctx, *in, need.Packets)
			if serr != nil {
				fmt.Println("START:", serr)
				os.Exit(1)
			}
			err = timing.Check(src, got, &start)
			fmt.Print("(start decoded) ")
		}
		if err != nil {
			fmt.Println("REFUSED:", err)
			os.Exit(1)
		}
		fmt.Println("PASS")
	case "pass":
		// one oneshot pass over -in (a directory) whose encoder copies -fault to the working file,
		// or runs holdfast's own encoder where -fault is "".
		cfg := cfgFor(*in, *enc, *preset, *crf, *ext, true)
		cfg.MinVmaf, cfg.VmafMinPool, cfg.VmafMinChroma, cfg.VmafModel = 90, 60, 30, "auto"
		cfg.VmafSubsample = 1
		dir, _ := os.MkdirTemp("", "cspass")
		defer os.RemoveAll(dir)
		st, err := store.Open(filepath.Join(dir, "jobs.db"))
		if err != nil {
			panic(err)
		}
		defer st.Close()
		var e engine.Encoder = engine.FFmpegEncoder{FFmpeg: *ff, Cfg: cfg, Probe: p, X265: encoder.X265ParallelismFor(*pools)}
		if *fault != "" {
			e = engine.EncoderFunc(func(_ context.Context, _, o string, _ *probe.VideoProps) error {
				b, err := os.Open(*fault)
				if err != nil {
					return err
				}
				defer b.Close()
				w, err := os.Create(o)
				if err != nil {
					return err
				}
				if _, err := io.Copy(w, b); err != nil {
					return err
				}
				return w.Close()
			})
		}
		eng := engine.New(cfg, p, e, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
		eng.Observer = func(ev engine.Event) {
			if ev.Status != "" && ev.Progress == nil {
				reason := ""
				if ev.Outcome != nil {
					reason = ev.Outcome.Reason
				}
				fmt.Printf("event status=%s gate=%q reason=%q\n", ev.Status, ev.Gate, reason)
			}
		}
		if err := eng.RunOneshot(ctx); err != nil {
			fmt.Println("RunOneshot:", err)
			os.Exit(1)
		}
	}
}
