package console

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	"github.com/metal-stack/api/go/metalstack/infra/v2/infrav2connect"
	"github.com/metal-stack/metal-console/api"
	ssh "github.com/tailscale/gliderssh"
	"golang.org/x/sync/errgroup"

	gossh "golang.org/x/crypto/ssh"
)

type consoleServer struct {
	log        *slog.Logger
	spec       *Specification
	createdAts *sync.Map
	// broker keeps track of metal-bmc connected via ConsoleService streams.
	broker *broker

	// newMetal creates the metal adapter for a session. It is a field to allow
	// test injection of a mock adapter.
	newMetal func(log *slog.Logger, token, project string, spec Specification) (metal, error)
	// connectMachine establishes the connection to the machine's serial console and
	// returns a cleanup func and the machine-side ssh session. It is a field to allow
	// test injection.
	connectMachine func(mgmtServiceAddress, machineID string) (func(), *gossh.Session, error)
}

func NewServer(log *slog.Logger, spec *Specification) *consoleServer {
	cs := &consoleServer{
		log:        log,
		spec:       spec,
		createdAts: new(sync.Map),
		broker:     newBroker(log, newInfraTokenValidator(spec.MetalAPIServerURL)),
	}
	cs.newMetal = newMetal
	cs.connectMachine = cs.realConnectMachine
	return cs
}

// Run starts the ssh server for console connections of users and the connectrpc server for metal-bmc.
func (cs *consoleServer) Run() error {
	var g errgroup.Group
	g.Go(cs.runSSH)
	if cs.spec.GRPCPort > 0 {
		g.Go(cs.runGRPC)
	}
	return g.Wait()
}

func (cs *consoleServer) runGRPC() error {
	mux := http.NewServeMux()
	mux.Handle(infrav2connect.NewConsoleServiceHandler(cs.broker))

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)

	s := &http.Server{
		Addr:              fmt.Sprintf(":%d", cs.spec.GRPCPort),
		Handler:           mux,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		HTTP2: &http.HTTP2Config{
			// detect dead metal-bmc connections, also keeps idle session streams alive
			SendPingTimeout: 30 * time.Second,
			PingTimeout:     15 * time.Second,
		},
	}

	cs.log.Info("starting connectrpc server for metal-bmc", "port", cs.spec.GRPCPort)
	if err := s.ListenAndServe(); err != nil {
		return fmt.Errorf("unable to start connectrpc listener %w", err)
	}
	return nil
}

func (cs *consoleServer) runSSH() error {
	s := &ssh.Server{
		Addr:    fmt.Sprintf(":%d", cs.spec.Port),
		Handler: cs.sessionHandler,
		// does not have access to the token, must be called to be able to store the publicKey in the session
		// which will be then checked against the stored publickey in the machine by sessionHandler
		PublicKeyHandler: cs.noopPublicKeyHandler,
		Banner:           "metal-stack.io console server\n",
	}

	s.AddHostKey(cs.spec.privateKey)

	cs.log.Info("starting ssh server", "port", cs.spec.Port)
	if err := s.ListenAndServe(); err != nil {
		return fmt.Errorf("unable to start listener %w", err)
	}
	return nil
}

