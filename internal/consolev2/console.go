// Package consolev2 provides machine console access to metal-console through connectrpc streams
// initiated by metal-bmc, so no listening socket is required in the partition.
package consolev2

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	apiclient "github.com/metal-stack/api/go/client"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	"github.com/metal-stack/api/go/metalstack/infra/v2/infrav2connect"
	"github.com/metal-stack/go-hal"
	halconnect "github.com/metal-stack/go-hal/connect"
	halslog "github.com/metal-stack/go-hal/pkg/logger/slog"
)

const (
	reconnectDelay = 5 * time.Second
	// maxConsoleDataSize is the maximum size of a single ConsoleData frame, larger writes are split.
	maxConsoleDataSize = 32 * 1024
	ipmiDefaultPort    = 623
	// closeTimeout is the time metal-console gets to end a session stream after metal-bmc closed its side.
	closeTimeout = 10 * time.Second
	// forceDeactivateTimeout bounds the deactivation of an active serial-over-lan session before a forced attach,
	// metal-console waits only a limited time for the attach.
	forceDeactivateTimeout = 5 * time.Second
)

type (
	// bmcLookup returns the BMC details of a machine.
	bmcLookup func(ctx context.Context, machineID string) (*apiv2.MachineBMCDetails, error)
	// outBandFn connects to the BMC of a machine.
	outBandFn func(bmc *apiv2.MachineBMC) (hal.OutBand, error)
	// deactivateFn deactivates an active serial-over-lan session on the BMC.
	deactivateFn func(ctx context.Context, bmc *apiv2.MachineBMC) error

	Console struct {
		log        *slog.Logger
		partition  string
		client     infrav2connect.ConsoleServiceClient
		lookup     bmcLookup
		outBand    outBandFn
		deactivate deactivateFn
		// deactivateTimeout bounds deactivate before a forced attach
		deactivateTimeout time.Duration
	}

	Config struct {
		Log *slog.Logger
		// URL of metal-console.
		URL string
		// TokenFile with the metal-apiserver token, it is re-read on every request because it is renewed by the metal-apiserver client.
		TokenFile string
		// Partition where this metal-bmc is running.
		Partition string
		// BMC is used to look up the BMC details of a machine.
		BMC infrav2connect.BMCServiceClient
	}
)

func New(c *Config) *Console {
	protocols := new(http.Protocols)
	// bidi streams require http/2, unencrypted http/2 is used for http:// urls
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)

	httpClient := &http.Client{
		Transport: &tokenTransport{
			tokenFile: c.TokenFile,
			base: &http.Transport{
				Protocols: protocols,
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 5 * time.Second,
				}).DialContext,
				TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
				HTTP2: &http.HTTP2Config{
					// keeps idle session streams alive and detects dead connections
					SendPingTimeout: 30 * time.Second,
					PingTimeout:     15 * time.Second,
				},
			},
		},
	}

	return &Console{
		log:       c.Log.With("component", "consolev2"),
		partition: c.Partition,
		client:    infrav2connect.NewConsoleServiceClient(httpClient, strings.TrimSuffix(c.URL, "/")),
		lookup: func(ctx context.Context, machineID string) (*apiv2.MachineBMCDetails, error) {
			resp, err := c.BMC.GetMachineBMC(ctx, &infrav2.GetMachineBMCRequest{Uuid: machineID})
			if err != nil {
				return nil, err
			}
			return resp.BmcDetails, nil
		},
		outBand: func(bmc *apiv2.MachineBMC) (hal.OutBand, error) {
			host, port, err := hostPort(bmc.Address)
			if err != nil {
				return nil, err
			}
			return halconnect.OutBand(host, port, bmc.User, bmc.Password, halslog.New(c.Log), new(time.Minute))
		},
		deactivate:        ipmitoolSOLDeactivate,
		deactivateTimeout: forceDeactivateTimeout,
	}
}

// tokenTransport adds the current metal-apiserver token to every request.
type tokenTransport struct {
	tokenFile string
	base      http.RoundTripper
}

