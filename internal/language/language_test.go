package language

import (
	"strings"
	"testing"
)

// The twenty languages with two ISO 639-2 codes, bibliographic first, written out here so that
// a code lost from the table or led to another language fails by name.
var twoCodes = [][2]string{
	{"alb", "sqi"}, {"arm", "hye"}, {"baq", "eus"}, {"bur", "mya"}, {"chi", "zho"},
	{"cze", "ces"}, {"dut", "nld"}, {"fre", "fra"}, {"geo", "kat"}, {"ger", "deu"},
	{"gre", "ell"}, {"ice", "isl"}, {"mac", "mkd"}, {"mao", "mri"}, {"may", "msa"},
	{"per", "fas"}, {"rum", "ron"}, {"slo", "slk"}, {"tib", "bod"}, {"wel", "cym"},
}

func TestSame_TheTwoCodesOfALanguageAreOneAndNoOther(t *testing.T) {
	for i, a := range twoCodes {
		if !Same(a[0], a[1]) || !Same(a[1], a[0]) {
			t.Errorf("%s and %s are two languages, want one", a[0], a[1])
		}
		for _, b := range twoCodes[i+1:] {
			for _, x := range a {
				for _, y := range b {
					if Same(x, y) {
						t.Errorf("%s and %s are one language, want two", x, y)
					}
				}
			}
		}
	}
}

func TestSame_WhatElseAFileCarries(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"de", "ger", true}, {"de", "deu", true}, {"en", "eng", true}, {"pt-BR", "por", true},
		{"zh-Hans", "chi", true}, {"deu-CH", "ger", true}, {"GER", " deu ", true},
		// The bibliographic codes of Croatian and Serbian that were withdrawn.
		{"scr", "hrv", true}, {"scc", "srp", true}, {"scr", "scc", false}, {"hr", "scr", true},
		// Two languages, however close, and two codes that differ by one letter.
		{"nob", "nor", false}, {"nb", "no", false}, {"slo", "slv", false}, {"sl", "slo", false},
		{"cmn", "zho", false}, {"per", "peo", false},
		// What no table has is what it spells.
		{"xyz", "XYZ", true}, {"xyz", "xy", false}, {"english", "eng", false}, {"x-a", "x-b", false},
		{"", "", true}, {"", "und", false}, {"und", "eng", false}, {"mul", "eng", false},
	} {
		if got := Same(c.a, c.b); got != c.want {
			t.Errorf("Same(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// Every entry leads from one code straight to a terminology code: a value that was itself an
// entry would give two codes of one language two keys.
func TestKeys_EachCodeLeadsToATerminologyCode(t *testing.T) {
	entries := 0
	for name, table := range map[string]struct {
		codes string
		size  int
		width int
	}{"bibliographic": {bibliographic, 20, 3}, "withdrawn": {withdrawn, 2, 3}, "twoLetter": {twoLetter, 183, 2}} {
		f := strings.Fields(table.codes)
		if len(f) != 2*table.size {
			t.Errorf("%s has %d codes, want %d pairs", name, len(f), table.size)
		}
		for i := 0; i+1 < len(f); i += 2 {
			if len(f[i]) != table.width || len(f[i+1]) != 3 {
				t.Errorf("%s: %q leads to %q", name, f[i], f[i+1])
			}
			if next, ok := keys[f[i+1]]; ok {
				t.Errorf("%s: %s leads to %s, which leads on to %s", name, f[i], f[i+1], next)
			}
		}
		entries += table.size
	}
	if len(keys) != entries {
		t.Errorf("%d codes have a key, want %d: one is listed twice", len(keys), entries)
	}
}
