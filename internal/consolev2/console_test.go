package consolev2

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gliderlabs/ssh"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	"github.com/metal-stack/api/go/metalstack/infra/v2/infrav2connect"
	"github.com/metal-stack/go-hal"
	"github.com/stretchr/testify/require"
)

type sessionStream = connect.BidiStream[infrav2.ConsoleServiceSessionRequest, infrav2.ConsoleServiceSessionResponse]

// fakeConsoleServer stands in for metal-console.
type fakeConsoleServer struct {
	opens     chan *infrav2.OpenConsoleSession
	sessionFn func(ctx context.Context, stream *sessionStream) error

	mu     sync.Mutex
	tokens []string
}

func (f *fakeConsoleServer) recordToken(ctx context.Context) {
	info, _ := connect.CallInfoForHandlerContext(ctx)
	f.mu.Lock()
	f.tokens = append(f.tokens, info.RequestHeader().Get("Authorization"))
	f.mu.Unlock()
}

func (f *fakeConsoleServer) WaitForConsoleSession(ctx context.Context, req *infrav2.WaitForConsoleSessionRequest, stream *connect.ServerStream[infrav2.WaitForConsoleSessionResponse]) error {
	f.recordToken(ctx)
	if req.Partition != "p1" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("unexpected partition"))
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case open := <-f.opens:
			if err := stream.Send(&infrav2.WaitForConsoleSessionResponse{
				Command: &infrav2.WaitForConsoleSessionResponse_Open{Open: open},
			}); err != nil {
				return err
			}
		}
	}
}

func (f *fakeConsoleServer) Session(ctx context.Context, stream *sessionStream) error {
	f.recordToken(ctx)
	return f.sessionFn(ctx, stream)
}

// fakeOutBand implements the go-hal console like the ipmitool console does:
// it echoes input until "exit" is received and then exits with code 3,
// "eio" exits with code 0 but returns an error like go-hal does when the console process ends.
type fakeOutBand struct {
	hal.OutBand
	resizes chan ssh.Window
}

func (f *fakeOutBand) Console(s ssh.Session) error {
	_, winCh, isPty := s.Pty()
	if !isPty {
		return errors.New("no pty")
	}
	go func() {
		for w := range winCh {
			f.resizes <- w
		}
	}()

	buf := make([]byte, 1024)
	for {
		n, err := s.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return s.Exit(0)
			}
			return err
		}
		switch strings.TrimSpace(string(buf[:n])) {
		case "exit":
			return s.Exit(3)
		case "eio":
			// like go-hal's console.Open when the console process ends: it exits the
			// session with 0 but still returns the read error of the closed pty
			_ = s.Exit(0)
			return errors.New("read /dev/ptmx: input/output error")
		}
		if _, err := s.Write(buf[:n]); err != nil {
			return err
		}
	}
}

type testEnv struct {
	server      *fakeConsoleServer
	console     *Console
	outBand     *fakeOutBand
	partition   string
	outBandErr  error
	deactivated atomic.Int32
}

func newTestEnv(t *testing.T, sessionFn func(ctx context.Context, stream *sessionStream) error) *testEnv {
	t.Helper()

	env := &testEnv{
		server: &fakeConsoleServer{
			opens:     make(chan *infrav2.OpenConsoleSession),
			sessionFn: sessionFn,
		},
		outBand:   &fakeOutBand{resizes: make(chan ssh.Window, 10)},
		partition: "p1",
	}

	mux := http.NewServeMux()
	mux.Handle(infrav2connect.NewConsoleServiceHandler(env.server))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("bmc-token\n"), 0600))

	env.console = New(&Config{
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		URL:       srv.URL,
		TokenFile: tokenFile,
		Partition: "p1",
	})
	env.console.lookup = func(_ context.Context, machineID string) (*apiv2.MachineBMCDetails, error) {
		return &apiv2.MachineBMCDetails{
			Uuid:      machineID,
			Partition: env.partition,
			BmcReport: &apiv2.MachineBMCReport{
				Bmc: &apiv2.MachineBMC{Address: "10.0.0.1:623", User: "admin", Password: "secret"},
			},
		}, nil
	}
	env.console.outBand = func(bmc *apiv2.MachineBMC) (hal.OutBand, error) {
		if env.outBandErr != nil {
			return nil, env.outBandErr
		}
		return env.outBand, nil
	}
	env.console.deactivate = func(context.Context, *apiv2.MachineBMC) error {
		env.deactivated.Add(1)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go env.console.Run(ctx)

	return env
}

