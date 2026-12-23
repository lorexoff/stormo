package api

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// A stream of contents is a gzip file. Unpacked, it holds for each content its
// SHA-256 (32 bytes), its length (8 bytes, big endian) and its bytes. What a
// stream has no room for goes into the next one. Whoever reads it checks the
// hashes, and keeps what arrived before an interruption.
const (
	MaxContents      = 10_000  // in a stream
	MaxContent       = 2 << 30 // bytes
	MaxStream        = 4 << 30 // bytes of contents, unpacked
	MaxStreamRequest = MaxStream + 16<<20

	contentHeader = 32 + 8
	aheadSize     = 256 << 10
)

var (
	// ErrStream means that a stream of contents is cut or damaged.
	ErrStream = errors.New("the contents did not arrive in full")
	// ErrStreamLimit means that a stream holds more than it may.
	ErrStreamLimit = errors.New("too many or too large contents in a stream")
	// ErrContentSize means that a content to send is not as long as declared.
	ErrContentSize = errors.New("the size is not the declared one")
)

// ContentsRequest asks for contents of a snapshot, which must be that of a job
// of the node. They come in this order.
type ContentsRequest struct {
	Snapshot string   `json:"snapshot"`
	SHA256   []string `json:"sha256"`
}

// ContentWriter writes a stream of contents.
type ContentWriter struct {
	// Limit is how many bytes of contents fit, MaxStream or less.
	Limit int64

	out  *bufio.Writer
	z    *gzip.Writer
	buf  []byte
	n    int
	size int64
}

// NewContentWriter returns a writer to close after the last content.
func NewContentWriter(w io.Writer) *ContentWriter {
	c := &ContentWriter{Limit: MaxStream, out: bufio.NewWriterSize(w, 64<<10), buf: make([]byte, 64<<10)}
	// The fastest level leaves what does not compress as it is, at no cost.
	c.z, _ = gzip.NewWriterLevel(c.out, gzip.BestSpeed) // the level exists
	return c
}

// Fits reports whether a content of that size has room in this stream.
func (c *ContentWriter) Fits(size int64) bool { return c.n < MaxContents && c.size+size <= c.Limit }

// Add writes a content, which r must give in exactly size bytes.
func (c *ContentWriter) Add(sha string, size int64, r io.Reader) error {
	header := make([]byte, 32, contentHeader)
	if n, err := hex.Decode(header, []byte(sha)); err != nil || n != 32 {
		return fmt.Errorf("not a SHA-256: %q", sha)
	}
	if size < 0 || size > MaxContent || !c.Fits(size) {
		return ErrStreamLimit
	}
	c.n++
	c.size += size
	if _, err := c.z.Write(binary.BigEndian.AppendUint64(header, uint64(size))); err != nil { //nolint:gosec // G115: checked above
		return err
	}
	// The plain Writer keeps io.CopyBuffer to the buffer.
	n, err := io.CopyBuffer(struct{ io.Writer }{c.z}, io.LimitReader(r, size), c.buf)
	if err != nil {
		return err
	}
	if extra, err := r.Read(c.buf[:1]); n != size || extra > 0 {
		return ErrContentSize
	} else if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Close ends the stream, not the writer below it.
func (c *ContentWriter) Close() error { return errors.Join(c.z.Close(), c.out.Flush()) }

// ReadContents calls each for every content of a stream. The reader it gets ends
// with the content; its hash is for each to check. A failure of the stream comes
// back as ErrStream or ErrStreamLimit, whatever each made of it.
func ReadContents(r io.Reader, each func(sha string, r io.Reader) error) error {
	z, err := gzip.NewReader(r)
	if err != nil {
		return streamError(err)
	}
	return readContents(z, MaxStream, each)
}

// ReadContentsAhead is ReadContents that unpacks the next bytes while each is at
// work. It may still be reading r when it returns an error: close r then.
func ReadContentsAhead(r io.Reader, each func(sha string, r io.Reader) error) error {
	z, err := gzip.NewReader(r)
	if err != nil {
		return streamError(err)
	}
	out, in := io.Pipe()
	defer func() { _ = out.Close() }()
	go func() {
		_, err := io.CopyBuffer(in, z, make([]byte, aheadSize)) //nolint:gosec // G110: readContents has the limits
		_ = in.CloseWithError(err)
	}()
	return readContents(bufio.NewReaderSize(out, aheadSize), MaxStream, each)
}

func readContents(z io.Reader, limit int64, each func(sha string, r io.Reader) error) error {
	header := make([]byte, contentHeader)
	var total int64
	for n := 0; ; n++ {
		if _, err := io.ReadFull(z, header); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return streamError(err)
		}
		size := binary.BigEndian.Uint64(header[32:])
		if n == MaxContents || size > MaxContent || total+int64(size) > limit {
			return ErrStreamLimit
		}
		total += int64(size)
		c := &contentReader{r: z, left: int64(size)}
		err := each(hex.EncodeToString(header[:32]), c)
		if err == nil {
			_, err = io.Copy(io.Discard, c)
		}
		if c.err != nil {
			return c.err
		}
		if err != nil {
			return err
		}
	}
}

func streamError(err error) error {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("%w: %w", ErrStream, err)
}

type contentReader struct {
	r    io.Reader
	left int64
	err  error // of the stream
}

func (c *contentReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if c.left == 0 {
		return 0, io.EOF
	}
	n, err := c.r.Read(p[:min(int64(len(p)), c.left)])
	c.left -= int64(n)
	if err != nil && c.left > 0 {
		c.err = streamError(err)
		return n, c.err
	}
	return n, nil
}
