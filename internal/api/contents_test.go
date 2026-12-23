package api

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// bufSize is that of the buffer a content goes through.
const bufSize = 64 << 10

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func stream(t *testing.T, contents ...[]byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := NewContentWriter(&out)
	for _, c := range contents {
		if err := w.Add(sha(c), int64(len(c)), bytes.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// collect returns the contents that arrived whole.
func collect(r io.Reader) (got [][]byte, err error) { return collectWith(ReadContents, r) }

func collectWith(read func(io.Reader, func(string, io.Reader) error) error, r io.Reader) (got [][]byte, err error) {
	err = read(r, func(want string, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if sha(b) != want {
			return errors.New("hash mismatch")
		}
		got = append(got, b)
		return nil
	})
	return got, err
}

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestContentsComeBackAsSent(t *testing.T) {
	text := bytes.Repeat([]byte("some text that repeats\n"), 10_000)
	contents := [][]byte{text, {}, noise(300_000), []byte("x"), noise(bufSize), noise(bufSize + 1), {}, text[:bufSize+1]}
	raw := stream(t, contents...)
	got, err := collect(bytes.NewReader(raw))
	if err != nil || !slices.EqualFunc(got, contents, bytes.Equal) {
		t.Fatalf("%d contents, %v", len(got), err)
	}
	if got, err = collectWith(ReadContentsAhead, bytes.NewReader(raw)); err != nil || !slices.EqualFunc(got, contents, bytes.Equal) {
		t.Fatalf("read ahead: %d contents, %v", len(got), err)
	}
	if got, err := collect(bytes.NewReader(stream(t))); err != nil || len(got) != 0 {
		t.Fatalf("empty stream: %d contents, %v", len(got), err)
	}
	if n := len(stream(t, text)); n > len(text)/10 {
		t.Errorf("text takes %d bytes of %d", n, len(text))
	}
	if n := len(stream(t, noise(1<<20))); n > 1<<20+1<<10 {
		t.Errorf("noise grew to %d bytes", n)
	}
}

// Every cut is noticed, also between two contents, and leaves whole contents only,
// whether the connection says that it is cut or seems to end well.
func TestCutStreamIsNoticed(t *testing.T) {
	contents := [][]byte{[]byte("one"), noise(bufSize + 10), []byte("three")}
	raw := stream(t, contents...)
	for cut, step := 0, 0; cut < len(raw); cut += step {
		if step = 1; cut > 200 && cut < len(raw)-200 {
			step = 997
		}
		if _, err := collect(bytes.NewReader(raw[:cut])); !errors.Is(err, ErrStream) || errors.Is(err, io.EOF) {
			t.Fatalf("ends at %d of %d: %v", cut, len(raw), err)
		}
		got, err := collect(io.MultiReader(bytes.NewReader(raw[:cut]), broken{}))
		if !errors.Is(err, ErrStream) || errors.Is(err, io.EOF) {
			t.Fatalf("cut at %d of %d: %v", cut, len(raw), err)
		}
		if !slices.EqualFunc(got, contents[:len(got)], bytes.Equal) {
			t.Fatalf("cut at %d: wrong contents", cut)
		}
		ahead, err := collectWith(ReadContentsAhead, io.MultiReader(bytes.NewReader(raw[:cut]), broken{}))
		if !errors.Is(err, ErrStream) || !slices.EqualFunc(got, ahead, bytes.Equal) {
			t.Fatalf("cut at %d, read ahead: %d contents and not %d, %v", cut, len(ahead), len(got), err)
		}
	}
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestDamagedStreamGivesNoWrongContent(t *testing.T) {
	contents := [][]byte{[]byte("one"), noise(bufSize + 10), []byte("three")}
	raw := stream(t, contents...)
	for at := 0; at < len(raw); at += 1 + at/50 {
		b := slices.Clone(raw)
		b[at] ^= 0x55
		got, _ := collect(bytes.NewReader(b)) // some bytes, like the date, mean nothing
		for i := range got {
			if i >= len(contents) || !bytes.Equal(got[i], contents[i]) {
				t.Fatalf("damaged at %d: wrong content", at)
			}
		}
	}
}

func TestStreamLimits(t *testing.T) {
	header := func(size uint64) []byte { return binary.BigEndian.AppendUint64(make([]byte, 32), size) }
	pack := func(parts ...io.Reader) io.Reader {
		r, w := io.Pipe()
		t.Cleanup(func() { r.Close() })
		go func() {
			z, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
			_, err := io.Copy(z, io.MultiReader(parts...))
			w.CloseWithError(errors.Join(err, z.Close()))
		}()
		return r
	}
	skip := func(string, io.Reader) error { return nil }
	for name, r := range map[string]io.Reader{
		"a content too large": pack(bytes.NewReader(header(MaxContent + 1))),
		"a negative size":     pack(bytes.NewReader(header(1 << 63))),
		"too many":            pack(bytes.NewReader(bytes.Repeat(header(0), MaxContents+1))),
	} {
		if err := ReadContents(r, skip); !errors.Is(err, ErrStreamLimit) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Exactly the limit is allowed.
	if err := ReadContents(pack(bytes.NewReader(bytes.Repeat(header(0), MaxContents))), skip); err != nil {
		t.Error(err)
	}
	w := NewContentWriter(io.Discard)
	if w.Limit != MaxStream {
		t.Errorf("limit %d", w.Limit)
	}
	w.size = MaxStream - 1
	if !w.Fits(1) || w.Fits(2) {
		t.Error("wrong room by size")
	}
	if w.size, w.n = 0, MaxContents; w.Fits(0) {
		t.Error("wrong room by number")
	}
}

// A small stream that unpacks to more than the limit stops there: the third
// content is refused from its header, before a byte of it.
func TestBombStopsAtTheLimit(t *testing.T) {
	const size = 8 << 20
	var small bytes.Buffer
	z := gzip.NewWriter(&small)
	for range 3 {
		_, _ = z.Write(binary.BigEndian.AppendUint64(make([]byte, 32), size))
		_, _ = io.Copy(z, io.LimitReader(zeros{}, size))
	}
	if err := z.Close(); err != nil || small.Len() > size/100 {
		t.Fatalf("%d bytes, %v", small.Len(), err)
	}
	var unpacked counter
	unpack, err := gzip.NewReader(&small)
	if err != nil {
		t.Fatal(err)
	}
	err = readContents(unpack, 3*size-1, func(_ string, r io.Reader) error {
		_, err := io.Copy(&unpacked, r)
		return err
	})
	if !errors.Is(err, ErrStreamLimit) || unpacked != 2*size {
		t.Fatalf("unpacked %d bytes, %v", unpacked, err)
	}
}

type counter int64

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestAddChecksTheSize(t *testing.T) {
	for _, declared := range []int64{2, 4, bufSize + 5} {
		w := NewContentWriter(io.Discard)
		if err := w.Add(sha([]byte("abc")), declared, strings.NewReader("abc")); !errors.Is(err, ErrContentSize) {
			t.Errorf("declared %d: %v", declared, err)
		}
	}
	long := strings.Repeat("a", bufSize+100)
	for _, declared := range []int64{bufSize + 99, bufSize + 101} {
		if err := NewContentWriter(io.Discard).Add(sha(nil), declared, strings.NewReader(long)); !errors.Is(err, ErrContentSize) {
			t.Errorf("declared %d: %v", declared, err)
		}
	}
}