func (e *testEnv) open(t *testing.T, force bool) {
	t.Helper()
	select {
	case e.server.opens <- &infrav2.OpenConsoleSession{
		SessionId:   "8cd5ae3a-3e6b-4b5f-9d1e-1f3c8a9f0a11",
		MachineUuid: "00000000-0000-0000-0000-000000000001",
		InitialSize: &infrav2.TerminalSize{Width: 80, Height: 40},
		Force:       force,
	}:
	case <-time.After(5 * time.Second):
		t.Fatal("metal-bmc did not connect the control stream")
	}
}

func sendData(stream *sessionStream, data string) error {
	return stream.Send(&infrav2.ConsoleServiceSessionResponse{
		Payload: &infrav2.ConsoleServiceSessionResponse_Data{Data: &infrav2.ConsoleData{Data: []byte(data)}},
	})
}

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
	var zero T
	return zero
}

func TestConsoleSession(t *testing.T) {
	type result struct {
		attach   *infrav2.ConsoleAttach
		echo     string
		exitCode int32
		err      error
	}
	results := make(chan result, 1)

	env := newTestEnv(t, func(ctx context.Context, stream *sessionStream) error {
		var r result
		defer func() { results <- r }()

		first, err := stream.Receive()
		if err != nil {
			r.err = err
			return err
		}
		r.attach = first.GetAttach()

		if r.err = sendData(stream, "hello"); r.err != nil {
			return r.err
		}
		msg, err := stream.Receive()
		if err != nil {
			r.err = err
			return err
		}
		r.echo = string(msg.GetData().GetData())

		if r.err = stream.Send(&infrav2.ConsoleServiceSessionResponse{
			Payload: &infrav2.ConsoleServiceSessionResponse_Resize{Resize: &infrav2.TerminalSize{Width: 120, Height: 50}},
		}); r.err != nil {
			return r.err
		}

		if r.err = sendData(stream, "exit"); r.err != nil {
			return r.err
		}
		msg, err = stream.Receive()
		if err != nil {
			r.err = err
			return err
		}
		r.exitCode = msg.GetExit().GetCode()
		return nil
	})

	env.open(t, false)
	r := waitFor(t, results)

	require.NoError(t, r.err)
	require.NotNil(t, r.attach)
	require.Equal(t, "8cd5ae3a-3e6b-4b5f-9d1e-1f3c8a9f0a11", r.attach.SessionId)
	require.Nil(t, r.attach.Error)
	require.Equal(t, "hello", r.echo)
	require.Equal(t, ssh.Window{Width: 120, Height: 50}, waitFor(t, env.outBand.resizes))
	require.Equal(t, int32(3), r.exitCode)
	// the console exited by itself, no deactivate required
	require.Zero(t, env.deactivated.Load())

	env.server.mu.Lock()
	defer env.server.mu.Unlock()
	require.NotEmpty(t, env.server.tokens)
	for _, token := range env.server.tokens {
		require.Equal(t, "Bearer bmc-token", token)
	}
}

func TestConsoleExitCodeWinsOverConsoleError(t *testing.T) {
	type result struct {
		exitCode int32
		err      error
	}
	results := make(chan result, 1)

	env := newTestEnv(t, func(ctx context.Context, stream *sessionStream) error {
		var r result
		defer func() { results <- r }()

		if _, r.err = stream.Receive(); r.err != nil {
			return r.err
		}
		if r.err = sendData(stream, "eio"); r.err != nil {
			return r.err
		}
		msg, err := stream.Receive()
		if err != nil {
			r.err = err
			return err
		}
		r.exitCode = msg.GetExit().GetCode()
		return nil
	})

	env.open(t, false)
	r := waitFor(t, results)

	require.NoError(t, r.err)
	require.Zero(t, r.exitCode)
}

