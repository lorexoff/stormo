package snapshot

import (
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	sha := strings.Repeat("a", 64)
	ok := Manifest{Entries: []Entry{
		{Path: "a/b", SHA256: sha},
		{Path: "a/c", Link: "b"},
		{Path: ".github/.gitignore", SHA256: sha},
		{Path: strings.Repeat("d", 4096), Link: strings.Repeat("b", 4096)},
	}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, entries := range map[string][]Entry{
		"negative size":  {{Path: "a", Size: -1, SHA256: sha}},
		"dot":            {{Path: ".", SHA256: sha}},
		"outside":        {{Path: "../x", SHA256: sha}},
		"absolute":       {{Path: "/x", SHA256: sha}},
		"not clean":      {{Path: "a//b", SHA256: sha}},
		"git":            {{Path: ".git", SHA256: sha}},
		"git folder":     {{Path: "a/.GIT/x", SHA256: sha}},
		"repeated":       {{Path: "a", SHA256: sha}, {Path: "a", SHA256: sha}},
		"also parent":    {{Path: "a", Link: "b"}, {Path: "a/c", SHA256: sha}},
		"escaping link":  {{Path: "a", Link: "../x"}},
		"no hash":        {{Path: "a"}},
		"short hash":     {{Path: "a", SHA256: "ab"}},
		"uppercase hash": {{Path: "a", SHA256: strings.Repeat("A", 64)}},
		"path as hash":   {{Path: "a", SHA256: "../../" + strings.Repeat("a", 58)}},
		"invalid utf-8":  {{Path: "a\xff", SHA256: sha}},
		"invalid target": {{Path: "a", Link: "b\xff"}},
		"long path":      {{Path: strings.Repeat("a", 4097), SHA256: sha}},
		"long target":    {{Path: "a", Link: strings.Repeat("b", 4097)}},
		"long hash":      {{Path: "a", Link: "b", SHA256: strings.Repeat("a", 65)}},
	} {
		if err := (Manifest{Entries: entries}).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
