// Command zzgate is a throwaway driver of the copied-track gate. NEVER COMMITTED.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/trackcopy"
)

var mux = map[string][]string{"mkv": {"-f", "matroska"}, "mp4": {"-f", "mp4"}, "avi": {"-f", "avi"}, "mov": {"-f", "mov"}, "m4v": {"-f", "ipod"},
	"ts": {"-f", "mpegts"}, "m2ts": {"-f", "mpegts", "-mpegts_m2ts_mode", "1"}, "wmv": {"-f", "asf"}, "flv": {"-f", "flv"}, "webm": {"-f", "webm"},
	"mpg": {"-f", "mpeg"}, "vob": {"-f", "svcd"}, "mts": {"-f", "mpegts"}, "3gp": {"-f", "3gp"}, "ogv": {"-f", "ogv"}}

func one(p *probe.Prober, src, ext, dir string, n int) string {
	ctx := context.Background()
	out := filepath.Join(dir, fmt.Sprintf("zz%d.%s", n, ext))
	defer os.Remove(out)
	args := append([]string{"-hide_banner", "-nostdin", "-v", "error", "-y", "-i", src, "-map", "0", "-map", "-0:d?", "-c", "copy"}, mux[ext]...)
	args = append(args, "-max_muxing_queue_size", "128", "-muxing_queue_data_threshold", "52428800", "--", out)
	if b, err := exec.Command(p.FFmpeg, args...).CombinedOutput(); err != nil {
		l, _, _ := bytes.Cut(b, []byte("\n"))
		return "ffmpeg-refuses\t" + string(l)
	}
	in, ok1 := p.Streams(ctx, src)
	to, ok2 := p.Streams(ctx, out)
	if !ok1 || !ok2 {
		return "NOSTREAMS"
	}
	a, b := p.PacketsShared(ctx, src, in, nil, nil), p.PacketsShared(ctx, "file:"+out, to, nil, nil)
	if a.TracksErr != nil || b.TracksErr != nil {
		return fmt.Sprintf("LISTING\t%v / %v", a.TracksErr, b.TracksErr)
	}
	by, pos := map[string][]probe.Stream{}, map[string]int{}
	for _, s := range to {
		by[s.Type] = append(by[s.Type], s)
	}
	var pairs []trackcopy.Pair
	for _, s := range in {
		if s.Type != probe.TypeAudio && s.Type != probe.TypeSubtitle {
			continue
		}
		i := pos[s.Type]
		pos[s.Type]++
		if i >= len(by[s.Type]) {
			return "tally-refuses"
		}
		o := by[s.Type][i]
		pairs = append(pairs, trackcopy.Pair{Position: i + 1, Source: trackcopy.Track{Stream: s, Packets: a.Tracks[s.Index]},
			Output: trackcopy.Track{Stream: o, Packets: b.Tracks[o.Index]}})
	}
	if len(pairs) == 0 {
		return "notracks"
	}
	err := trackcopy.Check(pairs, nil)
	var need *trackcopy.NeedsContent
	how := "pass-packets"
	if errors.As(err, &need) {
		how = "pass-content"
		var c trackcopy.Content
		var e1, e2 error
		c.Source, e1 = p.ContentHashes(ctx, src, need.Source)
		c.Output, e2 = p.ContentHashes(ctx, out, need.Output)
		if e1 != nil || e2 != nil {
			return fmt.Sprintf("CONTENT\t%v / %v", e1, e2)
		}
		err = trackcopy.Check(pairs, &c)
	}
	if err != nil {
		return "GATE-REFUSES\t" + err.Error()
	}
	return how
}

func main() {
	p := probe.New("/scratch/hf/ffmpeg/bin/ffmpeg", "/scratch/hf/ffmpeg/bin/ffprobe")
	dir, _ := os.MkdirTemp("/scratch/hf/work/pr-copied", "zz")
	defer os.RemoveAll(dir)
	type job struct {
		src, ext string
		n        int
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for range 5 {
		wg.Go(func() {
			for j := range jobs {
				r := one(p, j.src, j.ext, dir, j.n)
				mu.Lock()
				fmt.Printf("%s\t%s\t%s\n", filepath.Base(j.src), j.ext, r)
				mu.Unlock()
			}
		})
	}
	n := 0
	for _, src := range os.Args[2:] {
		for _, ext := range strings.Split(os.Args[1], ",") {
			if ext == "own" {
				ext = strings.TrimPrefix(filepath.Ext(src), ".")
			}
			if mux[ext] == nil {
				continue
			}
			n++
			jobs <- job{src, ext, n}
		}
	}
	close(jobs)
	wg.Wait()
}