func (cs *consoleServer) sessionHandler(s ssh.Session) {
	var (
		machineID      = s.User()
		token, project = tokenAndProjectFromSessionEnv(s)
		force          = forceFromSessionEnv(s)
	)

	metal, err := cs.newMetal(cs.log, token, project, *cs.spec)
	if err != nil {
		cs.log.Error("error constructing metal adapter", "error", err)
		cs.exitSession(s, err)
		return
	}

	isAdmin, err := metal.checkIsAdmin(s.Context())
	if err != nil {
		cs.log.Error("check for authentication failed", "error", err)
		cs.exitSession(s, err)
		return
	}

	machine, err := metal.getMachine(s.Context(), machineID)
	if err != nil {
		cs.log.Error("failed to fetch machine", "error", err)
		cs.exitSession(s, err)
		return
	}

	if !isAdmin {
		if err := cs.checkAuthorizedKeys(*machine, s.PublicKey()); err != nil {
			cs.log.Error("public key does not match", "error", err)
			cs.exitSession(s, err)
			return
		}

		if !machine.isProvisioned {
			cs.log.Error("machine is not yet fully provisioned", "error", err)
			cs.exitSession(s, errors.New("the machine is not yet fully provisioned"))
			return
		}
	}

	cs.createdAts.Store(machineID, machine.createdAt.String())
	defer cs.createdAts.Delete(machineID)

	if !isAdmin && machine.role == apiv2.MachineAllocationType_MACHINE_ALLOCATION_TYPE_FIREWALL {
		// If the machine is a not a regular machine, i.e. a firewall, or an admin wants access to an arbitrary machine
		// check if the ssh session contains the oidc token and the user is member of admin group
		// ssh client can pass environment variables, but only environment variables starting with LC_ are passed
		// OIDC token must be stored in LC_METAL_STACK_OIDC_TOKEN
		cs.log.Error("prevented non admin access to a firewall console", "machineID", machineID, "role", machine.role, "from", s.RemoteAddr())
		cs.exitSession(s, fmt.Errorf("only admins can access firewall console"))
		return
	}

	if force && !isAdmin {
		cs.exitSession(s, fmt.Errorf("only admins can take over a console session"))
		return
	}

	if cs.broker != nil && cs.broker.hasPartition(machine.partition) {
		cs.streamSession(s, machine, metal, isAdmin, force, tokenSubject(token))
		return
	}

	if !cs.spec.LegacyFallback {
		cs.log.Error("no metal-bmc connected for partition", "machineID", machineID, "partition", machine.partition)
		cs.exitSession(s, fmt.Errorf("no metal-bmc connected for partition %s", machine.partition))
		return
	}

	mgmtServiceAddresses := machine.managementServerAddresses
	if len(mgmtServiceAddresses) == 0 {
		cs.log.Error("failed to connect to management network, no management server address given")
		cs.exitSession(s, err)
		return
	}

	// TODO try all available addresses round robin
	mgmtServiceAddress := mgmtServiceAddresses[0]

	cleanup, sshSession, err := cs.connectMachine(mgmtServiceAddress, machineID)
	if err != nil {
		cs.log.Error("failed to connect to machine console", "error", err)
		return
	}
	defer cleanup()

	resize := cs.requestPTY(s, sshSession)

	wait := cs.redirectIO(s, sshSession)

	if !isAdmin {
		// check periodically if the session is still allowed.
		// admins don't need to be disconnected from machines
		go cs.terminateIfPublicKeysChanged(s, metal, nil)
	}

	if err := sshSession.Start("bash"); err != nil {
		cs.log.Error("failed to start bash via SSH session", "error", err)
		return
	}

	// forward terminal window-size changes from the caller to the machine console
	if resize != nil {
		go func() {
			for w := range resize {
				if w.Width == 0 || w.Height == 0 {
					continue
				}
				if err := sshSession.WindowChange(w.Height, w.Width); err != nil {
					cs.log.Debug("failed to forward window size change", "error", err)
					return
				}
			}
		}()
	}

	// wait till all io is done
	wait()

	cs.log.Info("session terminated, redirection stopped", "machineID", machineID)
}

