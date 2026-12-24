package service

import (
	"bytes"
	"encoding/xml"
	"os"
	"strings"
)

// Log is where the installed service of a role writes, or "" if its file does
// not say: the file can be that of a service of another Stormo home.
func (m Manager) Log(role string) string {
	return m.read(role, "StandardOutput=append:", "", "StandardOutPath")
}

// Runs is the program that the installed service of a role starts, or "" if its
// file does not say.
func (m Manager) Runs(role string) string {
	// unit refuses a program with a quote: the next one ends it.
	return m.read(role, `ExecStart=:"`, `"`, "ProgramArguments")
}

// read finds a value in the file of a service: in a unit, what follows prefix up
// to end, or the whole line; in a plist, the first string after key.
func (m Manager) read(role, prefix, end, key string) string {
	b, err := os.ReadFile(m.Path(role))
	if err != nil {
		return ""
	}
	if m.OS != "darwin" {
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), prefix); ok {
				if end != "" {
					v, _, _ = strings.Cut(v, end)
				}
				return strings.ReplaceAll(v, "%%", "%")
			}
		}
		return ""
	}
	d := xml.NewDecoder(bytes.NewReader(b))
	wanted := false
	for {
		token, err := d.Token()
		if err != nil {
			return ""
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "key" && start.Name.Local != "string" {
			continue
		}
		var text string
		if err := d.DecodeElement(&text, &start); err != nil {
			return ""
		}
		if wanted {
			return text
		}
		wanted = start.Name.Local == "key" && text == key
	}
}
