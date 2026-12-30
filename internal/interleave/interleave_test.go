package interleave

import (
	"strings"
	"testing"
)

func at(stream int, time float64, pos int64) Packet {
	return Packet{Stream: stream, Time: time, Pos: pos, HasPos: true}
}

func TestWorst(t *testing.T) {
	noPos := at(1, 5, 30)
	noPos.HasPos = false
	for _, tc := range []struct {
		name string
		in   []Packet
		want Lag
	}{
		{"nothing", nil, Lag{}},
		{"in step", []Packet{at(0, 0, 1), at(1, 0, 2), at(0, 1, 3), at(1, 1, 4)}, Lag{}},
		{"sound a block ahead of the picture", []Packet{at(0, 0, 1), at(1, 0, 2), at(1, 40, 3), at(0, 1, 4), at(0, 2, 5)},
			Lag{Stream: 0, Ahead: 1, At: 1, After: 40}},
		{"a stream that ends early", []Packet{at(1, 0, 1), at(0, 0, 2), at(0, 60, 3), at(0, 120, 4)}, Lag{}},
		{"ordered by position, not as handed over", []Packet{at(0, 0, 1), at(1, 0, 90), at(0, 30, 2)},
			Lag{Stream: 1, Ahead: 0, At: 0, After: 30}},
		{"as handed over where a position is missing", []Packet{at(0, 9, 90), noPos, at(0, 10, 1)},
			Lag{Stream: 1, Ahead: 0, At: 5, After: 9}},
		{"the worst, not the last", []Packet{at(0, 50, 1), at(1, 10, 2), at(1, 49, 3)},
			Lag{Stream: 1, Ahead: 0, At: 10, After: 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Worst(tc.in); got != tc.want {
				t.Errorf("Worst = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCheck_TheLimitIsInclusive(t *testing.T) {
	if err := Check([]Packet{at(1, Limit, 1), at(0, 0, 2)}); err != nil {
		t.Errorf("exactly the limit was refused: %v", err)
	}
	err := Check([]Packet{at(1, Limit+0.001, 1), at(0, 0, 2)})
	if err == nil {
		t.Fatal("past the limit was accepted")
	}
	if want := "stream 0 at 0.000s is stored after stream 1 at 5.001s, 5.001s out of step"; !strings.Contains(err.Error(), want) {
		t.Errorf("got %q, want it to contain %q", err, want)
	}
}
