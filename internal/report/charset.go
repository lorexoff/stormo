package report

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// windows1252 are the characters of the bytes from 0x80 to 0x9f. The other
// bytes are the first 256 characters of Unicode, as in Latin-1.
var windows1252 = [32]rune{
	'€', 0x81, '‚', 'ƒ', '„', '…', '†', '‡', 'ˆ', '‰', 'Š', '‹', 'Œ', 0x8d, 'Ž', 0x8f,
	0x90, '‘', '’', '“', '”', '•', '–', '—', '˜', '™', 'š', '›', 'œ', 0x9d, 'ž', 'Ÿ',
}

// charset is the CharsetReader of the decoder. As in browsers, ASCII and Latin-1
// are read as Windows-1252, which only adds characters to them.
func charset(label string, r io.Reader) (io.Reader, error) {
	switch strings.ToLower(label) {
	case "ascii", "us-ascii", "iso-8859-1", "iso_8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		return &latin{r: r}, nil
	}
	return nil, fmt.Errorf("the encoding %q is not supported: write the report in UTF-8", label)
}

// latin turns Windows-1252 into UTF-8.
type latin struct {
	r    io.Reader
	in   [1024]byte
	out  []byte
	left []byte // of out
}

func (l *latin) Read(p []byte) (int, error) {
	if len(l.left) == 0 {
		n, err := l.r.Read(l.in[:])
		if n == 0 {
			return 0, err
		}
		l.out = l.out[:0]
		for _, b := range l.in[:n] {
			c := rune(b)
			if b >= 0x80 && b <= 0x9f {
				c = windows1252[b-0x80]
			}
			l.out = utf8.AppendRune(l.out, c)
		}
		l.left = l.out
	}
	n := copy(p, l.left)
	l.left = l.left[n:]
	return n, nil
}

// printable replaces the control characters that XML forbids, which some
// reporters, such as that of Node, write as they are. A character of UTF-8 never
// holds these bytes, and in place of markup "?" is as wrong as they are.
type printable struct{ r io.Reader }

func (p printable) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	for i, c := range b[:n] {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' {
			b[i] = '?'
		}
	}
	return n, err
}

// readable says what to do about bytes that are not UTF-8.
func readable(err error) error {
	var syntax *xml.SyntaxError
	if errors.As(err, &syntax) && syntax.Msg == "invalid UTF-8" {
		return fmt.Errorf("%w: write the report in UTF-8", err)
	}
	return err
}
