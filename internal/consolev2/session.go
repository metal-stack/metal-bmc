package consolev2

import (
	"io"
	"net"
	"sync"

	"github.com/gliderlabs/ssh"
)

// streamSession adapts a console stream to the ssh.Session interface expected by go-hal.
// Only the methods used by go-hal console implementations are backed by the stream,
// calling any other method panics.
type streamSession struct {
	ssh.Session

	// stdin carries user input received from metal-console
	stdin  *io.PipeReader
	stdinW *io.PipeWriter

	// output sends console output to metal-console
	output func(p []byte) error

	pty     ssh.Pty
	resizes chan ssh.Window

	exitOnce sync.Once
	exitCode chan int
}

func newStreamSession(width, height int, output func(p []byte) error) *streamSession {
	r, w := io.Pipe()
	return &streamSession{
		stdin:  r,
		stdinW: w,
		output: output,
		pty: ssh.Pty{
			Term:   "xterm",
			Window: ssh.Window{Width: width, Height: height},
		},
		resizes:  make(chan ssh.Window, 16),
		exitCode: make(chan int, 1),
	}
}

// Read returns user input.
func (s *streamSession) Read(p []byte) (int, error) {
	return s.stdin.Read(p)
}

// Write sends console output to the user.
func (s *streamSession) Write(p []byte) (int, error) {
	if err := s.output(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *streamSession) Stderr() io.ReadWriter {
	return s
}

func (s *streamSession) Close() error {
	return s.stdinW.Close()
}

func (s *streamSession) CloseWrite() error {
	return nil
}

func (s *streamSession) Pty() (ssh.Pty, <-chan ssh.Window, bool) {
	return s.pty, s.resizes, true
}

func (s *streamSession) Exit(code int) error {
	s.exitOnce.Do(func() { s.exitCode <- code })
	return nil
}

func (s *streamSession) Environ() []string {
	return nil
}

func (s *streamSession) RemoteAddr() net.Addr {
	return &net.TCPAddr{}
}

func (s *streamSession) LocalAddr() net.Addr {
	return &net.TCPAddr{}
}

// input feeds user input into the session.
func (s *streamSession) input(p []byte) error {
	_, err := s.stdinW.Write(p)
	return err
}

// resize forwards a terminal size change, dropped if go-hal does not keep up.
func (s *streamSession) resize(width, height int) {
	select {
	case s.resizes <- ssh.Window{Width: width, Height: height}:
	default:
	}
}

// endInput signals the end of user input, which terminates the go-hal console.
func (s *streamSession) endInput() {
	_ = s.stdinW.Close()
}
