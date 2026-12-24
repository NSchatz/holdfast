package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// default_audio_language (docs/profiles.md#stream-selection): a root that does not set it
// digests exactly as it did before the key existed; one that does digests apart, and two
// spellings of one code digest alike.
func TestDefaultAudioLanguage_MovesTheDigestOnlyWhereSet(t *testing.T) {
	base := Profile{Encoder: "cpu", CRF: 22, Preset: "slow", PixelFormat: "auto", ContainerExt: "mkv"}
	eng, upper, jpn := base, base, base
	eng.DefaultAudioLanguage, upper.DefaultAudioLanguage, jpn.DefaultAudioLanguage = "eng", " ENG ", "jpn"
	if got := base.Digest(); got != digestBeforeHWFallback {
		t.Errorf("the unset key's digest = %s, want %s (the pre-key digest)", got, digestBeforeHWFallback)
	}
	if base.Digest() == eng.Digest() {
		t.Error("default_audio_language: eng digests like the unset key")
	}
	if eng.Digest() != upper.Digest() {
		t.Error("default_audio_language: ENG digests apart from eng, which decides every file identically")
	}
	if eng.Digest() == jpn.Digest() {
		t.Error("default_audio_language: eng and jpn digest alike")
	}
	if base.DefaultAudioLanguageCode() != "" || upper.DefaultAudioLanguageCode() != "eng" {
		t.Errorf("DefaultAudioLanguageCode: unset %q, \" ENG \" %q; want \"\" and \"eng\"",
			base.DefaultAudioLanguageCode(), upper.DefaultAudioLanguageCode())
	}
	if len(base.values()) != len(profileKnobs) {
		t.Errorf("%d values rendered for %d knobs", len(base.values()), len(profileKnobs))
	}
}

// A language's two codes decide every file alike, and the digest still tells them apart: it is
// taken over the code as written, so a digest a row carries stays the one its configuration has.
func TestLanguageKeys_ADigestKeepsTheCodeAsWritten(t *testing.T) {
	base := Profile{Encoder: "cpu", CRF: 22, Preset: "slow", PixelFormat: "auto", ContainerExt: "mkv"}
	ger, deu := base, base
	ger.AudioLanguages, ger.SubtitleLanguages, ger.DefaultAudioLanguage = []string{"ger", "ENG"}, []string{"ger"}, "ger"
	deu.AudioLanguages, deu.SubtitleLanguages, deu.DefaultAudioLanguage = []string{"deu", "ENG"}, []string{"deu"}, "deu"
	for name, c := range map[string]struct {
		p    Profile
		want string
	}{"ger": {ger, "eng,ger|ger|ger"}, "deu": {deu, "deu,eng|deu|deu"}} {
		got := strings.Join([]string{renderLanguages(c.p.AudioLanguages), renderLanguages(c.p.SubtitleLanguages),
			renderDefaultAudioLanguage(c.p.DefaultAudioLanguage)}, "|")
		if got != c.want {
			t.Errorf("%s: the digest reads %q, want %q", name, got, c.want)
		}
	}
	if ger.Digest() == deu.Digest() {
		t.Error("two texts digest alike")
	}
}

// Only a list or dropped commentary can leave a track out, which is what `plan` asks before it
// reads a file's streams.
func TestSelectsStreams_OnlyWhereATrackCanBeLeftOut(t *testing.T) {
	no := false
	yes := true
	for name, c := range map[string]struct {
		p    Profile
		want bool
	}{
		"nothing set":        {Profile{}, false},
		"commentary kept":    {Profile{KeepCommentary: &yes, DefaultAudioLanguage: "eng", RemuxOnly: &yes}, false},
		"audio_languages":    {Profile{AudioLanguages: []string{"eng"}}, true},
		"subtitle_languages": {Profile{SubtitleLanguages: []string{"eng"}}, true},
		"commentary dropped": {Profile{KeepCommentary: &no}, true},
	} {
		if got := c.p.SelectsStreams(); got != c.want {
			t.Errorf("%s: SelectsStreams() = %v, want %v", name, got, c.want)
		}
	}
}

// default_audio_language lives where audio_languages lives: a top-level default a root
// inherits, and a root's own value replacing it.
func TestDefaultAudioLanguage_IsARootKnobWithATopLevelDefault(t *testing.T) {
	state := t.TempDir()
	a, b, c := filepath.Join(state, "a"), filepath.Join(state, "b"), filepath.Join(state, "c")
	cfg := loadYAML(t, "state_dir: "+state+"\ndefault_audio_language: jpn\nlibrary_roots:\n  - "+a+"\n"+
		"  - path: "+b+"\n    default_audio_language: ENG\n"+
		"  - path: "+c+"\n    default_audio_language: \"\"\n")
	want := map[string]string{a: "jpn", b: "eng", c: ""}
	for _, r := range cfg.RootProfiles() {
		if got := r.Profile.DefaultAudioLanguageCode(); got != want[r.Clean] {
			t.Errorf("root %s: default_audio_language resolves to %q, want %q", r.Clean, got, want[r.Clean])
		}
	}
	unset := loadYAML(t, "state_dir: "+state+"\nlibrary_roots:\n  - "+a+"\n")
	if got := unset.RootProfiles()[0].Profile.DefaultAudioLanguageCode(); got != "" {
		t.Errorf("an unset default_audio_language resolves to %q, want \"\"", got)
	}
}

// A value that is not a language code is refused at start, at the top level and in a root,
// with a typed error naming the key and the value.
func TestDefaultAudioLanguage_RefusesAMalformedCode(t *testing.T) {
	state, a := t.TempDir(), t.TempDir()
	for _, bad := range []string{"en", "english", "e1g", "eng,jpn", "e n"} {
		for where, cfg := range map[string]string{
			"top level": "state_dir: " + state + "\ndefault_audio_language: \"" + bad + "\"\nlibrary_roots:\n  - " + a + "\n",
			"a root":    "state_dir: " + state + "\nlibrary_roots:\n  - path: " + a + "\n    default_audio_language: \"" + bad + "\"\n",
		} {
			_, err := loadValidated(t, cfg)
			if err == nil {
				t.Errorf("%s: default_audio_language %q was accepted", where, bad)
				continue
			}
			var lce *LanguageCodeError
			if !errors.As(err, &lce) || lce.Key != "default_audio_language" || lce.Value != bad {
				t.Errorf("%s: %q refused with %v (%T), want a *LanguageCodeError naming the key and the value",
					where, bad, err, err)
			}
			if !strings.Contains(err.Error(), "default_audio_language") {
				t.Errorf("%s: the refusal does not name the key: %v", where, err)
			}
		}
	}
	for _, good := range []string{"eng", "JPN", " fre "} {
		if _, err := loadValidated(t, "state_dir: "+state+"\ndefault_audio_language: \""+good+"\"\nlibrary_roots:\n  - "+a+"\n"); err != nil {
			t.Errorf("default_audio_language %q was refused: %v", good, err)
		}
	}
}
