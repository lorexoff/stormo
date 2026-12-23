package server

import (
	"bytes"
	"errors"
	"io"
	"sync"

	"github.com/lorexoff/stormo/internal/api"
)

const (
	storers    = 4
	storerSize = 64 << 10
)

// storer stores the contents of a stream. Making a small file takes longer than
// receiving it, so those that fit in a buffer are stored a few at a time while
// the stream goes on.
type storer struct {
	put  func(sha string, r io.Reader) error
	free chan []byte // the buffers nobody uses

	mu  sync.Mutex
	err error // the first
}

func newStorer(put func(string, io.Reader) error) *storer {
	s := &storer{put: put, free: make(chan []byte, storers)}
	for range storers {
		s.free <- make([]byte, storerSize)
	}
	return s
}

func (s *storer) store(sha string, r io.Reader) error {
	if err := s.failed(nil); err != nil {
		return err
	}
	buf := <-s.free
	n, err := io.ReadFull(r, buf)
	if err == nil || errors.Is(err, api.ErrStream) {
		if err == nil { // there may be more
			err = s.put(sha, io.MultiReader(bytes.NewReader(buf), r))
		}
		s.free <- buf
		return err
	}
	go func() {
		_ = s.failed(s.put(sha, bytes.NewReader(buf[:n])))
		s.free <- buf
	}()
	return nil
}

// failed notes an error and returns the first one.
func (s *storer) failed(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
	return s.err
}

// wait returns once everything is stored, or an error. The storer is then over.
func (s *storer) wait() error {
	for range storers {
		<-s.free
	}
	return s.failed(nil)
}
