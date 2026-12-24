package config

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/NSchatz/holdfast/internal/encoder"
)

// The environment layer: which HOLDFAST_* variables are read, and which stop the load because
// they would set nothing, or something nobody wrote.

// otherVariables are the HOLDFAST_* names this repository reads that are not configuration keys,
// and whether holdfast itself reads the name (a script of this repository does otherwise). A name
// that is neither here nor a key is a typing error.
var otherVariables = map[string]bool{
	"HOLDFAST_FFMPEG":           true,
	"HOLDFAST_FFPROBE":          true,
	"HOLDFAST_DOVI_TOOL":        true,
	"HOLDFAST_HDR10PLUS_TOOL":   true,
	"HOLDFAST_CGROUP_ROOT":      true,
	"HOLDFAST_MUTATION_SCRATCH": false,
	"HOLDFAST_RELEASE_NO_PUSH":  false,
}

// serviceVariable and serviceAddress are the names and the value Kubernetes puts into every pod
// beside a Service called holdfast or holdfast-something. Nobody wrote them, so a pod they are
// in must start. A name that only ends in _PORT is one when it holds such an address.
var (
	serviceVariable = regexp.MustCompile(`_SERVICE_HOST$|_SERVICE_PORT(_[A-Z0-9_]+)?$|_PORT_[0-9]+_(TCP|UDP|SCTP)(_(PROTO|PORT|ADDR))?$`)
	serviceAddress  = regexp.MustCompile(`^(tcp|udp|sctp)://`)
)

func fromKubernetes(name, value string) bool {
	return serviceVariable.MatchString(name) ||
		strings.HasSuffix(name, "_PORT") && serviceAddress.MatchString(value)
}

// environmentValues is what each configuration variable in environ sets, by its name: its text,
// or the entries of a list key written in [brackets]. It refuses a name that is no key, an empty
// value, and a list that would be read as one entry, in name order so the first refusal is the
// same on every run.
func environmentValues(environ []string) (map[string]any, error) {
	values := map[string]any{}
	for _, entry := range slices.Sorted(slices.Values(environ)) {
		name, value, _ := strings.Cut(entry, "=")
		if _, other := otherVariables[name]; other || !strings.HasPrefix(name, envPrefix) || fromKubernetes(name, value) {
			continue
		}
		key := topLevelKey(envKey(name))
		var sets any = value
		switch {
		case key == rulesKey, key == priorityKey, isWatchKey(key), slices.Contains(pathMapKeys, key):
			// Load refuses these and says where they are written instead.
		case !knownKeys[key]:
			return nil, fmt.Errorf("unknown config key %q in the environment (typo?): %s sets nothing. The nearest name is %s",
				key, name, nearestVariable(name))
		case slices.Contains(SecretBearingKeys, key):
			// Read as written: an empty one clears the reference in the file (docker-compose.yml).
		case strings.Trim(value, "\"' \t\r\n") == "":
			return nil, fmt.Errorf("%s is set and empty: remove it or give it a value, because an empty one would replace "+
				"the %s of the config file. In a compose file `- %s=${%s:-}` sets it empty when nothing provides one, and "+
				"`- %s` leaves it out", name, key, name, name, name)
		case inQuotes(value):
			return nil, fmt.Errorf("%s: %s is in quotes, and here they are part of the value: a compose line `- NAME=\"value\"` "+
				"and `docker run --env-file` keep them. Write the value without them", name, key)
		case isTextList(key):
			list, err := variableList(name, key, value)
			if err != nil {
				return nil, err
			}
			sets = list
		}
		values[name] = sets
	}
	return values, nil
}

// inQuotes reports whether value begins and ends with the same quote.
func inQuotes(value string) bool {
	v := strings.TrimSpace(value)
	return len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0]
}

// variableList reads a list key's variable: the entries of a YAML list in [brackets], and one
// entry otherwise.
func variableList(name, key, value string) (any, error) {
	text := strings.TrimSpace(value)
	if !strings.HasPrefix(text, "[") || !strings.HasSuffix(text, "]") {
		if err := checkOneEntry(name, name+"=", key, value); err != nil {
			return nil, err
		}
		return value, nil
	}
	entries, err := yamlTexts(text)
	if err != nil {
		return nil, fmt.Errorf("%s is in [brackets] and is not a YAML list of texts (%w): put each entry in quotes, "+
			`as in %s=["4K", "TV"]`, name, err, name)
	}
	// [A-M] is a set of letters in a path pattern and one name in a YAML list.
	if inner := strings.TrimSpace(text[1 : len(text)-1]); isFilterKey(key) && len(entries) == 1 && inner == entries[0] {
		return nil, fmt.Errorf("%s=%s reads as a list and as a path pattern: write %s=[%s] for the list with that one "+
			"entry, or %s=[%s] for the pattern", name, text, name, strconv.Quote(inner), name, strconv.Quote(text))
	}
	return entries, nil
}

// nearestVariable is the name holdfast reads that is closest to a variable it does not.
func nearestVariable(name string) string {
	var names []string
	for key := range knownKeys {
		names = append(names, envPrefix+strings.ToUpper(key))
	}
	for _, key := range encoder.QualityKeys() {
		names = append(names, envPrefix+strings.ToUpper(qualityEnvPrefix+key))
	}
	for other, binary := range otherVariables {
		if binary {
			names = append(names, other)
		}
	}
	return nearestName(strings.ToUpper(name), names)
}

// nearestName is the candidate closest to what was written, the first in the alphabet of two
// that are as close. A letter the candidate does not have counts three times one that was left
// out, because a name is cut short more often than it is mixed up: undo_window is
// undo_window_hours, and not run_window.
func nearestName(written string, candidates []string) string {
	nearest, least := "", 0
	for _, c := range slices.Sorted(slices.Values(candidates)) {
		both := lettersInBoth(written, c)
		if far := 3*(len(written)-both) + len(c) - both; nearest == "" || far < least {
			nearest, least = c, far
		}
	}
	return nearest
}

// lettersInBoth is how many letters a and b have in common, in the same order.
func lettersInBoth(a, b string) int {
	above := make([]int, len(b)+1)
	for i := range len(a) {
		row := make([]int, len(b)+1)
		for j := range len(b) {
			row[j+1] = max(above[j+1], row[j])
			if a[i] == b[j] {
				row[j+1] = above[j] + 1
			}
		}
		above = row
	}
	return above[len(b)]
}
