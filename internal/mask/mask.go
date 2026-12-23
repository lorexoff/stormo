// Package mask hides secret values in what a job says.
package mask

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/url"
	"slices"
	"strings"
)

const hidden = "***"

type writer struct {
	w      io.Writer
	values [256][][]byte // by their first byte, longest first
	keep   int
	buf    []byte
	// covered is how many bytes at the start of buf belong to a value that
	// has already been replaced.
	covered int
}

// Writer replaces every occurrence of the values with ***, also across chunk
// boundaries and when one value holds or overlaps another. It keeps back
// what can be the start of a value, so Close must be called.
func Writer(w io.Writer, values []string) io.WriteCloser {
	m := &writer{w: w}
	for _, v := range values {
		if v != "" {
			m.values[v[0]] = append(m.values[v[0]], []byte(v))
			m.keep = max(m.keep, len(v)-1)
		}
	}
	for _, same := range m.values {
		slices.SortFunc(same, func(a, b []byte) int { return len(b) - len(a) })
	}
	return m
}

// String is Writer for a whole text.
func String(s string, values []string) string {
	var b strings.Builder
	w := Writer(&b, values)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.String()
}

// flush writes the first n bytes of buf, whose fate no later byte can change.
func (m *writer) flush(n int) error {
	if n <= 0 {
		return nil
	}
	out := make([]byte, 0, n)
	end := m.covered
	// limit: every value with that first byte is tried, a trie if nodes hold hundreds.
	for i := range n {
		for _, v := range m.values[m.buf[i]] {
			if bytes.HasPrefix(m.buf[i:], v) {
				if i >= end {
					out = append(out, hidden...)
				}
				end = max(end, i+len(v))
				break
			}
		}
		if i >= end {
			out = append(out, m.buf[i])
		}
	}
	if _, err := m.w.Write(out); err != nil {
		return err
	}
	m.covered = max(0, end-n)
	m.buf = append(m.buf[:0], m.buf[n:]...)
	return nil
}

func (m *writer) Write(p []byte) (int, error) {
	m.buf = append(m.buf, p...)
	n := max(0, len(m.buf)-m.keep)
	for n < len(m.buf) && !m.starts(m.buf[n:]) {
		n++
	}
	if err := m.flush(n); err != nil {
		return 0, err
	}
	return len(p), nil
}

// starts reports whether more bytes could make a value of b.
func (m *writer) starts(b []byte) bool {
	return slices.ContainsFunc(m.values[b[0]], func(v []byte) bool { return len(v) > len(b) && bytes.HasPrefix(v, b) })
}

func (m *writer) Close() error { return m.flush(len(m.buf)) }

var (
	xmlText      = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	xmlAttribute = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	// What encodeURIComponent of JavaScript writes in another way than QueryEscape.
	component = strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*")
)

// Forms adds to the values what they look like in a URL, in JSON, in XML and,
// each one alone, in Base64.
func Forms(values []string) []string {
	var out []string
	for _, v := range values {
		if v == "" {
			continue
		}
		b := []byte(v)
		var js, x bytes.Buffer
		e := json.NewEncoder(&js)
		e.SetEscapeHTML(false)
		_ = e.Encode(v) // a string and a buffer never fail
		html, _ := json.Marshal(v)
		_ = xml.EscapeText(&x, b)
		query := url.QueryEscape(v)
		out = append(out, v, query, url.PathEscape(v), component.Replace(query),
			js.String()[1:js.Len()-2], string(html[1:len(html)-1]),
			xmlText.Replace(v), xmlAttribute.Replace(v), x.String(),
			// Without the padding, which says nothing.
			base64.RawStdEncoding.EncodeToString(b), base64.RawURLEncoding.EncodeToString(b))
	}
	slices.Sort(out)
	return slices.Compact(out)
}
