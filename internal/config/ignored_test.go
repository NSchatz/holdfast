package config

// A configuration that holdfast would partly ignore does not load: this tool replaces originals,
// so a setting that is not in force has to be said before the first file and not after.
//
// The tables are read off the keys where they can be, so a key added later is held to the rule.

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// refused loads yaml, wants a refusal, and wants each of these in it.
func refused(t *testing.T, yaml string, want ...string) string {
	t.Helper()
	_, err := load(t, yaml)
	if err == nil {
		t.Fatalf("this loaded, want a refusal:\n%s", yaml)
	}
	mentions(t, err.Error(), want...)
	return err.Error()
}

func TestLoad_RefusesASecondYAMLDocument(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"settings below a separator", "crf: 20\n---\n# safety first\ndry_run: true\n", "line 2 "},
		{"in a file that opens with one", "---\n# what to scan\ncrf: 20\n\n---\ndry_run: true\n", "line 5 "},
		{"below an end marker", "crf: 20\n...\ndry_run: true\n", "line 2: "},
		{"below an empty first one", "---\n---\ndry_run: true\n", "line 2 "},
		{"below an empty second one", "crf: 20\n---\n---\ndry_run: true\n", "line 3 "},
		{"one that does not parse", "crf: 20\n---\ndry_run: [\n", "line 3: "},
	} {
		t.Run(tc.name, func(t *testing.T) { refused(t, tc.yaml, "document", tc.want) })
	}
	for _, yaml := range []string{
		"---\ncrf: 20\n", "# a comment\n---\ncrf: 20\n", "crf: 20\n---\n", "crf: 20\n---\n# only a comment\n", "crf: 20\n...\n",
	} {
		if c := loadYAML(t, yaml); c.CRF != 20 {
			t.Errorf("%q loaded crf %d, want 20", yaml, c.CRF)
		}
	}
}

// TestLoad_RefusesAKeyWithNoValue: the decoder reads `crf:` as 0, a quality nobody wrote.
func TestLoad_RefusesAKeyWithNoValue(t *testing.T) {
	kept := []string{preserveMtimeKey, x265OpenGOPKey, "library_roots"}
	for key := range knownKeys {
		if slices.Contains(kept, key) {
			loadYAML(t, key+":\n")
			continue
		}
		refused(t, key+":\n", key)
	}
	for _, key := range []string{"crf", "min_vmaf", "vmaf_enable", "encoder", "quality", "exclude_paths",
		"encode_profiles", "plex_path_map", "server_auth_token", playabilitySegmentsKey} {
		refused(t, key+":\n", key+" has no value", "remove the line")
	}
	for _, key := range []string{"match", "crf", "encoder"} {
		refused(t, "encode_profiles:\n  - name: a\n    "+key+":\n", "encode_profiles[0]", key+" has no value")
	}
	// Nothing reads the file's empty key when the environment sets it.
	t.Setenv("HOLDFAST_CRF", "21")
	if c := loadYAML(t, "crf:\n"); c.CRF != 21 {
		t.Errorf("HOLDFAST_CRF=21 over an empty crf loaded %d", c.CRF)
	}
}

// TestLoad_ADeliberateEmptyValueLoads: the keys whose documentation gives an empty text or an
// empty list a meaning keep it.
func TestLoad_ADeliberateEmptyValueLoads(t *testing.T) {
	loadYAML(t, "scratch_dir: \"\"\nrun_window: \"\"\nnotify_url: \"\"\nserver_auth_token: \"\"\ntautulli_url: \"\"\n"+
		"exclude_paths: []\naudio_languages: []\nencode_profiles: []\nquality: {}\n")
}

// TestLoad_RefusesAnEmptyNumberOrSwitch: the decoder reads an empty text on one as 0 or false.
func TestLoad_RefusesAnEmptyNumberOrSwitch(t *testing.T) {
	for _, key := range []string{"crf", "undo_window_hours", "min_vmaf", "duration_tolerance_sec", "dry_run",
		"skip_hardlinked", "vmaf_enable"} {
		refused(t, key+": \"\"\n", key)
		refused(t, key+": \" \"\n", key)
	}
}

