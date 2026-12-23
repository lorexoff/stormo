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
	b, err := os.ReadFile(m.Path(role))
	if err != nil {
		return ""
	}
	if m.OS != "darwin" {
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "StandardOutput=append:"); ok {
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
		wanted = start.Name.Local == "key" && text == "StandardOutPath"
	}
}
