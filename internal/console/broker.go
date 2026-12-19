package console

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/metal-stack/api/go/client"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	"github.com/metal-stack/api/go/metalstack/infra/v2/infrav2connect"
)

const (
	// maxConsoleDataSize is the maximum size of a single ConsoleData frame, larger writes are split.
	maxConsoleDataSize = 32 * 1024
)

var (
	errConsoleInUse    = errors.New("console already in use")
	errForceTakeover   = errors.New("console session was taken over by an admin")
	errBrokerCancelled = errors.New("console session cancelled")
)

type (
	// infraTokenValidator returns an error if the given token is not allowed to act as metal-bmc.
	infraTokenValidator func(ctx context.Context, token string) error

	sessionStream = connect.BidiStream[infrav2.ConsoleServiceSessionRequest, infrav2.ConsoleServiceSessionResponse]

	// bmcConn is a connected metal-bmc with an open WaitForConsoleSession stream.
	bmcConn struct {
		id        string
		partition string
		peer      string
		commands  chan *infrav2.OpenConsoleSession
		// gone is closed once the WaitForConsoleSession stream ended.
		gone chan struct{}
	}

	// attachment is the Session stream metal-bmc opened for a pending session.
	attachment struct {
		stream *sessionStream
		attach *infrav2.ConsoleAttach
		// done is closed by the session owner once it stops using the stream,
		// which lets the Session handler return.
		done     chan struct{}
		doneOnce sync.Once
	}

	pendingSession struct {
		attached chan *attachment
	}

	activeSession struct {
		id     string
		cancel context.CancelCauseFunc
		// released is closed after the session is removed from the broker.
		released chan struct{}
	}

	openRequest struct {
		machineID string
		partition string
		size      *infrav2.TerminalSize
		force     bool
	}

	// broker keeps track of connected metal-bmc and active console sessions.
	// It implements the ConsoleService served to metal-bmc.
	broker struct {
		log      *slog.Logger
		validate infraTokenValidator

		keepaliveInterval  time.Duration
		revalidateInterval time.Duration
		attachTimeout      time.Duration

		mu      sync.Mutex
		bmcs    map[string]map[string]*bmcConn // partition -> bmc id -> bmc
		pending map[string]*pendingSession     // session id -> pending session
		active  map[string]*activeSession      // machine id -> active session
	}
)

var _ infrav2connect.ConsoleServiceHandler = &broker{}

func newBroker(log *slog.Logger, validate infraTokenValidator) *broker {
	return &broker{
		log:                log,
		validate:           validate,
		keepaliveInterval:  30 * time.Second,
		revalidateInterval: 5 * time.Minute,
		attachTimeout:      10 * time.Second,
		bmcs:               map[string]map[string]*bmcConn{},
		pending:            map[string]*pendingSession{},
		active:             map[string]*activeSession{},
	}
}

// newInfraTokenValidator validates a metal-bmc token by calling metal-apiserver with it.
func newInfraTokenValidator(apiServerURL string) infraTokenValidator {
	return func(ctx context.Context, token string) error {
		if token == "" {
			return connect.NewError(connect.CodeUnauthenticated, errors.New("no token given"))
		}

		c, err := client.New(&client.DialConfig{
			BaseURL: apiServerURL,
			Token:   token,
		})
		if err != nil {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("unable to create metal-apiserver client: %w", err))
		}

		resp, err := c.Apiv2().Method().TokenScopedList(ctx, &apiv2.MethodServiceTokenScopedListRequest{})
		if err != nil {
			return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("token validation failed: %w", err))
		}

		if !allowsConsoleService(resp) {
			return connect.NewError(connect.CodePermissionDenied, errors.New("token is not allowed to call the console service"))
		}

		return nil
	}
}

// consoleServiceProcedures must all be granted to a token which acts as metal-bmc.
var consoleServiceProcedures = []string{
	infrav2connect.ConsoleServiceWaitForConsoleSessionProcedure,
	infrav2connect.ConsoleServiceSessionProcedure,
}

