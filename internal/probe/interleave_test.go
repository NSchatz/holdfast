package probe

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/interleave"
)

func TestParseStored(t *testing.T) {
	const streams = "stream|index=0|codec_type=video|disposition:attached_pic=0\n" +
		"stream|index=1|codec_type=audio|disposition:attached_pic=0\n" +
		"stream|index=2|codec_type=video|disposition:attached_pic=1\n" +
		"stream|index=3|codec_type=attachment|disposition:attached_pic=0\n"
	packet := func(stream, pts, dts, pos string) string {
		return "packet|stream_index=" + stream + "|pts_time=" + pts + "|dts_time=" + dts + "|pos=" + pos + "\n"
	}
	for _, tc := range []struct {
		name, in string
		want     []interleave.Packet
	}{
		{"decode times, and presentation times where there is no other",
			packet("0", "1.0", "0.5", "10") + packet("1", "0.7", "N/A", "20"),
			[]interleave.Packet{{Stream: 0, Time: 0.5, Pos: 10}, {Stream: 1, Time: 0.7, Pos: 20}}},
		{"a reordered frame whose decode time is not known is left out",
			packet("0", "12.0", "N/A", "10") + packet("0", "4.0", "0.0", "20"),
			[]interleave.Packet{{Stream: 0, Time: 0, Pos: 20}}},
		{"but not where the stream has no decode time at all",
			packet("0", "12.0", "N/A", "10"), []interleave.Packet{{Stream: 0, Time: 12, Pos: 10}}},
		{"a packet without a position is at its stream's last",
			packet("0", "1", "1", "10") + packet("1", "1", "1", "20") + packet("0", "2", "2", "N/A") + packet("0", "3", "3", "-1"),
			[]interleave.Packet{{Stream: 0, Time: 1, Pos: 10}, {Stream: 1, Time: 1, Pos: 20}, {Stream: 0, Time: 2, Pos: 10}, {Stream: 0, Time: 3, Pos: 10}}},
		{"pictures, attachments and packets without a time are left out",
			packet("2", "0", "0", "1") + packet("3", "0", "0", "2") + packet("1", "N/A", "N/A", "3") + packet("1", "0", "0", "4"),
			[]interleave.Packet{{Stream: 1, Time: 0, Pos: 4}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseStored(strings.NewReader("program|stream|index=9\n" + tc.in + streams))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
	for name, in := range map[string]string{
		"nothing timed":          streams,
		"a time that is not one": packet("1", "x", "N/A", "1") + streams,
		"a packet of no stream":  packet("", "0", "0", "1") + streams,
	} {
		if _, err := parseStored(strings.NewReader(in)); err == nil || errors.Is(err, ErrTimestampsUnanswered) {
			t.Errorf("%s: %v, want an answer about the file", name, err)
		}
	}
}
