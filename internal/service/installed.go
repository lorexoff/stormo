package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"strings"
)

// Log is where the installed service of a role writes, or "" if its file does
// not say: the file can be that of a service of another Stormo home.
func (m Manager) Log(role string) string {
	if m.OS != "darwin" {
		return strings.ReplaceAll(m.line(role, "StandardOutput=append:"), "%%", "%")
	}
	if v := m.texts(role, "StandardOutPath"); len(v) > 0 {
		return v[0]
	}
	return ""
}

// Runs is the program that the installed service of a role starts, or "" if its
// file does not say.
func (m Manager) Runs(role string) string {
	if words, _ := m.command(role); len(words) > 0 {
		return words[0]
	}
	return ""
}

// Args are those of Spec for the installed service of a role. ok is false if its
// file does not say them as this package writes them.
func (m Manager) Args(role string) (args []string, ok bool) {
	words, whole := m.command(role)
	if !whole || len(words) < 2 || words[1] != role {
		return nil, false
	}
	return words[2:], true
}

// command is what the service starts, up to the first word that this package did
// not write.
func (m Manager) command(role string) (words []string, whole bool) {
	if m.OS == "darwin" {
		return m.texts(role, "ProgramArguments"), true
	}
	for rest := m.line(role, "ExecStart=:"); rest != ""; {
		word, after, ok := cutWord(rest)
		if !ok {
			return words, false
		}
		words, rest = append(words, word), strings.TrimPrefix(after, " ")
	}
	return words, true
}

// cutWord takes the first word that unitWord wrote.
func cutWord(s string) (word, rest string, ok bool) {
	s, quoted := strings.CutPrefix(s, `"`)
	if !quoted {
		return "", "", false
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			return b.String(), s[i+1:], true
		}
		if c == '\\' || c == '%' {
			i++
			if i == len(s) || s[i] != c && (c == '%' || s[i] != '"') {
				return "", "", false
			}
		}
		b.WriteByte(s[i])
	}
	return "", "", false
}

// line is what follows prefix in a unit.
func (m Manager) line(role, prefix string) string {
	b, _ := os.ReadFile(m.Path(role))
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), prefix); ok {
			return v
		}
	}
	return ""
}

// texts are those between a key of a plist and the next one.
func (m Manager) texts(role, key string) (all []string) {
	b, _ := os.ReadFile(m.Path(role))
	d := xml.NewDecoder(bytes.NewReader(b))
	wanted := false
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			return all
		}
		if err != nil {
			return nil
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "key" && start.Name.Local != "string" {
			continue
		}
		var text string
		if err := d.DecodeElement(&text, &start); err != nil {
			return nil
		}
		switch {
		case start.Name.Local == "string" && wanted:
			all = append(all, text)
		case start.Name.Local == "key" && wanted:
			return all
		case start.Name.Local == "key":
			wanted = text == key
		}
	}
}
