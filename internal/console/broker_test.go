package console

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	"github.com/metal-stack/api/go/metalstack/infra/v2/infrav2connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

const testBMCToken = "bmc-token"

func testValidator(_ context.Context, token string) error {
	if token != testBMCToken {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("invalid token"))
	}
	return nil
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

// startBrokerServer serves the broker via h2c and returns a client factory for fake metal-bmc.
func startBrokerServer(t *testing.T, b *broker) func(token string) infrav2connect.ConsoleServiceClient {
	t.Helper()

	mux := http.NewServeMux()
	mux.Handle(infrav2connect.NewConsoleServiceHandler(b))

	srv := httptest.NewUnstartedServer(mux)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)

	return func(token string) infrav2connect.ConsoleServiceClient {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		hc := &http.Client{Transport: &bearerTransport{
			token: token,
			base:  &http.Transport{Protocols: protocols},
		}}
		return infrav2connect.NewConsoleServiceClient(hc, srv.URL)
	}
}

// fakeBMC behaves like metal-bmc: it waits for open requests and answers them with a session stream.
type fakeBMC struct {
	client    infrav2connect.ConsoleServiceClient
	partition string
	// attachError is returned on attach if set
	attachError *infrav2.ConsoleAttachError
	// ignoreOpen does not open a session stream at all
	ignoreOpen bool

	opens   atomic.Int32
	mu      sync.Mutex
	resizes []*infrav2.TerminalSize
	forced  []bool
	ended   chan struct{}
}

func newFakeBMC(client infrav2connect.ConsoleServiceClient, partition string) *fakeBMC {
	return &fakeBMC{client: client, partition: partition, ended: make(chan struct{}, 10)}
}

func (f *fakeBMC) run(ctx context.Context) error {
	stream, err := f.client.WaitForConsoleSession(ctx, &infrav2.WaitForConsoleSessionRequest{Partition: f.partition})
	if err != nil {
		return err
	}
	for stream.Receive() {
		open := stream.Msg().GetOpen()
		if open == nil {
			continue
		}
		f.opens.Add(1)
		f.mu.Lock()
		f.forced = append(f.forced, open.Force)
		f.mu.Unlock()
		if f.ignoreOpen {
			continue
		}
		go f.session(ctx, open)
	}
	return stream.Err()
}

// session echoes all input, "exit N" makes it send an exit with code N.
func (f *fakeBMC) session(ctx context.Context, open *infrav2.OpenConsoleSession) {
	defer func() { f.ended <- struct{}{} }()

	s, err := f.client.Session(ctx)
	if err != nil {
		return
	}
	defer func() { _ = s.CloseRequest() }()

	if err := s.Send(&infrav2.ConsoleServiceSessionRequest{
		Payload: &infrav2.ConsoleServiceSessionRequest_Attach{Attach: &infrav2.ConsoleAttach{
			SessionId: open.SessionId,
			Error:     f.attachError,
		}},
	}); err != nil {
		return
	}
	if f.attachError != nil {
		return
	}

	for {
		msg, err := s.Receive()
		if err != nil {
			return
		}
		if r := msg.GetResize(); r != nil {
			f.mu.Lock()
			f.resizes = append(f.resizes, r)
			f.mu.Unlock()
			continue
		}
		data := msg.GetData().GetData()
		if code, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "exit "); ok {
			_ = s.Send(&infrav2.ConsoleServiceSessionRequest{
				Payload: &infrav2.ConsoleServiceSessionRequest_Exit{Exit: &infrav2.ConsoleExit{Code: int32(code[0] - '0')}},
			})
			return
		}
		if err := s.Send(&infrav2.ConsoleServiceSessionRequest{
			Payload: &infrav2.ConsoleServiceSessionRequest_Data{Data: &infrav2.ConsoleData{Data: data}},
		}); err != nil {
			return
		}
	}
}

func testBroker(t *testing.T) (*broker, func(token string) infrav2connect.ConsoleServiceClient) {
	t.Helper()
	b := newBroker(slog.New(slog.NewTextHandler(io.Discard, nil)), testValidator)
	b.attachTimeout = 500 * time.Millisecond
	return b, startBrokerServer(t, b)
}