func (t *tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	token, err := os.ReadFile(t.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("unable to read token file: %w", err)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	return t.base.RoundTrip(r)
}

// Run keeps the control stream to metal-console open and serves console sessions until ctx is cancelled.
func (c *Console) Run(ctx context.Context) {
	msgs, errs := apiclient.ReconnectingStreamRead(ctx, func(ctx context.Context) (*connect.ServerStreamForClient[infrav2.WaitForConsoleSessionResponse], error) {
		return c.client.WaitForConsoleSession(ctx, &infrav2.WaitForConsoleSessionRequest{Partition: c.partition})
	}, apiclient.WithStreamBackoff(reconnectDelay), apiclient.WithStreamLogger(c.log))

	c.log.Info("waiting for console sessions", "partition", c.partition)

	for {
		select {
		case msg, ok := <-msgs:
			if !ok {
				return
			}
			if open := msg.GetOpen(); open != nil {
				go c.serve(ctx, open)
			}
		case err, ok := <-errs:
			if !ok {
				return
			}
			c.log.Error("console stream error", "error", err)
		case <-ctx.Done():
			c.log.Info("context cancelled, stop serving console sessions")
			return
		}
	}
}

type attachError struct {
	reason infrav2.ConsoleAttachErrorReason
	err    error
}

func (e *attachError) Error() string {
	return e.err.Error()
}

// prepare looks up and connects to the BMC of the machine.
func (c *Console) prepare(ctx context.Context, open *infrav2.OpenConsoleSession) (*apiv2.MachineBMC, hal.OutBand, *attachError) {
	details, err := c.lookup(ctx, open.MachineUuid)
	if err != nil {
		return nil, nil, &attachError{reason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_INTERNAL, err: fmt.Errorf("unable to look up bmc details: %w", err)}
	}
	if details.GetPartition() != c.partition {
		return nil, nil, &attachError{
			reason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_MACHINE_NOT_IN_PARTITION,
			err:    fmt.Errorf("machine %s is in partition %q, this metal-bmc serves %q", open.MachineUuid, details.GetPartition(), c.partition),
		}
	}
	bmc := details.GetBmcReport().GetBmc()
	if bmc.GetAddress() == "" {
		return nil, nil, &attachError{reason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_INTERNAL, err: fmt.Errorf("no bmc address known for machine %s", open.MachineUuid)}
	}

	if open.Force {
		deactivateCtx, cancel := context.WithTimeout(ctx, c.deactivateTimeout)
		err := c.deactivate(deactivateCtx, bmc)
		cancel()
		if err != nil {
			// fails if no session is active, which is fine
			c.log.Debug("sol deactivate failed", "machine", open.MachineUuid, "error", err)
		}
	}

	ob, err := c.outBand(bmc)
	if err != nil {
		return nil, nil, &attachError{reason: infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_BMC_UNREACHABLE, err: fmt.Errorf("unable to connect to bmc: %w", err)}
	}
	return bmc, ob, nil
}

// serve handles one console session requested by metal-console.
func (c *Console) serve(ctx context.Context, open *infrav2.OpenConsoleSession) {
	log := c.log.With("session", open.SessionId, "machine", open.MachineUuid, "force", open.Force)
	log.Info("opening console session")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	bmc, ob, prepErr := c.prepare(ctx, open)

	stream, err := c.client.Session(ctx)
	if err != nil {
		log.Error("unable to open session stream", "error", err)
		return
	}

	var sendMu sync.Mutex
	send := func(req *infrav2.ConsoleServiceSessionRequest) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(req)
	}

	attach := &infrav2.ConsoleAttach{SessionId: open.SessionId}
	if prepErr != nil {
		log.Warn("unable to attach console", "error", prepErr)
		attach.Error = &infrav2.ConsoleAttachError{Reason: prepErr.reason, Message: truncate(prepErr.Error(), 1024)}
	}
	if err := send(&infrav2.ConsoleServiceSessionRequest{
		Payload: &infrav2.ConsoleServiceSessionRequest_Attach{Attach: attach},
	}); err != nil {
		log.Error("unable to attach session stream", "error", err)
		return
	}
	if prepErr != nil {
		_ = stream.CloseRequest()
		// let metal-console read the attach error before the stream is cancelled
		drain(ctx, stream, cancel)
		_ = stream.CloseResponse()
		return
	}

	session := newStreamSession(int(open.GetInitialSize().GetWidth()), int(open.GetInitialSize().GetHeight()), func(p []byte) error {
		for len(p) > 0 {
			n := min(len(p), maxConsoleDataSize)
			if err := send(&infrav2.ConsoleServiceSessionRequest{
				Payload: &infrav2.ConsoleServiceSessionRequest_Data{Data: &infrav2.ConsoleData{Data: p[:n]}},
			}); err != nil {
				return err
			}
			p = p[n:]
		}
		return nil
	})

	// metal-console -> console
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		defer session.endInput()
		for {
			msg, err := stream.Receive()
			if err != nil {
				if errors.Is(err, io.EOF) {
					log.Info("session stream ended by metal-console")
				} else {
					log.Info("session stream closed by metal-console", "reason", err)
				}
				return
			}
			switch {
			case msg.GetData() != nil:
				if err := session.input(msg.GetData().GetData()); err != nil {
					return
				}
			case msg.GetResize() != nil:
				session.resize(int(msg.GetResize().GetWidth()), int(msg.GetResize().GetHeight()))
			}
		}
	}()

	start := time.Now()
	consoleErr := ob.Console(session)

	exitCode, exited := 0, false
	select {
	case exitCode = <-session.exitCode:
		exited = true
	default:
	}
	switch {
	case consoleErr == nil:
	case exited:
		// go-hal exits the session explicitly and may still return the read error of the closed pty
		log.Debug("console returned an error after exiting the session", "exit-code", exitCode, "error", consoleErr)
	default:
		log.Warn("console terminated with error", "error", consoleErr)
		exitCode = 1
	}

	select {
	case <-cancelled:
		// metal-console ended the session, go-hal does not stop the console process on the bmc,
		// deactivate the serial-over-lan session to release it.
		if err := c.deactivate(context.WithoutCancel(ctx), bmc); err != nil {
			log.Debug("sol deactivate after session end failed", "error", err)
		}
	default:
		if err := send(&infrav2.ConsoleServiceSessionRequest{
			Payload: &infrav2.ConsoleServiceSessionRequest_Exit{Exit: &infrav2.ConsoleExit{Code: int32(exitCode)}}, // nolint:gosec
		}); err != nil {
			log.Debug("unable to send exit", "error", err)
		}
		_ = stream.CloseRequest()
		// wait for metal-console to end the stream, cancelling earlier could drop the exit
		select {
		case <-cancelled:
		case <-time.After(closeTimeout):
		}
	}
	_ = stream.CloseResponse()

	log.Info("console session ended", "duration", time.Since(start).String(), "exit-code", exitCode)
}

