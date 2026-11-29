package transport

import (
	"bufio"
	"io"
	"sync"
	"time"
)

// StdioRWC adapts separate reader and writer pipes (such as stdin/stdout or ssh pipes) to io.ReadWriteCloser.
type StdioRWC struct {
	R       io.Reader
	W       io.WriteCloser
	CloseFn func() error
	once    sync.Once
}

func (s *StdioRWC) Read(p []byte) (int, error) {
	return s.R.Read(p)
}

func (s *StdioRWC) Write(p []byte) (int, error) {
	return s.W.Write(p)
}

func (s *StdioRWC) Close() error {
	var err error
	s.once.Do(func() {
		if s.W != nil {
			_ = s.W.Close()
		}
		if rc, ok := s.R.(io.Closer); ok {
			_ = rc.Close()
		}
		if s.CloseFn != nil {
			err = s.CloseFn()
		}
	})
	return err
}

// BufferedRWC preserves unread buffered bytes from handshake scanning before delegating to the underlying stream.
type BufferedRWC struct {
	BR     *bufio.Reader
	W      io.Writer
	Closer io.Closer
	stop   func() bool
}

func (b *BufferedRWC) Read(p []byte) (int, error) {
	return b.BR.Read(p)
}

func (b *BufferedRWC) Write(p []byte) (int, error) {
	return b.W.Write(p)
}

func (b *BufferedRWC) Close() error {
	if b.stop != nil {
		b.stop()
	}
	if b.Closer != nil {
		return b.Closer.Close()
	}
	return nil
}

func (b *BufferedRWC) SetDeadline(t time.Time) error {
	if d, ok := b.Closer.(interface{ SetDeadline(time.Time) error }); ok {
		return d.SetDeadline(t)
	}
	return nil
}