// TestLoad_RefusesAFractionOnEveryWholeNumberKey: the decoder reads undo_window_hours: 0.5 as 0,
// which closes the window it was meant to open.
func TestLoad_RefusesAFractionOnEveryWholeNumberKey(t *testing.T) {
	var whole []string
	for _, f := range reflect.VisibleFields(reflect.TypeFor[Config]()) {
		if k := f.Type.Kind(); k == reflect.Int || k == reflect.Pointer && f.Type.Elem().Kind() == reflect.Int {
			whole = append(whole, f.Tag.Get("yaml"))
		}
	}
	if len(whole) < 30 || !slices.Contains(whole, "undo_window_hours") || !slices.Contains(whole, playabilityColdStartsKey) {
		t.Fatalf("Config's whole-number keys were not found: %q", whole)
	}
	for _, key := range whole {
		refused(t, key+": 1.5\n", key, "1.5")
	}
	refused(t, "undo_window_hours: 0.5\n", "undo_window_hours must be a whole number", "0.5", "config.yaml")
	refused(t, "undo_window_hours: 48h\n", "undo_window_hours must be a whole number", "48h", "no unit")
	refused(t, "library_roots:\n  - path: /media/tv\n    crf: 20.5\n", "library_roots[0]", "/media/tv", "crf must be a whole number", "20.5")
	refused(t, "encode_profiles:\n  - crf: 22.9\n", "encode_profiles[0]", "crf must be a whole number", "22.9")
	for _, written := range []string{"48", "48.0", `"48"`} {
		if c := loadYAML(t, "undo_window_hours: "+written+"\n"); c.UndoWindowHours != 48 {
			t.Errorf("undo_window_hours: %s loaded %d, want 48", written, c.UndoWindowHours)
		}
	}
	t.Setenv("HOLDFAST_UNDO_WINDOW_HOURS", "0.5")
	refused(t, "undo_window_hours: 48\n", "HOLDFAST_UNDO_WINDOW_HOURS", "undo_window_hours must be a whole number", "0.5")
}

// TestLoad_RefusesAKeyWrittenWithADot: quality.nvenc is how the documentation NAMES the entry,
// and written so in the file it is a key that nothing reads.
func TestLoad_RefusesAKeyWrittenWithADot(t *testing.T) {
	refused(t, "quality.nvenc: 24\n", `unknown config key "quality.nvenc"`, "nearest key is quality")
	refused(t, "dry_run.x: true\n", `unknown config key "dry_run.x"`)
	refused(t, "dryrun: true\n", `unknown config key "dryrun"`, "typo", "nearest key is dry_run")
	refused(t, "DRY_RUN: true\n", `unknown config key "DRY_RUN"`, "nearest key is dry_run")
}

func TestEnvironment_RefusesANameNothingReads(t *testing.T) {
	const value = "value-that-is-not-repeated"
	for name, nearest := range map[string]string{
		"HOLDFAST_DRYRUN":        "HOLDFAST_DRY_RUN",
		"HOLDFAST_UNDO_WINDOW":   "HOLDFAST_UNDO_WINDOW_HOURS",
		"HOLDFAST_LIBRARY_ROOT":  "HOLDFAST_LIBRARY_ROOTS",
		"HOLDFAST_SERVER_TOKEN":  "HOLDFAST_SERVER_AUTH_TOKEN",
		"HOLDFAST_FFMPEG_PATH":   "HOLDFAST_FFMPEG",
		"HOLDFAST_QUALTY_NVENC":  "HOLDFAST_QUALITY_NVENC",
		"HOLDFAST_WORKER":        "HOLDFAST_WORKERS",
		"HOLDFAST_EXCLUDE_PATH":  "HOLDFAST_EXCLUDE_PATHS",
		"HOLDFAST_SCAN_INTERVAL": "HOLDFAST_SCAN_INTERVAL_SEC",
	} {
		for _, v := range []string{value, ""} {
			t.Run(name+"="+v, func(t *testing.T) {
				t.Setenv(name, v)
				got := refused(t, "crf: 20\n", name, "typo")
				if !strings.HasSuffix(got, " "+nearest) {
					t.Errorf("the nearest name to %s is %s, and the refusal says: %s", name, nearest, got)
				}
				if strings.Contains(got, value) {
					t.Errorf("the refusal repeats the value: %s", got)
				}
			})
		}
	}
}