func connectBMC(t *testing.T, b *broker, f *fakeBMC) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	before := b.countBMCs(f.partition)
	go func() { _ = f.run(ctx) }()
	require.Eventually(t, func() bool { return b.countBMCs(f.partition) > before }, 5*time.Second, 10*time.Millisecond)
}

func (b *broker) countBMCs(partition string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.bmcs[partition])
}

func testOpenRequest(machineID string, force bool) openRequest {
	return openRequest{
		machineID: machineID,
		partition: "p1",
		size:      &infrav2.TerminalSize{Width: 80, Height: 40},
		force:     force,
	}
}

func receiveData(t *testing.T, s *consoleStream) string {
	t.Helper()
	msg, err := s.Receive()
	require.NoError(t, err)
	return string(msg.GetData().GetData())
}

func TestBrokerRejectsInvalidToken(t *testing.T) {
	_, newClient := testBroker(t)

	stream, err := newClient("wrong").WaitForConsoleSession(t.Context(), &infrav2.WaitForConsoleSessionRequest{Partition: "p1"})
	require.NoError(t, err)
	require.False(t, stream.Receive())
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(stream.Err()))
}

func TestBrokerRejectsUnknownSession(t *testing.T) {
	_, newClient := testBroker(t)

	s, err := newClient(testBMCToken).Session(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.Send(&infrav2.ConsoleServiceSessionRequest{
		Payload: &infrav2.ConsoleServiceSessionRequest_Attach{Attach: &infrav2.ConsoleAttach{SessionId: "8cd5ae3a-3e6b-4b5f-9d1e-1f3c8a9f0a11"}},
	}))
	_, err = s.Receive()
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestBrokerNoBMCConnected(t *testing.T) {
	b, _ := testBroker(t)

	require.False(t, b.hasPartition("p1"))
	_, err := b.open(t.Context(), testOpenRequest("m1", false))
	require.ErrorContains(t, err, "no metal-bmc connected for partition p1")
	// the claim must be released
	require.Empty(t, b.active)
}

func TestBrokerSessionEcho(t *testing.T) {
	b, newClient := testBroker(t)
	bmc := newFakeBMC(newClient(testBMCToken), "p1")
	connectBMC(t, b, bmc)

	require.True(t, b.hasPartition("p1"))

	s, err := b.open(t.Context(), testOpenRequest("m1", false))
	require.NoError(t, err)

	_, err = s.Write([]byte("hello"))
	require.NoError(t, err)
	require.Equal(t, "hello", receiveData(t, s))

	// large writes are split into frames the api accepts
	large := bytes.Repeat([]byte("a"), 3*maxConsoleDataSize+1)
	n, err := s.Write(large)
	require.NoError(t, err)
	require.Equal(t, len(large), n)
	var echoed []byte
	for len(echoed) < len(large) {
		echoed = append(echoed, receiveData(t, s)...)
	}
	require.Equal(t, large, echoed)

	require.NoError(t, s.Resize(120, 50))
	require.NoError(t, s.Resize(0, 50)) // invalid sizes are dropped
	require.Eventually(t, func() bool {
		bmc.mu.Lock()
		defer bmc.mu.Unlock()
		return len(bmc.resizes) == 1 && bmc.resizes[0].Width == 120 && bmc.resizes[0].Height == 50
	}, 5*time.Second, 10*time.Millisecond)

	s.Close()

	select {
	case <-bmc.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("metal-bmc session did not end after close")
	}
	require.Empty(t, b.active)
}

func TestBrokerExit(t *testing.T) {
	b, newClient := testBroker(t)
	connectBMC(t, b, newFakeBMC(newClient(testBMCToken), "p1"))

	s, err := b.open(t.Context(), testOpenRequest("m1", false))
	require.NoError(t, err)
	defer s.Close()

	_, err = s.Write([]byte("exit 3"))
	require.NoError(t, err)

	msg, err := s.Receive()
	require.NoError(t, err)
	require.Equal(t, int32(3), msg.GetExit().GetCode())
}

func TestBrokerOneSessionPerMachine(t *testing.T) {
	b, newClient := testBroker(t)
	bmc := newFakeBMC(newClient(testBMCToken), "p1")
	connectBMC(t, b, bmc)

	first, err := b.open(t.Context(), testOpenRequest("m1", false))
	require.NoError(t, err)

	_, err = b.open(t.Context(), testOpenRequest("m1", false))
	require.ErrorIs(t, err, errConsoleInUse)

	// other machines are not affected
	other, err := b.open(t.Context(), testOpenRequest("m2", false))
	require.NoError(t, err)
	defer other.Close()

	// an owner which reacts to the cancellation like streamSession does
	go func() {
		<-first.ctx.Done()
		first.Close()
	}()

	second, err := b.open(t.Context(), testOpenRequest("m1", true))
	require.NoError(t, err)
	defer second.Close()

	require.ErrorIs(t, context.Cause(first.ctx), errForceTakeover)
	bmc.mu.Lock()
	require.Equal(t, []bool{false, false, true}, bmc.forced)
	bmc.mu.Unlock()

	_, err = second.Write([]byte("still works"))
	require.NoError(t, err)
	require.Equal(t, "still works", receiveData(t, second))
}

func TestBrokerFailover(t *testing.T) {
	tests := []struct {
		name    string
		broken  func(*fakeBMC)
		success bool
	}{
		{
			name: "retryable attach error",
			broken: func(f *fakeBMC) {
				f.attachError = &infrav2.ConsoleAttachError{
					Reason:  infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_BMC_UNREACHABLE,
					Message: "bmc unreachable",
				}
			},
			success: true,
		},
		{
			name:    "attach timeout",
			broken:  func(f *fakeBMC) { f.ignoreOpen = true },
			success: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, newClient := testBroker(t)
			broken := newFakeBMC(newClient(testBMCToken), "p1")
			tt.broken(broken)
			working := newFakeBMC(newClient(testBMCToken), "p1")
			connectBMC(t, b, broken)
			connectBMC(t, b, working)

			// selection is random, open several times to hit both orders
			for range 10 {
				s, err := b.open(t.Context(), testOpenRequest("m1", false))
				require.NoError(t, err)
				// only the working metal-bmc attaches and echoes
				_, err = s.Write([]byte("x"))
				require.NoError(t, err)
				require.Equal(t, "x", receiveData(t, s))
				s.Close()
				select {
				case <-working.ended:
				case <-time.After(5 * time.Second):
					t.Fatal("session did not end")
				}
			}
			require.Positive(t, broken.opens.Load())
		})
	}
}