// drain reads the stream until metal-console ends it, cancelling it after closeTimeout.
func drain(ctx context.Context, stream *connect.BidiStreamForClientSimple[infrav2.ConsoleServiceSessionRequest, infrav2.ConsoleServiceSessionResponse], cancel context.CancelFunc) {
	timer := time.AfterFunc(closeTimeout, cancel)
	defer timer.Stop()
	for ctx.Err() == nil {
		if _, err := stream.Receive(); err != nil {
			return
		}
	}
}

func hostPort(address string) (string, int, error) {
	host, portString, found := strings.Cut(address, ":")
	if !found {
		return host, ipmiDefaultPort, nil
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		return "", 0, fmt.Errorf("invalid bmc port in address %q: %w", address, err)
	}
	return host, port, nil
}

// ipmitoolSOLDeactivate deactivates an active serial-over-lan session on the BMC.
func ipmitoolSOLDeactivate(ctx context.Context, bmc *apiv2.MachineBMC) error {
	if bmc == nil {
		return errors.New("no bmc details")
	}
	host, port, err := hostPort(bmc.Address)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ipmitool", "-I", "lanplus", "-H", host, "-p", strconv.Itoa(port), "-U", bmc.User, "-E", "sol", "deactivate") // nolint:gosec
	cmd.Env = append(os.Environ(), "IPMITOOL_PASSWORD="+bmc.Password)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
