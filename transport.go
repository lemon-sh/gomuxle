package main

import (
	"io"
	"sync"

	"github.com/hashicorp/yamux"
)

// stdioRWC adapts a separate io.Reader and io.WriteCloser into an
// io.ReadWriteCloser for yamux over process pipes or os.Stdin/os.Stdout.
type stdioRWC struct {
	r io.Reader
	w io.WriteCloser

	closeOnce sync.Once
	closeErr  error
}

// newStdioRWC constructs a stdioRWC from the given reader and write-closer.
func newStdioRWC(r io.Reader, w io.WriteCloser) *stdioRWC {
	return &stdioRWC{r: r, w: w}
}

func (s *stdioRWC) Read(p []byte) (int, error) {
	return s.r.Read(p)
}

func (s *stdioRWC) Write(p []byte) (int, error) {
	return s.w.Write(p)
}

// Close closes the underlying WriteCloser once.
func (s *stdioRWC) Close() error {
	s.closeOnce.Do(func() {
		if s.w != nil {
			s.closeErr = s.w.Close()
		}
	})
	return s.closeErr
}

// halfCloseStream wraps *yamux.Stream so go-socks5's Proxy helper detects
// CloseWrite() and sends a yamux FIN on the write half without tearing down reads.
type halfCloseStream struct {
	*yamux.Stream
}

// CloseWrite half-closes the yamux stream by sending FIN on the write side.
func (h halfCloseStream) CloseWrite() error {
	return h.Stream.Close()
}