func TestBrokerFinalAttachError(t *testing.T) {
	b, newClient := testBroker(t)
	busy := &infrav2.ConsoleAttachError{
		Reason:  infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_SOL_BUSY,
		Message: "sol session already active",
	}
	first := newFakeBMC(newClient(testBMCToken), "p1")
	first.attachError = busy
	second := newFakeBMC(newClient(testBMCToken), "p1")
	second.attachError = busy
	connectBMC(t, b, first)
	connectBMC(t, b, second)

	_, err := b.open(t.Context(), testOpenRequest("m1", false))
	require.ErrorContains(t, err, "sol session already active")
	// a final error must not be retried on the other metal-bmc
	require.Equal(t, int32(1), first.opens.Load()+second.opens.Load())
	require.Empty(t, b.active)
}

type adminMetal struct {
	mockMetal
}

func (m *adminMetal) checkIsAdmin(context.Context) (bool, error) { return true, nil }

func (m *adminMetal) getMachine(ctx context.Context, machineID string) (*machine, error) {
	ms, err := m.mockMetal.getMachine(ctx, machineID)
	if err != nil {
		return nil, err
	}
	ms.partition = "p1"
	ms.isProvisioned = true
	return ms, nil
}

func TestSSHSessionViaStream(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cs := NewServer(logger, &Specification{})
	cs.broker.validate = testValidator
	cs.newMetal = func(*slog.Logger, string, string, Specification) (metal, error) {
		return &adminMetal{}, nil
	}

	newClient := startBrokerServer(t, cs.broker)
	connectBMC(t, cs.broker, newFakeBMC(newClient(testBMCToken), "p1"))

	consoleAddr, consoleCleanup := consoleSSHServer(t, cs)
	defer consoleCleanup()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	clientKey, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)

	client, err := gossh.Dial("tcp", consoleAddr, &gossh.ClientConfig{
		User:            "test-machine-uuid",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(clientKey)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	session, err := client.NewSession()
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	require.NoError(t, session.Setenv("LC_METAL_STACK_OIDC_TOKEN", "test-oidc-token"))
	require.NoError(t, session.RequestPty("xterm", 40, 80, gossh.TerminalModes{}))

	stdin, err := session.StdinPipe()
	require.NoError(t, err)
	stdout, err := session.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, session.Shell())

	_, err = stdin.Write([]byte("ping"))
	require.NoError(t, err)

	buf := make([]byte, 4)
	_, err = io.ReadFull(stdout, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))

	// a second session to the same machine is rejected
	session2, err := client.NewSession()
	require.NoError(t, err)
	require.NoError(t, session2.Setenv("LC_METAL_STACK_OIDC_TOKEN", "test-oidc-token"))
	out, err := session2.CombinedOutput("")
	require.Error(t, err)
	require.Contains(t, string(out), errConsoleInUse.Error())

	_, err = stdin.Write([]byte("exit 3"))
	require.NoError(t, err)

	var exitErr *gossh.ExitError
	require.ErrorAs(t, session.Wait(), &exitErr)
	require.Equal(t, 3, exitErr.ExitStatus())

	require.Eventually(t, func() bool {
		cs.broker.mu.Lock()
		defer cs.broker.mu.Unlock()
		return len(cs.broker.active) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

func TestAllowsConsoleService(t *testing.T) {
	both := []string{
		infrav2connect.ConsoleServiceWaitForConsoleSessionProcedure,
		infrav2connect.ConsoleServiceSessionProcedure,
	}

	tests := []struct {
		name string
		resp *apiv2.MethodServiceTokenScopedListResponse
		want bool
	}{
		{
			name: "infra editor role",
			resp: &apiv2.MethodServiceTokenScopedListResponse{InfraRole: apiv2.InfraRole_INFRA_ROLE_EDITOR.Enum()},
			want: true,
		},
		{
			name: "infra viewer role",
			resp: &apiv2.MethodServiceTokenScopedListResponse{InfraRole: apiv2.InfraRole_INFRA_ROLE_VIEWER.Enum()},
			want: false,
		},
		{
			name: "infra method permissions",
			resp: &apiv2.MethodServiceTokenScopedListResponse{Permissions: []*apiv2.MethodPermission{
				{Subject: "", Methods: []string{"/metalstack.api.v2.TokenService/Refresh"}},
				{Subject: "", Methods: append([]string{"/metalstack.infra.v2.BMCService/WaitForBMCCommand"}, both...)},
			}},
			want: true,
		},
		{
			name: "wildcard subject",
			resp: &apiv2.MethodServiceTokenScopedListResponse{Permissions: []*apiv2.MethodPermission{
				{Subject: "*", Methods: both},
			}},
			want: true,
		},
		{
			name: "only one console method",
			resp: &apiv2.MethodServiceTokenScopedListResponse{Permissions: []*apiv2.MethodPermission{
				{Subject: "", Methods: both[:1]},
			}},
			want: false,
		},
		{
			name: "methods bound to a project",
			resp: &apiv2.MethodServiceTokenScopedListResponse{Permissions: []*apiv2.MethodPermission{
				{Subject: "some-project", Methods: both},
			}},
			want: false,
		},
		{
			name: "no permissions",
			resp: &apiv2.MethodServiceTokenScopedListResponse{},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, allowsConsoleService(tt.resp))
		})
	}
}