// terminateIfPublicKeysChanged terminates the session if the machine allocation changed.
// onTerminate is called with the reason before the session is exited, it may be nil.
func (cs *consoleServer) terminateIfPublicKeysChanged(s ssh.Session, metal metal, onTerminate func(error)) {
	machineID := s.User()
	exitSession := func(s ssh.Session, err error) {
		if onTerminate != nil {
			onTerminate(err)
		}
		cs.exitSession(s, err)
	}
	createdAt, ok := cs.createdAts.Load(machineID)
	if !ok {
		_, _ = io.WriteString(s, "machine allocation not known, terminating console session\n")
		cs.log.Info("machine allocation not known, terminating ssh session", "machineID", machineID)
		exitSession(s, fmt.Errorf("machine allocation not known, terminating ssh session"))
		return
	}

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.Context().Done():
			cs.log.Info("connection closed", "machineID", machineID)
			return
		case <-ticker.C:
			cs.log.Info("checking if machine is still owned by the same user", "machineID", machineID)
			m, err := metal.getMachine(s.Context(), machineID)
			if err != nil {
				cs.log.Error("unable to load machine", "machineID", machineID, "error", err)
				exitSession(s, fmt.Errorf("unable to load machine, terminating ssh session"))
				return
			}
			if !m.allocated {
				_, _ = io.WriteString(s, "machine is not allocated anymore, terminating console session\n")
				cs.log.Info("machine is not allocated anymore, terminating ssh session", "machineID", machineID)
				exitSession(s, fmt.Errorf("machine is not allocated anymore, terminating ssh session"))
				return
			}
			if createdAt != m.createdAt.String() {
				_, _ = io.WriteString(s, "machine allocation changed, terminating console session\n")
				cs.log.Info("machine allocation changed, terminating ssh session", "machineID", machineID, "old-ts", createdAt, "new-ts", m.createdAt.String())
				exitSession(s, fmt.Errorf("machine allocation changed, terminating ssh session"))
				return
			}
		}
	}
}

func (cs *consoleServer) exitSession(session ssh.Session, err error) {
	_, _ = io.WriteString(session, err.Error()+"\n")
	if err := session.Exit(1); err != nil {
		cs.log.Error("failed to exit SSH session", "error", err)
	}
}

func (cs *consoleServer) redirectIO(callerSSHSession ssh.Session, machineSSHSession *gossh.Session) func() {
	var wg sync.WaitGroup

	stdin, err := machineSSHSession.StdinPipe()
	if err != nil {
		cs.log.Error("failed to fetch stdin for SSH session", "error", err)
	} else {
		wg.Go(func() {
			_, copyErr := io.Copy(stdin, callerSSHSession)
			if copyErr != nil && !errors.Is(copyErr, io.EOF) {
				cs.log.Error("failed to copy caller stdin to machine", "error", copyErr)
			}
		})
	}

	stdout, err := machineSSHSession.StdoutPipe()
	if err != nil {
		cs.log.Error("failed to fetch stdout for SSH session", "error", err)
	} else {
		wg.Go(func() {
			_, copyErr := io.Copy(callerSSHSession, stdout)
			if copyErr != nil && !errors.Is(copyErr, io.EOF) {
				cs.log.Error("failed to copy machine stdout to caller", "error", copyErr)
			}
		})
	}

	stderr, err := machineSSHSession.StderrPipe()
	if err != nil {
		cs.log.Error("failed to fetch stderr for SSH session", "error", err)
	} else {
		wg.Go(func() {
			_, copyErr := io.Copy(callerSSHSession, stderr)
			if copyErr != nil && !errors.Is(copyErr, io.EOF) {
				cs.log.Error("failed to copy machine stderr to caller", "error", copyErr)
			}
		})
	}

	return wg.Wait
}

func (cs *consoleServer) requestPTY(callerSSHSession ssh.Session, machineSSHSession *gossh.Session) <-chan ssh.Window {
	// use the caller's terminal geometry if a pty was requested, else a sensible default
	pty, resize, ok := callerSSHSession.Pty()
	win := ssh.Window{Width: 80, Height: 40}
	if !ok {
		resize = nil
	} else if pty.Window.Width > 0 && pty.Window.Height > 0 {
		win = pty.Window
	}

	modes := gossh.TerminalModes{
		gossh.ECHO:          0,      // disable echoing
		gossh.TTY_OP_ISPEED: 115200, // input speed in baud
		gossh.TTY_OP_OSPEED: 115200, // output speed in baud
	}

	if err := machineSSHSession.RequestPty("xterm", win.Height, win.Width, modes); err != nil {
		cs.log.Error("failed to request PTY", "error", err)
	}
	return resize
}