// TestEnvironment_ReadsTheNamesThatAreNotKeys: the tools' names, a script's, and what Kubernetes
// puts into a pod beside a Service called holdfast.
func TestEnvironment_ReadsTheNamesThatAreNotKeys(t *testing.T) {
	names := map[string]string{
		"HOLDFAST_SERVICE_HOST":              "10.0.0.11",
		"HOLDFAST_SERVICE_PORT":              "8080",
		"HOLDFAST_SERVICE_PORT_HTTP":         "8080",
		"HOLDFAST_PORT":                      "tcp://10.0.0.11:8080",
		"HOLDFAST_PORT_8080_TCP":             "tcp://10.0.0.11:8080",
		"HOLDFAST_PORT_8080_TCP_PROTO":       "tcp",
		"HOLDFAST_PORT_8080_TCP_PORT":        "8080",
		"HOLDFAST_PORT_8080_TCP_ADDR":        "10.0.0.11",
		"HOLDFAST_WEB_PORT":                  "udp://10.0.0.11:8080",
		"HOLDFAST_WEB_SERVICE_PORT_WEB_PLUS": "8080",
	}
	for name := range otherVariables {
		names[name] = "/usr/bin/true"
	}
	for name, value := range names {
		t.Setenv(name, value)
	}
	if c := loadYAML(t, "crf: 20\n"); c.CRF != 20 {
		t.Errorf("crf = %d, want 20", c.CRF)
	}
	t.Setenv("HOLDFAST_PORT", "8080")
	refused(t, "crf: 20\n", "HOLDFAST_PORT ")
}

// TestOtherVariables_AreReadInThisRepository: a name nothing reads any more is a typing error
// again. cmd/holdfast's tests hold the other direction, that no name in use is missing here.
func TestOtherVariables_AreReadInThisRepository(t *testing.T) {
	unread := maps.Clone(otherVariables)
	for _, dir := range []string{"cmd", "internal", "scripts"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "environment.go" ||
				filepath.Ext(path) != ".go" && filepath.Ext(path) != ".sh" {
				return err
			}
			b, err := os.ReadFile(path)
			for name := range unread {
				if strings.Contains(string(b), name) {
					delete(unread, name)
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(unread) > 0 {
		t.Errorf("nothing in cmd, internal or scripts reads these, so take them out of otherVariables: %v", unread)
	}
}

// TestEnvironment_RefusesAnEmptyVariable for every key but the credentials: an empty
// HOLDFAST_DRY_RUN would switch dry_run off over a file that says true.
func TestEnvironment_RefusesAnEmptyVariable(t *testing.T) {
	const file = "dry_run: true\nundo_window_hours: 48\n"
	for key := range knownKeys {
		name := "HOLDFAST_" + strings.ToUpper(key)
		for _, empty := range []string{"", " ", `""`, "''"} {
			t.Run(name+"="+empty, func(t *testing.T) {
				t.Setenv(name, empty)
				switch {
				case slices.Contains(SecretBearingKeys, key):
					if empty == "" {
						loadYAML(t, file)
					}
				case strings.HasSuffix(key, "_path_map"):
					refused(t, file, name, key)
				default:
					refused(t, file, name, key, "remove it or give it a value")
				}
			})
		}
	}
	t.Setenv("HOLDFAST_QUALITY_NVENC", "")
	refused(t, file, "HOLDFAST_QUALITY_NVENC", "remove it or give it a value")
}

// TestEnvironment_AnEmptyCredentialStillClearsTheFile: the rule docker-compose.yml describes.
func TestEnvironment_AnEmptyCredentialStillClearsTheFile(t *testing.T) {
	t.Setenv("HOLDFAST_SERVER_AUTH_TOKEN", "")
	c := loadYAML(t, "server_auth_token: file:/run/secrets/token\nserver_read_token: file:/run/secrets/read\n")
	if c.ServerAuthToken != "" || c.ServerReadToken != "file:/run/secrets/read" {
		t.Errorf("control token %q and read token %q, want the first cleared and the second kept", c.ServerAuthToken, c.ServerReadToken)
	}
}

func TestEnvironment_AListIsBracketedOrOneEntry(t *testing.T) {
	const name = "HOLDFAST_EXCLUDE_PATHS"
	for value, want := range map[string][]string{
		`["4K", "TV"]`:            {"4K", "TV"},
		`[4K, TV]`:                {"4K", "TV"},
		` [ "4K" ] `:              {"4K"},
		"[\"4K\",\n \"TV\"]\n":    {"4K", "TV"},
		`["4K,TV"]`:               {"4K,TV"},
		`["[A-M]"]`:               {"[A-M]"},
		`[007, null, 1.50]`:       {"007", "null", "1.50"},
		`[]`:                      {},
		`4K`:                      {"4K"},
		`Old films`:               {"Old films"},
		`**/{Extras,Trailers}`:    {"**/{Extras,Trailers}"},
		`**/{Extras,{A,B}}/[0-9]`: {"**/{Extras,{A,B}}/[0-9]"},
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(name, value)
			if c := loadYAML(t, "exclude_paths: [\"Kids\"]\n"); !slices.Equal(c.ExcludePaths, want) {
				t.Errorf("%s=%s is %q, want %q", name, value, c.ExcludePaths, want)
			}
		})
	}
	for value, want := range map[string][]string{
		`4K,TV`:               {`HOLDFAST_EXCLUDE_PATHS=["4K", "TV"]`, `HOLDFAST_EXCLUDE_PATHS=["4K,TV"]`},
		"4K\nTV":              {`HOLDFAST_EXCLUDE_PATHS=["4K", "TV"]`, `HOLDFAST_EXCLUDE_PATHS=["4K\nTV"]`},
		`{a,b}, c`:            {`HOLDFAST_EXCLUDE_PATHS=["{a,b}", "c"]`, `HOLDFAST_EXCLUDE_PATHS=["{a,b}, c"]`},
		`[A-M]`:               {`HOLDFAST_EXCLUDE_PATHS=["A-M"]`, `HOLDFAST_EXCLUDE_PATHS=["[A-M]"]`},
		`["4K", "TV]`:         {"in quotes"},
		`["4K", {a: b}]`:      {"entry 2", "in quotes"},
		`[4K]/[TV]`:           {"in quotes"},
		`"4K"`:                {"part of the value"},
		`'["4K", "TV"]'`:      {"part of the value"},
		"[\"4K\"]\n---\n[TV]": {"in quotes"},
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(name, value)
			refused(t, "crf: 20\n", append(want, name)...)
		})
	}
	// A brace is a path pattern's, and means nothing on another list.
	t.Setenv(name, "4K")
	t.Setenv("HOLDFAST_VIDEO_EXTS", "{mkv,mp4}")
	refused(t, "crf: 20\n", "HOLDFAST_VIDEO_EXTS")
}