func TestConsoleAttachErrors(t *testing.T) {
	tests := []struct {
		name       string
		modify     func(*testEnv)
		wantReason infrav2.ConsoleAttachErrorReason
	}{
		{
			name:       "machine in other partition",
			modify:     func(e *testEnv) { e.partition = "p2" },
			wantReason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_MACHINE_NOT_IN_PARTITION,
		},
		{
			name:       "bmc unreachable",
			modify:     func(e *testEnv) { e.outBandErr = errors.New("connection refused") },
			wantReason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_BMC_UNREACHABLE,
		},
		{
			name: "lookup fails",
			modify: func(e *testEnv) {
				e.console.lookup = func(context.Context, string) (*apiv2.MachineBMCDetails, error) {
					return nil, connect.NewError(connect.CodeNotFound, errors.New("machine not found"))
				}
			},
			wantReason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_INTERNAL,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attached := make(chan *infrav2.ConsoleAttach, 1)
			env := newTestEnv(t, func(ctx context.Context, stream *sessionStream) error {
				first, err := stream.Receive()
				if err != nil {
					return err
				}
				attached <- first.GetAttach()
				// metal-bmc closes the stream after an attach error
				_, err = stream.Receive()
				if !errors.Is(err, io.EOF) {
					return errors.New("stream not closed after attach error")
				}
				return nil
			})
			tt.modify(env)

			env.open(t, false)
			attach := waitFor(t, attached)
			require.NotNil(t, attach.Error)
			require.Equal(t, tt.wantReason, attach.Error.Reason)
			require.NotEmpty(t, attach.Error.Message)
		})
	}
}

func TestConsoleCancelledByMetalConsole(t *testing.T) {
	ended := make(chan struct{})
	env := newTestEnv(t, func(ctx context.Context, stream *sessionStream) error {
		defer close(ended)
		if _, err := stream.Receive(); err != nil {
			return err
		}
		// user disconnected, metal-console ends the stream
		return nil
	})

	env.open(t, false)
	waitFor(t, ended)

	// the serial-over-lan session must be released on the bmc
	require.Eventually(t, func() bool { return env.deactivated.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
}

func TestConsoleForce(t *testing.T) {
	attached := make(chan *infrav2.ConsoleAttach, 1)
	env := newTestEnv(t, func(ctx context.Context, stream *sessionStream) error {
		first, err := stream.Receive()
		if err != nil {
			return err
		}
		attached <- first.GetAttach()
		if err := sendData(stream, "exit"); err != nil {
			return err
		}
		_, err = stream.Receive()
		return err
	})

	env.open(t, true)
	attach := waitFor(t, attached)
	require.Nil(t, attach.Error)
	// deactivated before attaching
	require.Equal(t, int32(1), env.deactivated.Load())
}

func TestHostPort(t *testing.T) {
	host, port, err := hostPort("10.0.0.1:6230")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", host)
	require.Equal(t, 6230, port)

	host, port, err = hostPort("10.0.0.1")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", host)
	require.Equal(t, 623, port)

	_, _, err = hostPort("10.0.0.1:abc")
	require.Error(t, err)
}

func TestConsoleForceDeactivateIsBounded(t *testing.T) {
	attached := make(chan *infrav2.ConsoleAttach, 1)
	env := newTestEnv(t, func(ctx context.Context, stream *sessionStream) error {
		first, err := stream.Receive()
		if err != nil {
			return err
		}
		attached <- first.GetAttach()
		if err := sendData(stream, "exit"); err != nil {
			return err
		}
		_, err = stream.Receive()
		return err
	})
	// an unreachable bmc, deactivate hangs until it is cancelled
	env.console.deactivateTimeout = 100 * time.Millisecond
	env.console.deactivate = func(ctx context.Context, _ *apiv2.MachineBMC) error {
		env.deactivated.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}

	env.open(t, true)
	attach := waitFor(t, attached)
	require.Nil(t, attach.Error)
	require.Equal(t, int32(1), env.deactivated.Load())
}