// allowsConsoleService returns true if the token either has the infra editor role
// or was granted all console service methods as infra permissions, which is how
// metal-bmc tokens are usually created.
func allowsConsoleService(resp *apiv2.MethodServiceTokenScopedListResponse) bool {
	if resp.GetInfraRole() == apiv2.InfraRole_INFRA_ROLE_EDITOR {
		return true
	}

	granted := map[string]bool{}
	for _, p := range resp.GetPermissions() {
		// infra permissions are not bound to a subject
		if p.GetSubject() != "" && p.GetSubject() != "*" {
			continue
		}
		for _, m := range p.GetMethods() {
			granted[m] = true
		}
	}

	for _, m := range consoleServiceProcedures {
		if !granted[m] {
			return false
		}
	}

	return true
}

func bearerToken(ctx context.Context) string {
	info, ok := connect.CallInfoForHandlerContext(ctx)
	if !ok {
		return ""
	}
	token, _ := strings.CutPrefix(info.RequestHeader().Get("Authorization"), "Bearer ")
	return token
}

func peerAddr(ctx context.Context) string {
	info, ok := connect.CallInfoForHandlerContext(ctx)
	if !ok {
		return ""
	}
	return info.Peer().Addr
}

// WaitForConsoleSession is called by metal-bmc and kept open to receive session open requests.
func (b *broker) WaitForConsoleSession(ctx context.Context, req *infrav2.WaitForConsoleSessionRequest, stream *connect.ServerStream[infrav2.WaitForConsoleSessionResponse]) error {
	token := bearerToken(ctx)
	if err := b.validate(ctx, token); err != nil {
		return err
	}
	if err := protovalidate.Validate(req); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	bmc := &bmcConn{
		id:        uuid.NewString(),
		partition: req.Partition,
		peer:      peerAddr(ctx),
		commands:  make(chan *infrav2.OpenConsoleSession),
		gone:      make(chan struct{}),
	}
	log := b.log.With("bmc", bmc.id, "partition", bmc.partition, "peer", bmc.peer)

	b.register(bmc)
	defer b.unregister(bmc)

	log.Info("metal-bmc connected")
	defer log.Info("metal-bmc disconnected")

	keepalive := time.NewTicker(b.keepaliveInterval)
	defer keepalive.Stop()
	revalidate := time.NewTicker(b.revalidateInterval)
	defer revalidate.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case open := <-bmc.commands:
			if err := stream.Send(&infrav2.WaitForConsoleSessionResponse{
				Command: &infrav2.WaitForConsoleSessionResponse_Open{Open: open},
			}); err != nil {
				return err
			}
		case <-keepalive.C:
			if err := stream.Send(&infrav2.WaitForConsoleSessionResponse{
				Command: &infrav2.WaitForConsoleSessionResponse_Keepalive{Keepalive: &infrav2.ConsoleKeepalive{}},
			}); err != nil {
				return err
			}
		case <-revalidate.C:
			if err := b.validate(ctx, token); err != nil {
				log.Warn("metal-bmc token is not valid anymore, closing stream", "error", err)
				return err
			}
		}
	}
}

// Session is opened by metal-bmc in response to an OpenConsoleSession.
func (b *broker) Session(ctx context.Context, stream *sessionStream) error {
	if err := b.validate(ctx, bearerToken(ctx)); err != nil {
		return err
	}

	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if err := protovalidate.Validate(first); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	attach := first.GetAttach()
	if attach == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("first message must be an attach"))
	}

	b.mu.Lock()
	p, ok := b.pending[attach.SessionId]
	delete(b.pending, attach.SessionId)
	b.mu.Unlock()

	if !ok {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("no pending session with id %s", attach.SessionId))
	}

	a := &attachment{
		stream: stream,
		attach: attach,
		done:   make(chan struct{}),
	}
	// attached is buffered, this never blocks
	p.attached <- a

	// the stream must stay usable until the session owner is done with it,
	// if metal-bmc goes away the owner notices through a failing Receive.
	<-a.done
	return nil
}

