package trackcopy

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/probe"
)

// holds is a track of n packets of ten bytes ending at end seconds, and which packets they are.
func holds(n int64, which byte, end float64) probe.Track {
	return probe.Track{Packets: n, Bytes: 10 * n, Sum: [32]byte{which}, End: end, Timed: true}
}

func audio(index int, codec string, packets probe.Track) Track {
	return Track{Stream: probe.Stream{Index: index, Type: probe.TypeAudio, Codec: codec, Language: "eng", Channels: 6,
		ChannelLayout: "5.1(side)"}, Packets: packets}
}

func subtitle(index int, codec string, packets probe.Track) Track {
	return Track{Stream: probe.Stream{Index: index, Type: probe.TypeSubtitle, Codec: codec, Language: "fre"}, Packets: packets}
}

func TestCheck_ProvesTheSamePackets(t *testing.T) {
	moved := holds(9, 'a', 3)
	untimed := holds(9, 'a', 0)
	untimed.Timed = false
	for _, tc := range []struct {
		name  string
		pairs []Pair
	}{
		{"no copied track", nil},
		{"the same packets", []Pair{{1, audio(1, "ac3", holds(9, 'a', 2)), audio(4, "ac3", holds(9, 'a', 2))},
			{1, subtitle(2, "subrip", holds(3, 'b', 2)), subtitle(5, "subrip", holds(3, 'b', 2))}}},
		// When a packet is presented is the timing of the track, not what it holds.
		{"the same packets at other times", []Pair{{1, audio(1, "ac3", holds(9, 'a', 2)), audio(1, "ac3", moved)},
			{2, audio(2, "ac3", holds(9, 'a', 2)), audio(2, "ac3", untimed)}}},
		{"a track that is empty in both", []Pair{{1, subtitle(1, "subrip", probe.Track{}), subtitle(1, "subrip", probe.Track{})}}},
		{"MPEG audio under an MP4's one name for it", []Pair{{1, audio(1, "mp2", holds(9, 'a', 2)), audio(1, "mp3", holds(9, 'a', 2))},
			{2, audio(2, "mp3", holds(9, 'a', 2)), audio(2, "mp1", holds(9, 'a', 2))}}},
		{"plain text under Matroska's other name for it", []Pair{{1, subtitle(1, "text", holds(3, 'b', 2)), subtitle(1, "subrip", holds(3, 'b', 2))}}},
		{"a source whose codec has no name", []Pair{{1, subtitle(1, "", holds(3, 'b', 2)), subtitle(1, "", holds(3, 'b', 2))}}},
	} {
		if err := Check(tc.pairs, nil); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestCheck_RefusesATrackThatIsNotTheSources(t *testing.T) {
	src := holds(938, 'a', 20.01)
	titled := func(p Track, language, layout, title string, channels int) Track {
		p.Stream.Language, p.Stream.ChannelLayout, p.Stream.Title, p.Stream.Channels = language, layout, title, channels
		return p
	}
	untimed := holds(5, 'b', 0)
	untimed.Timed = false
	good := Pair{1, audio(1, "ac3", src), audio(1, "ac3", src)}
	for _, tc := range []struct {
		name string
		pair Pair
		want string
	}{
		{"every packet lost", Pair{2, audio(2, "ac3", src), audio(2, "ac3", probe.Track{})},
			"audio track 2 (eng, 5.1): the source has 938 packets up to 20.0 s, the replacement 0"},
		{"a source without a packet", Pair{1, audio(2, "ac3", probe.Track{}), audio(2, "ac3", src)},
			"audio track 1 (eng, 5.1): the source has 0 packets, the replacement 938 up to 20.0 s"},
		{"cues lost", Pair{1, subtitle(3, "subrip", holds(24, 'a', 11.5)), subtitle(3, "subrip", holds(6, 'b', 2.5))},
			"subtitle track 1 (fre): the source has 24 packets up to 11.5 s, the replacement 6 up to 2.5 s"},
		{"cues changed", Pair{3, subtitle(3, "ass", holds(24, 'a', 11.5)), subtitle(3, "ass", holds(24, 'b', 11.5))},
			"subtitle track 3 (fre): the source and the replacement have 24 packets up to 11.5 s each, and they are not the same"},
		{"a PGS track of other bytes", Pair{1, subtitle(3, "hdmv_pgs_subtitle", holds(24, 'a', 11.5)), subtitle(3, "hdmv_pgs_subtitle", holds(6, 'b', 2.5))},
			"subtitle track 1 (fre): the source has 24 packets up to 11.5 s, the replacement 6 up to 2.5 s"},
		{"object audio, which no decode reads", Pair{1, func() Track {
			a := audio(1, "eac3", src)
			a.Stream.Profile = "Dolby Digital Plus + Dolby Atmos"
			return a
		}(),
			audio(1, "eac3", holds(937, 'b', 20))}, "audio track 1 (eng, 5.1): the source has 938 packets up to 20.0 s, the replacement 937 up to 20.0 s"},
		{"DTS:X", Pair{1, func() Track { a := audio(1, "dts", src); a.Stream.Profile = "DTS-HD MA + DTS:X"; return a }(), audio(1, "dts", holds(937, 'b', 20))},
			"audio track 1 (eng, 5.1): the source has 938 packets up to 20.0 s, the replacement 937 up to 20.0 s"},
		{"a codec the container has no name for", Pair{1, audio(1, "wmav2", src), audio(1, "", src)},
			"audio track 1 (eng, 5.1): its codec is wmav2, and in the replacement it reads back as one ffprobe has no name for"},
		{"another codec", Pair{1, audio(1, "ac3", src), audio(1, "eac3", src)},
			"audio track 1 (eng, 5.1): its codec is ac3, and in the replacement it reads back as eac3"},
		{"another codec of a family of its own", Pair{1, audio(1, "mp3", src), audio(1, "subrip", src)},
			"audio track 1 (eng, 5.1): its codec is mp3, and in the replacement it reads back as subrip"},
		{"a track with a title", Pair{1, titled(audio(1, "ac3", src), "", "stereo", "Director \x1b[31m", 2), audio(1, "ac3", probe.Track{})},
			`audio track 1 (stereo, "Director \x1b[31m"): the source has 938 packets up to 20.0 s, the replacement 0`},
		{"a title longer than a refusal carries", Pair{1, titled(audio(1, "ac3", src), "", "", strings.Repeat("é", 61), 2), audio(1, "ac3", probe.Track{})},
			`audio track 1 (2 channels, "` + strings.Repeat("é", 60) + `"): the source has 938 packets up to 20.0 s, the replacement 0`},
		{"a track nothing is known of", Pair{1, titled(audio(1, "ac3", untimed), "", "", "", 0), audio(1, "ac3", probe.Track{})},
			"audio track 1: the source has 5 packets, the replacement 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Check([]Pair{good, tc.pair, good}, nil)
			if err == nil || err.Error() != tc.want {
				t.Errorf("err = %v\nwant  %s", err, tc.want)
			}
		})
	}
}

// TestCheck_AsksForTheContentOnce: where packets a muxer is known to rewrite differ, and only
// there, what the tracks hold is asked for, all of it in one question; a pair that can never be
// proven is refused before anything is read.
func TestCheck_AsksForTheContentOnce(t *testing.T) {
	same := holds(9, 'a', 2)
	raw, adts := holds(100, 'c', 4), holds(100, 'd', 4)
	adts.Bytes += 700
	whole, cut := holds(32, 'e', 10), holds(8, 'f', 10)
	cut.Bytes = whole.Bytes
	pairs := []Pair{
		{1, audio(1, "ac3", same), audio(1, "ac3", same)},
		{2, audio(2, "aac", adts), audio(3, "aac", raw)},
		{1, subtitle(5, "hdmv_pgs_subtitle", whole), subtitle(4, "hdmv_pgs_subtitle", cut)},
	}
	var need *NeedsContent
	if err := Check(pairs, nil); !errors.As(err, &need) || !reflect.DeepEqual(need, &NeedsContent{Source: []int{2, 5}, Output: []int{3, 4}}) ||
		!strings.Contains(err.Error(), "content of 2 copied tracks") {
		t.Fatalf("err = %v, want the content of streams 2 and 5 of the source and 3 and 4 of the output", err)
	}
	if err := Check(append(pairs[:3:3], Pair{2, subtitle(6, "subrip", whole), subtitle(5, "subrip", cut)}), nil); err == nil || errors.As(err, &need) {
		t.Errorf("a track that can never be proven: %v, want its refusal at once", err)
	}

	if err := Check(pairs, &Content{Source: []string{"x", "y"}, Output: []string{"x", "y"}}); err != nil {
		t.Errorf("the same content: %v", err)
	}
	const other = ", and what they hold is not the same either"
	for _, tc := range []struct {
		name           string
		source, output []string
		want           string
	}{
		{"other samples", []string{"x", "y"}, []string{"z", "y"},
			"audio track 2 (eng, 5.1): the source and the replacement have 100 packets up to 4.0 s each, and they are not the same" + other},
		{"another payload", []string{"x", "y"}, []string{"x", "z"},
			"subtitle track 1 (fre): the source has 32 packets up to 10.0 s, the replacement 8 up to 10.0 s" + other},
		{"nothing could be read of either", []string{"", "y"}, []string{"", "y"},
			"audio track 2 (eng, 5.1): the source and the replacement have 100 packets up to 4.0 s each, and they are not the same" + other},
		{"an answer short of the output's second", []string{"x", "y"}, []string{"x"},
			"subtitle track 1 (fre): the source has 32 packets up to 10.0 s, the replacement 8 up to 10.0 s" + other},
		{"an answer short of the source's second", []string{"x"}, []string{"x", "y"},
			"subtitle track 1 (fre): the source has 32 packets up to 10.0 s, the replacement 8 up to 10.0 s" + other},
	} {
		if err := Check(pairs, &Content{Source: tc.source, Output: tc.output}); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v\nwant %s", tc.name, err, tc.want)
		}
	}
}
