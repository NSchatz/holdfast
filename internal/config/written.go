package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/v2"
	yamlnode "go.yaml.in/yaml/v3"
)

// What a configuration writes and the load would drop or read as something else: a second YAML
// document, a key with no value, a number with a fraction, and a list written as one text.

// oneDocument is koanf's YAML parser with a refusal added. That parser reads the first document
// of a file and says nothing of the rest, so a `dry_run: true` below a second `---` never applied.
type oneDocument struct{ *yaml.YAML }

func (p oneDocument) Unmarshal(b []byte) (map[string]any, error) {
	m, err := p.YAML.Unmarshal(b)
	if err != nil {
		return nil, err
	}
	docs := yamlnode.NewDecoder(bytes.NewReader(b))
	for first := true; ; first = false {
		var doc yamlnode.Node
		if err := docs.Decode(&doc); errors.Is(err, io.EOF) {
			return m, nil
		} else if err != nil {
			return nil, fmt.Errorf("only the first YAML document of a file is read, and what stands below it does not parse: %w. "+
				"Keep the file one document", err)
		}
		if !first && !emptyDocument(doc) {
			return nil, fmt.Errorf("line %d starts a second YAML document, and only the first is read, so nothing below that "+
				"line would apply: remove the `---` there, so that the file is one document", doc.Line)
		}
	}
}

// emptyDocument reports whether doc holds nothing but comments: a file that ends in `---`.
func emptyDocument(doc yamlnode.Node) bool {
	return len(doc.Content) == 1 && doc.Content[0].Tag == "!!null" && doc.Content[0].Value == ""
}

// yamlTexts reads text as a YAML list of texts, each as it is written: 007 stays 007.
func yamlTexts(text string) ([]string, error) {
	docs := yamlnode.NewDecoder(strings.NewReader(text))
	var doc yamlnode.Node
	if err := docs.Decode(&doc); err != nil {
		return nil, err
	}
	list := doc.Content[0]
	if docs.Decode(new(yamlnode.Node)) != io.EOF || list.Kind != yamlnode.SequenceNode {
		return nil, errors.New("it is not one list")
	}
	entries := make([]string, 0, len(list.Content))
	for i, e := range list.Content {
		if e.Kind != yamlnode.ScalarNode {
			return nil, fmt.Errorf("entry %d is not a text", i+1)
		}
		entries = append(entries, e.Value)
	}
	return entries, nil
}

// keyTypes is what each top-level key holds, read off Config's own fields, so a key added there
// is held to checkWritten without a second list to forget.
var keyTypes = func() map[string]reflect.Type {
	types := map[string]reflect.Type{}
	config := reflect.TypeFor[Config]()
	for i := range config.NumField() {
		f := config.Field(i)
		t := f.Type
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		types[f.Tag.Get("yaml")] = t
	}
	return types
}()

// isTextList reports whether key holds a list of texts.
func isTextList(key string) bool { return keyTypes[key] == reflect.TypeFor[[]string]() }

// keyKind is the kind of value key holds, and Invalid for a key only an entry carries.
func keyKind(key string) reflect.Kind {
	if t := keyTypes[key]; t != nil {
		return t.Kind()
	}
	return reflect.Invalid
}

// absentWhenEmpty are the keys that may be written with no value: preserve_mtime and
// x265_open_gop have always read it as the absent key, and Validate refuses library_roots.
var absentWhenEmpty = []string{preserveMtimeKey, x265OpenGOPKey, "library_roots"}

// checkWrittenKeys holds every key the file or the environment carried to checkWritten, in key
// order so the first refusal is the same on every run. The layer that wins is the one checked:
// a value that nothing reads cannot be misread.
func checkWrittenKeys(explicitTop map[string]bool, k, kf, ke *koanf.Koanf, path string) error {
	for _, key := range slices.Sorted(maps.Keys(explicitTop)) {
		raw, where := carriedValue(key, k, kf, ke), path
		if ke.Exists(key) {
			where = envPrefix + strings.ToUpper(key)
		}
		// workers also takes `auto` and has been held to its own check.
		if key == workersKey || raw == nil && slices.Contains(absentWhenEmpty, key) {
			continue
		}
		if err := checkWritten(where, key, raw); err != nil {
			return err
		}
	}
	return nil
}

// checkWritten refuses a value the weakly typed decoder would read as another one: no value at
// all and an empty text become 0, false or an empty list, and 0.5 hours becomes no hours. where
// is the file, the entry of it or the variable that wrote the key.
func checkWritten(where, key string, raw any) error {
	if raw == nil {
		return fmt.Errorf("%s: %s has no value: write one after the colon, or remove the line", where, key)
	}
	text, isText := raw.(string)
	switch kind := keyKind(key); {
	case kind == reflect.Int && !isWholeNumber(raw):
		return fmt.Errorf("%s: %s must be a whole number: %#v is not one. Write it with no fraction and no unit", where, key, raw)
	case (kind == reflect.Float64 || kind == reflect.Bool) && isText && strings.TrimSpace(text) == "":
		return fmt.Errorf("%s: %s is an empty text: write its value, or remove the line", where, key)
	case isTextList(key) && isText:
		return checkOneEntry(where, key+": ", key, text)
	}
	return nil
}

// checkOneEntry refuses a text on a list key that holds a separator: it would be ONE entry, and
// one that matches nothing, so `4K,TV` protected neither folder. spelled is how the key is
// written in front of a value. The commas inside {a,b} belong to a path pattern.
func checkOneEntry(where, spelled, key, text string) error {
	var entries []string
	depth, start := 0, 0
	for i, r := range text + "\n" {
		switch {
		case r == '{' && isFilterKey(key):
			depth++
		case r == '}':
			depth--
		case r == '\n' || r == ',' && depth <= 0:
			entries = append(entries, strconv.Quote(strings.TrimSpace(text[start:i])))
			start = i + 1
		}
	}
	if len(entries) == 1 {
		return nil
	}
	return fmt.Errorf("%s: %s is one text with a comma or a line break in it, which would be read as ONE entry. "+
		"For several entries write %s[%s], and for one entry with that text %s[%s]", where, key,
		spelled, strings.Join(entries, ", "), spelled, strconv.Quote(strings.TrimSpace(text)))
}