// TestEnvironment_EveryListKeyReadsBrackets, so a key added with a list is read the same way.
func TestEnvironment_EveryListKeyReadsBrackets(t *testing.T) {
	lists := []string{"library_roots", "exclude_paths", "include_paths", "audio_languages", "subtitle_languages",
		"video_exts", "allow_non_local"}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[Config]()) {
		if key := f.Tag.Get("yaml"); f.Type == reflect.TypeFor[[]string]() && !slices.Contains(lists, key) {
			t.Errorf("%s holds a list and has no row here", key)
		}
	}
	for _, key := range lists {
		t.Run(key, func(t *testing.T) {
			name := "HOLDFAST_" + strings.ToUpper(key)
			want := []string{"/eng", "/ger"}
			if strings.HasSuffix(key, "_languages") || key == "video_exts" {
				want = []string{"eng", "ger"}
			}
			t.Setenv(name, "["+strings.Join(want, ", ")+"]")
			c := loadYAML(t, "crf: 20\n")
			var got []string
			for _, f := range reflect.VisibleFields(reflect.TypeFor[Config]()) {
				if f.Tag.Get("yaml") == key {
					got = reflect.ValueOf(*c).FieldByIndex(f.Index).Interface().([]string)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s is %q, want %q", name, got, want)
			}
			t.Setenv(name, strings.Join(want, ","))
			refused(t, "crf: 20\n", name+`=["`+want[0]+`", "`+want[1]+`"]`)
		})
	}
}

// TestLoad_RefusesAListWrittenAsOneText: the same mistake in the file.
func TestLoad_RefusesAListWrittenAsOneText(t *testing.T) {
	refused(t, "exclude_paths: 4K,TV\n", `exclude_paths: ["4K", "TV"]`, `exclude_paths: ["4K,TV"]`)
	refused(t, "library_roots:\n  - path: /media\n    exclude_paths: 4K,TV\n", "library_roots[0]", `["4K", "TV"]`)
	if c := loadYAML(t, "exclude_paths: \"**/{Extras,Trailers}\"\ninclude_paths: 4K\nvideo_exts: mkv\n"); !slices.Equal(c.ExcludePaths,
		[]string{"**/{Extras,Trailers}"}) || !slices.Equal(c.IncludePaths, []string{"4K"}) || !slices.Equal(c.VideoExts, []string{"mkv"}) {
		t.Errorf("one text on a list key is one entry: %q %q %q", c.ExcludePaths, c.IncludePaths, c.VideoExts)
	}
	if c := loadYAML(t, "exclude_paths: [\"4K,TV\"]\n"); !slices.Equal(c.ExcludePaths, []string{"4K,TV"}) {
		t.Errorf("an entry with a comma in a written list is that entry: %q", c.ExcludePaths)
	}
}

// TestKeyTypes_CoversEveryKey: a key that no field of Config holds would be checked by nothing.
func TestKeyTypes_CoversEveryKey(t *testing.T) {
	for _, key := range slices.Sorted(maps.Keys(knownKeys)) {
		if keyTypes[key] == nil {
			t.Errorf("%s is a known key and no field of Config carries it", key)
		}
	}
}
