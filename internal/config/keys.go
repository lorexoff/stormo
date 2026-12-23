package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// decodeKeys reads a mapping as the decoder does for a struct with unknown
// keys refused, which it stops doing under a custom unmarshaler.
func decodeKeys(n *yaml.Node, typ string, keys map[string]any) error {
	var unknown []string
	seen := map[string]int{} // by line: the last value would win in silence
	for i := 0; i+1 < len(n.Content); i += 2 {
		key := n.Content[i]
		if line, ok := seen[key.Value]; ok {
			unknown = append(unknown, fmt.Sprintf("line %d: mapping key %q already defined at line %d", key.Line, key.Value, line))
			continue
		}
		seen[key.Value] = key.Line
		target, ok := keys[key.Value]
		if !ok {
			unknown = append(unknown, fmt.Sprintf("line %d: field %s not found in type config.%s", key.Line, key.Value, typ))
			continue
		}
		if err := n.Content[i+1].Decode(target); err != nil {
			return err
		}
	}
	if unknown != nil {
		return &yaml.TypeError{Errors: unknown}
	}
	return nil
}

var unknownField = regexp.MustCompile(`field (.+) not found in type config\.(\w+)`)

// suggest names, for each unknown key, the closest one that exists.
func suggest(err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	lines := make([]string, len(te.Errors))
	for i, line := range te.Errors {
		if m := unknownField.FindStringSubmatchIndex(line); m != nil {
			key, typ := line[m[2]:m[3]], line[m[4]:m[5]]
			line = line[:m[0]] + fmt.Sprintf("unknown key %q", key)
			if near := nearest(key, typ); near != "" {
				line += fmt.Sprintf(": did you mean %q?", near)
			} else {
				line += ": remove it"
			}
		}
		lines[i] = line
	}
	return errors.New(strings.Join(lines, "; "))
}

// nearest is the key of the type at most two edits from key.
func nearest(key, typ string) string {
	best, distance := "", 3
	for _, t := range []any{Project{}, Job{}, Needs{}, Suite{}, Snapshot{}, Setup{}, Requirement{}} {
		rt := reflect.TypeOf(t)
		if rt.Name() != typ {
			continue
		}
		for i := range rt.NumField() {
			name, _, _ := strings.Cut(rt.Field(i).Tag.Get("yaml"), ",")
			if d := edits(key, name); name != "-" && d < distance {
				best, distance = name, d
			}
		}
	}
	return best
}

// edits is the Levenshtein distance.
func edits(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		diagonal := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			diagonal, row[j] = row[j], min(row[j]+1, row[j-1]+1, diagonal+cost)
		}
	}
	return row[len(b)]
}