func (cs *consoleServer) realConnectMachine(mgmtServiceAddress, machineID string) (func(), *gossh.Session, error) {
	tcpConn, err := cs.connectToManagementNetwork(mgmtServiceAddress)
	if err != nil {
		return nil, nil, err
	}

	sshConn, sshClient, sshSession, err := cs.connectSSH(tcpConn, mgmtServiceAddress, machineID)
	if err != nil {
		if err := tcpConn.Close(); err != nil {
			cs.log.Error("unable to close tcp connection", "error", err)
		}

		return nil, nil, err
	}

	cleanup := func() {
		_ = tcpConn.Close()
		_ = sshSession.Close()
		_ = sshClient.Close()
		_ = sshConn.Close()
	}
	return cleanup, sshSession, nil
}

func (cs *consoleServer) connectSSH(tcpConn *tls.Conn, mgmtServiceAddress, machineID string) (gossh.Conn, *gossh.Client, *gossh.Session, error) {
	sshConfig := &gossh.ClientConfig{
		User:            machineID,
		HostKeyCallback: gossh.FixedHostKey(cs.spec.publicKey),
	}

	sshConn, chans, reqs, err := gossh.NewClientConn(tcpConn, mgmtServiceAddress, sshConfig)
	if err != nil {
		cs.log.Error("failed to open client connection", "mgmt-service address", mgmtServiceAddress, "error", err)
		return nil, nil, nil, err
	}

	sshClient := gossh.NewClient(sshConn, chans, reqs)

	sshSession, err := sshClient.NewSession()
	if err != nil {
		cs.log.Error("failed to create new SSH session", "error", err)
		return nil, nil, nil, err
	}

	return sshConn, sshClient, sshSession, nil
}

func (cs *consoleServer) connectToManagementNetwork(mgmtServiceAddress string) (*tls.Conn, error) {
	tlsConfig := &tls.Config{
		RootCAs:      cs.spec.caCertPool,
		Certificates: []tls.Certificate{cs.spec.clientCert},
		MinVersion:   tls.VersionTLS12,
	}

	tcpConn, err := tls.Dial("tcp", mgmtServiceAddress, tlsConfig)
	if err != nil {
		cs.log.Error("failed to dial via TCP", "address", mgmtServiceAddress, "error", err)
		return nil, err
	}
	cs.log.Info("connect to management network", "remote addr", tcpConn.RemoteAddr())

	return tcpConn, nil
}

func (cs *consoleServer) checkAuthorizedKeys(machine machine, publicKey ssh.PublicKey) error {
	if publicKey == nil {
		return fmt.Errorf("publicKey is nil")
	}
	for _, key := range machine.sshPublicKeys {
		cs.log.Debug("check if public key matches", "machine key", key, "authorized key", publicKey.Type())
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key))
		if err != nil {
			return fmt.Errorf("error parsing public key:%w", err)
		}
		same := ssh.KeysEqual(publicKey, key)
		if same {
			cs.log.Info("found matching public key for machine access", "machineID", machine.id)
			return nil
		}
	}
	return fmt.Errorf("no matching authorized key found for machineID:%s", machine.id)
}

func (cs *consoleServer) noopPublicKeyHandler(ctx ssh.Context, publicKey ssh.PublicKey) error {
	// This publicKeyHandler is only called to ensure the publicKey is stored in the ssh.Session.
	// without a publicKeyHandler it is not stored in the session
	machineID := ctx.User()
	cs.log.Info("evaluating machine console access with public key access", "machineID", machineID)
	return nil
}

func forceFromSessionEnv(s ssh.Session) bool {
	for _, env := range s.Environ() {
		if v, found := strings.CutPrefix(env, api.ForceEnv+"="); found {
			return v == "true"
		}
	}
	return false
}

func tokenAndProjectFromSessionEnv(s ssh.Session) (string, string) {
	var (
		token   string
		project string
	)
	for _, env := range s.Environ() {
		_, t, tfound := strings.Cut(env, api.OidcTokenEnv+"=")
		if tfound {
			token = t
		}
		_, p, pfound := strings.Cut(env, api.ProjectEnv+"=")
		if pfound {
			project = p
		}
	}

	return token, project
}