func (a *attachment) release() {
	a.doneOnce.Do(func() { close(a.done) })
}

func (b *broker) register(bmc *bmcConn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.bmcs[bmc.partition] == nil {
		b.bmcs[bmc.partition] = map[string]*bmcConn{}
	}
	b.bmcs[bmc.partition][bmc.id] = bmc
}

func (b *broker) unregister(bmc *bmcConn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.bmcs[bmc.partition], bmc.id)
	close(bmc.gone)
	if len(b.bmcs[bmc.partition]) == 0 {
		delete(b.bmcs, bmc.partition)
	}
}

// hasPartition returns true if at least one metal-bmc of the partition is connected.
func (b *broker) hasPartition(partition string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.bmcs[partition]) > 0
}

func (b *broker) candidates(partition string) []*bmcConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	var result []*bmcConn
	for _, bmc := range b.bmcs[partition] {
		result = append(result, bmc)
	}
	rand.Shuffle(len(result), func(i, j int) { result[i], result[j] = result[j], result[i] })
	return result
}

// claim reserves the console of a machine, with force an existing session is cancelled and awaited.
func (b *broker) claim(ctx context.Context, machineID string, force bool) (*activeSession, context.Context, error) {
	for {
		b.mu.Lock()
		existing, ok := b.active[machineID]
		if !ok {
			sctx, cancel := context.WithCancelCause(ctx)
			s := &activeSession{
				id:       uuid.NewString(),
				cancel:   cancel,
				released: make(chan struct{}),
			}
			b.active[machineID] = s
			b.mu.Unlock()
			return s, sctx, nil
		}
		b.mu.Unlock()

		if !force {
			return nil, nil, errConsoleInUse
		}

		existing.cancel(errForceTakeover)
		select {
		case <-existing.released:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func (b *broker) unclaim(machineID string, s *activeSession) {
	b.mu.Lock()
	if b.active[machineID] == s {
		delete(b.active, machineID)
	}
	b.mu.Unlock()
	s.cancel(errBrokerCancelled)
	close(s.released)
}

// open claims the console of the machine and asks the metal-bmc of the machine's partition to attach to it,
// trying the next metal-bmc if one does not answer or fails with a retryable error.
func (b *broker) open(ctx context.Context, req openRequest) (*consoleStream, error) {
	s, sctx, err := b.claim(ctx, req.machineID, req.force)
	if err != nil {
		return nil, err
	}

	bmcs := b.candidates(req.partition)
	if len(bmcs) == 0 {
		b.unclaim(req.machineID, s)
		return nil, fmt.Errorf("no metal-bmc connected for partition %s", req.partition)
	}

	var errs []error
	for _, bmc := range bmcs {
		a, err := b.attach(sctx, bmc, req)
		if err != nil {
			b.log.Warn("unable to attach console", "machineID", req.machineID, "bmc", bmc.id, "error", err)
			errs = append(errs, err)
			var final *finalAttachError
			if errors.As(err, &final) || sctx.Err() != nil {
				break
			}
			continue
		}

		c := &consoleStream{
			ctx: sctx,
			bmc: bmc,
			a:   a,
		}
		c.release = sync.OnceFunc(func() {
			// no Send must happen once the Session handler returned
			c.sendMu.Lock()
			c.closed = true
			c.sendMu.Unlock()
			a.release()
			b.unclaim(req.machineID, s)
		})
		return c, nil
	}

	b.unclaim(req.machineID, s)
	return nil, fmt.Errorf("unable to attach console of machine %s: %w", req.machineID, errors.Join(errs...))
}

type finalAttachError struct {
	err *infrav2.ConsoleAttachError
}

func (e *finalAttachError) Error() string {
	return fmt.Sprintf("%s: %s", e.err.Reason, e.err.Message)
}

func isFinalAttachError(reason infrav2.ConsoleAttachErrorReason) bool {
	switch reason {
	case infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_MACHINE_NOT_IN_PARTITION,
		infrav2.ConsoleAttachErrorReason_CONSOLE_ATTACH_ERROR_REASON_SOL_BUSY:
		return true
	default:
		return false
	}
}

func (b *broker) attach(ctx context.Context, bmc *bmcConn, req openRequest) (*attachment, error) {
	var (
		sessionID = uuid.NewString()
		p         = &pendingSession{attached: make(chan *attachment, 1)}
		timeout   = time.NewTimer(b.attachTimeout)
	)
	defer timeout.Stop()

	b.mu.Lock()
	b.pending[sessionID] = p
	b.mu.Unlock()

	cleanup := func() {
		b.mu.Lock()
		delete(b.pending, sessionID)
		b.mu.Unlock()
		// the Session handler may have taken the pending session right before it was deleted
		select {
		case a := <-p.attached:
			a.release()
		default:
		}
	}

	select {
	case bmc.commands <- &infrav2.OpenConsoleSession{
		SessionId:   sessionID,
		MachineUuid: req.machineID,
		InitialSize: req.size,
		Force:       req.force,
	}:
	case <-bmc.gone:
		cleanup()
		return nil, errors.New("metal-bmc disconnected")
	case <-timeout.C:
		cleanup()
		return nil, errors.New("timeout sending open session request")
	case <-ctx.Done():
		cleanup()
		return nil, context.Cause(ctx)
	}

	select {
	case a := <-p.attached:
		if a.attach.Error != nil {
			a.release()
			if isFinalAttachError(a.attach.Error.Reason) {
				return nil, &finalAttachError{err: a.attach.Error}
			}
			return nil, fmt.Errorf("%s: %s", a.attach.Error.Reason, a.attach.Error.Message)
		}
		return a, nil
	case <-timeout.C:
		cleanup()
		return nil, errors.New("timeout waiting for metal-bmc to attach")
	case <-ctx.Done():
		cleanup()
		return nil, context.Cause(ctx)
	}
}

// consoleStream is an attached console session, owned by one ssh session.
type consoleStream struct {
	// ctx is cancelled if the session is taken over by force.
	ctx     context.Context
	bmc     *bmcConn
	a       *attachment
	sendMu  sync.Mutex
	closed  bool
	release func()
}

var errStreamClosed = errors.New("console stream closed")

// Write sends user input to the machine.
func (c *consoleStream) Write(p []byte) (int, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return 0, errStreamClosed
	}

	written := 0
	for len(p) > 0 {
		n := min(len(p), maxConsoleDataSize)
		if err := c.a.stream.Send(&infrav2.ConsoleServiceSessionResponse{
			Payload: &infrav2.ConsoleServiceSessionResponse_Data{Data: &infrav2.ConsoleData{Data: p[:n]}},
		}); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Resize sends a terminal size change to the machine.
func (c *consoleStream) Resize(width, height int) error {
	size, ok := terminalSize(width, height)
	if !ok {
		return nil
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return errStreamClosed
	}
	return c.a.stream.Send(&infrav2.ConsoleServiceSessionResponse{
		Payload: &infrav2.ConsoleServiceSessionResponse_Resize{Resize: size},
	})
}

// Receive returns the next message sent by metal-bmc.
func (c *consoleStream) Receive() (*infrav2.ConsoleServiceSessionRequest, error) {
	msg, err := c.a.stream.Receive()
	if err != nil {
		return nil, err
	}
	if err := protovalidate.Validate(msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// Close ends the session, metal-bmc sees the stream closing and deactivates the console.
func (c *consoleStream) Close() {
	c.release()
}

// terminalSize returns the terminal size if it is within the allowed bounds.
func terminalSize(width, height int) (*infrav2.TerminalSize, bool) {
	if width < 1 || height < 1 || width > 1000 || height > 1000 {
		return nil, false
	}
	return &infrav2.TerminalSize{Width: uint32(width), Height: uint32(height)}, true // nolint:gosec
}
