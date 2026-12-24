// Package language says which codes name one language, so that a list of languages finds a
// track whichever of them its file wrote.
//
// ISO 639-2 has two codes for twenty languages. A Matroska file carries the bibliographic one
// (`ger`, `fre`) and an MP4 file the terminology one (`deu`, `fra`). A Matroska file muxed from
// a web stream carries that stream's own tag, which is a two-letter ISO 639-1 code with or
// without a region (`de`, `pt-BR`).
//
// It is for comparing and for nothing else: what a file or a configuration says is printed,
// recorded and checked as it was written.
package language

import "strings"

// Key is the one form every code of a language has in common: two tags name one language
// exactly when their keys are equal. Case, surrounding space and what follows a two- or
// three-letter code after a hyphen (a region, a script) make no difference. A code that is in
// no table is its own key, so an unknown one names what it spells and nothing else.
func Key(tag string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if code, _, _ := strings.Cut(tag, "-"); len(code) == 2 || len(code) == 3 {
		tag = code
	}
	if key, ok := keys[tag]; ok {
		return key
	}
	return tag
}

// Same reports whether two tags name one language.
func Same(a, b string) bool { return Key(a) == Key(b) }

// keys leads from every other code of a language to its ISO 639-2 terminology code.
var keys = func() map[string]string {
	codes := strings.Fields(bibliographic + " " + withdrawn + " " + twoLetter)
	m := make(map[string]string, len(codes)/2)
	for i := 0; i < len(codes); i += 2 {
		m[codes[i]] = codes[i+1]
	}
	return m
}()

// The codes, each followed by the terminology code of its language, from the list the ISO
// 639-2 registration authority publishes
// (https://www.loc.gov/standards/iso639-2/ISO-639-2_utf-8.txt).
const (
	// bibliographic is every language with two ISO 639-2 codes.
	bibliographic = "alb sqi arm hye baq eus bur mya chi zho cze ces dut nld fre fra geo kat ger deu gre ell " +
		"ice isl mac mkd mao mri may msa per fas rum ron slo slk tib bod wel cym"

	// withdrawn is the bibliographic code Croatian and Serbian no longer have, and older files
	// still carry.
	withdrawn = "scr hrv scc srp"

	// twoLetter is every ISO 639-1 code.
	twoLetter = "aa aar ab abk ae ave af afr ak aka am amh an arg ar ara as asm av ava ay aym az aze " +
		"ba bak be bel bg bul bi bis bm bam bn ben bo bod br bre bs bos ca cat ce che ch cha " +
		"co cos cr cre cs ces cu chu cv chv cy cym da dan de deu dv div dz dzo ee ewe el ell " +
		"en eng eo epo es spa et est eu eus fa fas ff ful fi fin fj fij fo fao fr fra fy fry " +
		"ga gle gd gla gl glg gn grn gu guj gv glv ha hau he heb hi hin ho hmo hr hrv ht hat " +
		"hu hun hy hye hz her ia ina id ind ie ile ig ibo ii iii ik ipk io ido is isl it ita " +
		"iu iku ja jpn jv jav ka kat kg kon ki kik kj kua kk kaz kl kal km khm kn kan ko kor " +
		"kr kau ks kas ku kur kv kom kw cor ky kir la lat lb ltz lg lug li lim ln lin lo lao " +
		"lt lit lu lub lv lav mg mlg mh mah mi mri mk mkd ml mal mn mon mr mar ms msa mt mlt " +
		"my mya na nau nb nob nd nde ne nep ng ndo nl nld nn nno no nor nr nbl nv nav ny nya " +
		"oc oci oj oji om orm or ori os oss pa pan pi pli pl pol ps pus pt por qu que rm roh " +
		"rn run ro ron ru rus rw kin sa san sc srd sd snd se sme sg sag si sin sk slk sl slv " +
		"sm smo sn sna so som sq sqi sr srp ss ssw st sot su sun sv swe sw swa ta tam te tel " +
		"tg tgk th tha ti tir tk tuk tl tgl tn tsn to ton tr tur ts tso tt tat tw twi ty tah " +
		"ug uig uk ukr ur urd uz uzb ve ven vi vie vo vol wa wln wo wol xh xho yi yid yo yor " +
		"za zha zh zho zu zul"
)
