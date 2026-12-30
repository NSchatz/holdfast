package probe

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/NSchatz/holdfast/internal/interleave"
)

// StoredPackets lists every packet of f's video, audio and subtitle streams with its time and
// its byte position, in one ffprobe that demuxes the file and decodes nothing. Attached
// pictures, attachments and data are left out: they have no moment they must lie beside. So is a
// packet without a time, and a video packet without a decode time in a stream that has them:
// ffprobe derives none for the first few of a Matroska stream, and their presentation times are
// out of order by design. A packet without a position is at its stream's last one, the unit it
// was split from.
//
// ErrTimestampsUnanswered is wrapped where ffprobe produced no whole listing; every other error
// is its answer about the file, read and found unusable.
func (p *Prober) StoredPackets(ctx context.Context, f string) ([]interleave.Packet, error) {
	cmd := exec.CommandContext(ctx, p.FFprobe, "-v", "error", "-show_entries",
		"packet=stream_index,pts_time,dts_time,pos:stream=index,codec_type:stream_disposition=attached_pic",
		"-of", "compact=p=1:nk=0", "--", "file:"+f)
	cmd.WaitDelay = listingWaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
	}
	defer context.AfterFunc(ctx, func() { _ = stdout.Close() })()
	read := &readErrors{r: stdout}
	packets, parseErr := parseStored(read)
	_, _ = io.Copy(io.Discard, read)
	waitErr := cmd.Wait()
	for _, err := range []error{ctx.Err(), waitErr, read.first} {
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
		}
	}
	return packets, parseErr
}

// parseStored reads StoredPackets' listing: a `packet|key=value|...` line per packet, then a
// `stream|...` line per stream. A program's or a stream group's own lines are skipped.
func parseStored(r io.Reader) ([]interleave.Packet, error) {
	var all []interleave.Packet
	timed, video, decode := map[int]bool{}, map[int]bool{}, map[int]bool{}
	last, undecoded := map[int]int64{}, map[int]bool{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		kind, rest, _ := strings.Cut(strings.TrimSpace(sc.Text()), "|")
		if kind != "packet" && kind != "stream" {
			continue
		}
		f := map[string]string{}
		for _, kv := range strings.Split(rest, "|") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				f[k] = v
			}
		}
		if kind == "stream" {
			i, err := strconv.Atoi(f["index"])
			if err != nil {
				return nil, fmt.Errorf("the packet listing names a stream with no index: %q", sc.Text())
			}
			switch f["codec_type"] {
			case TypeVideo, TypeAudio, TypeSubtitle:
				timed[i] = f["disposition:attached_pic"] != "1"
				video[i] = f["codec_type"] == TypeVideo
			}
			continue
		}
		i, err := strconv.Atoi(f["stream_index"])
		if err != nil {
			return nil, fmt.Errorf("the packet listing carries a packet of no stream: %q", sc.Text())
		}
		if pos, err := strconv.ParseInt(f["pos"], 10, 64); err == nil && pos >= 0 {
			last[i] = pos
		}
		at, derived := f["dts_time"], true
		if at == "" || at == "N/A" {
			at, derived = f["pts_time"], false
		}
		if at == "" || at == "N/A" {
			continue
		}
		pkt := interleave.Packet{Stream: i, Pos: last[i]}
		if pkt.Time, err = strconv.ParseFloat(at, 64); err != nil {
			return nil, fmt.Errorf("the packet listing carries a time that does not read: %q", sc.Text())
		}
		if derived {
			decode[i] = true
		} else {
			undecoded[len(all)] = true
		}
		all = append(all, pkt)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
	}
	kept := all[:0]
	for i, p := range all {
		if timed[p.Stream] && !(undecoded[i] && video[p.Stream] && decode[p.Stream]) {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("the packet listing carries no timed video, audio or subtitle packet")
	}
	return kept, nil
}
