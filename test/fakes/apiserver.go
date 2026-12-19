package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	adminv2 "github.com/metal-stack/api/go/metalstack/admin/v2"
	"github.com/metal-stack/api/go/metalstack/admin/v2/adminv2connect"
	apiv2 "github.com/metal-stack/api/go/metalstack/api/v2"
	"github.com/metal-stack/api/go/metalstack/api/v2/apiv2connect"
	infrav2 "github.com/metal-stack/api/go/metalstack/infra/v2"
	"github.com/metal-stack/api/go/metalstack/infra/v2/infrav2connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Machine1 is in partition-1, which is served by the metal-bmc of the test environment.
	Machine1 = "00000000-0000-0000-0000-000000000001"
	// Machine2 is in partition-2, no metal-bmc is connected for it.
	Machine2 = "00000000-0000-0000-0000-000000000002"

	// Project1 owns both machines, the user token is a member of it.
	Project1 = "11111111-1111-1111-1111-111111111111"

	// BMCAddress of the fake bmc of every machine, go-hal does redfish on https://<host> and runs virsh console <host:port>.
	BMCAddress = "fake-bmc:623"
)

type tokenKindKey struct{}

// fakeAPIServer implements the parts of the metal-apiserver which are used by metal-console and metal-bmc.
type fakeAPIServer struct {
	log      *slog.Logger
	tokens   map[string]string // token -> kind
	machines map[string]*apiv2.Machine
	sshKeys  []string
}

func serveAPIServer(log *slog.Logger, dir, addr string) error {
	tokens := map[string]string{}
	for _, kind := range tokenKinds {
		b, err := os.ReadFile(filepath.Join(dir, "tokens", kind))
		if err != nil {
			return fmt.Errorf("unable to read token, run fakes init first: %w", err)
		}
		tokens[strings.TrimSpace(string(b))] = kind
	}

	userKey, err := os.ReadFile(filepath.Join(dir, "ssh", "user-key.pub"))
	if err != nil {
		return err
	}

	f := &fakeAPIServer{
		log:     log,
		tokens:  tokens,
		sshKeys: []string{strings.TrimSpace(string(userKey))},
	}
	f.machines = map[string]*apiv2.Machine{
		Machine1: f.machine(Machine1, "partition-1"),
		Machine2: f.machine(Machine2, "partition-2"),
	}

	interceptors := connect.WithInterceptors(&authInterceptor{f: f})

	mux := http.NewServeMux()
	mux.Handle(apiv2connect.NewMethodServiceHandler(&methodService{f: f}, interceptors))
	mux.Handle(apiv2connect.NewMachineServiceHandler(&machineService{f: f}, interceptors))
	mux.Handle(adminv2connect.NewMachineServiceHandler(&adminMachineService{f: f}, interceptors))
	mux.Handle(infrav2connect.NewBMCServiceHandler(&bmcService{f: f}, interceptors))
	mux.Handle(infrav2connect.NewComponentServiceHandler(&componentService{f: f}, interceptors))

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	s := &http.Server{
		Addr:              addr,
		Handler:           mux,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Info("starting fake metal-apiserver", "addr", addr, "machines", []string{Machine1, Machine2})
	return s.ListenAndServe()
}

func (f *fakeAPIServer) machine(id, partition string) *apiv2.Machine {
	allocated := time.Now().Add(-time.Hour)
	return &apiv2.Machine{
		Uuid:      id,
		Partition: &apiv2.Partition{Id: partition},
		Allocation: &apiv2.MachineAllocation{
			Uuid:           id,
			Meta:           &apiv2.Meta{CreatedAt: timestamppb.New(allocated)},
			Name:           "machine-" + id[len(id)-1:],
			Project:        Project1,
			AllocationType: apiv2.MachineAllocationType_MACHINE_ALLOCATION_TYPE_MACHINE,
			SshPublicKeys:  f.sshKeys,
		},
		RecentProvisioningEvents: &apiv2.MachineRecentProvisioningEvents{
			Events: []*apiv2.MachineProvisioningEvent{
				{
					Time:  timestamppb.New(allocated.Add(time.Minute)),
					Event: apiv2.MachineProvisioningEventType_MACHINE_PROVISIONING_EVENT_TYPE_PHONED_HOME,
				},
			},
		},
	}
}

func tokenKind(ctx context.Context) string {
	kind, _ := ctx.Value(tokenKindKey{}).(string)
	return kind
}

func requireKind(ctx context.Context, kinds ...string) error {
	kind := tokenKind(ctx)
	if slices.Contains(kinds, kind) {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("token %q is not allowed to call this method", kind))
}

// authInterceptor rejects unknown tokens and logs every call.
type authInterceptor struct {
	f *fakeAPIServer
}

func (a *authInterceptor) authenticate(ctx context.Context, procedure string, header http.Header) (context.Context, error) {
	token, _ := strings.CutPrefix(header.Get("Authorization"), "Bearer ")
	kind, ok := a.f.tokens[token]
	if !ok {
		a.f.log.Warn("rejected call with unknown token", "procedure", procedure)
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("unknown token"))
	}
	a.f.log.Info("call", "procedure", procedure, "token", kind)
	return context.WithValue(ctx, tokenKindKey{}, kind), nil
}

func (a *authInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, err := a.authenticate(ctx, req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (a *authInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (a *authInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := a.authenticate(ctx, conn.Spec().Procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}

type methodService struct {
	apiv2connect.UnimplementedMethodServiceHandler
	f *fakeAPIServer
}

func (m *methodService) TokenScopedList(ctx context.Context, _ *apiv2.MethodServiceTokenScopedListRequest) (*apiv2.MethodServiceTokenScopedListResponse, error) {
	switch tokenKind(ctx) {
	case tokenAdmin:
		return &apiv2.MethodServiceTokenScopedListResponse{AdminRole: apiv2.AdminRole_ADMIN_ROLE_EDITOR.Enum()}, nil
	case tokenUser:
		return &apiv2.MethodServiceTokenScopedListResponse{
			ProjectRoles: map[string]apiv2.ProjectRole{Project1: apiv2.ProjectRole_PROJECT_ROLE_OWNER},
		}, nil
	case tokenBMC:
		// like the token metal-roles creates for metal-bmc, infra permissions are not bound to a subject
		return &apiv2.MethodServiceTokenScopedListResponse{
			Permissions: []*apiv2.MethodPermission{
				{Subject: "", Methods: []string{"/metalstack.api.v2.TokenService/Refresh"}},
				{Subject: "", Methods: []string{
					"/metalstack.infra.v2.ComponentService/Ping",
					infrav2connect.BMCServiceBMCCommandDoneProcedure,
					infrav2connect.BMCServiceUpdateBMCInfoProcedure,
					infrav2connect.BMCServiceWaitForBMCCommandProcedure,
					infrav2connect.BMCServiceGetMachineBMCProcedure,
					infrav2connect.ConsoleServiceWaitForConsoleSessionProcedure,
					infrav2connect.ConsoleServiceSessionProcedure,
				}},
			},
		}, nil
	default:
		return &apiv2.MethodServiceTokenScopedListResponse{}, nil
	}
}

type machineService struct {
	apiv2connect.UnimplementedMachineServiceHandler
	f *fakeAPIServer
}

func (m *machineService) Get(ctx context.Context, req *apiv2.MachineServiceGetRequest) (*apiv2.MachineServiceGetResponse, error) {
	if err := requireKind(ctx, tokenUser, tokenAdmin); err != nil {
		return nil, err
	}
	machine, ok := m.f.machines[req.Uuid]
	if !ok || machine.Allocation.Project != req.Project {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("machine %q not found in project %q", req.Uuid, req.Project))
	}
	return &apiv2.MachineServiceGetResponse{Machine: machine}, nil
}

type adminMachineService struct {
	adminv2connect.UnimplementedMachineServiceHandler
	f *fakeAPIServer
}

func (m *adminMachineService) Get(ctx context.Context, req *adminv2.MachineServiceGetRequest) (*adminv2.MachineServiceGetResponse, error) {
	if err := requireKind(ctx, tokenAdmin); err != nil {
		return nil, err
	}
	machine, ok := m.f.machines[req.Uuid]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("machine %q not found", req.Uuid))
	}
	return &adminv2.MachineServiceGetResponse{Machine: machine}, nil
}

type bmcService struct {
	infrav2connect.UnimplementedBMCServiceHandler
	f *fakeAPIServer
}

func (b *bmcService) UpdateBMCInfo(ctx context.Context, _ *infrav2.UpdateBMCInfoRequest) (*infrav2.UpdateBMCInfoResponse, error) {
	if err := requireKind(ctx, tokenBMC); err != nil {
		return nil, err
	}
	return &infrav2.UpdateBMCInfoResponse{}, nil
}

func (b *bmcService) WaitForBMCCommand(ctx context.Context, _ *infrav2.WaitForBMCCommandRequest, _ *connect.ServerStream[infrav2.WaitForBMCCommandResponse]) error {
	if err := requireKind(ctx, tokenBMC); err != nil {
		return err
	}
	// no bmc commands are issued in the test environment
	<-ctx.Done()
	return nil
}

func (b *bmcService) BMCCommandDone(ctx context.Context, _ *infrav2.BMCCommandDoneRequest) (*infrav2.BMCCommandDoneResponse, error) {
	if err := requireKind(ctx, tokenBMC); err != nil {
		return nil, err
	}
	return &infrav2.BMCCommandDoneResponse{}, nil
}

func (b *bmcService) GetMachineBMC(ctx context.Context, req *infrav2.GetMachineBMCRequest) (*infrav2.GetMachineBMCResponse, error) {
	if err := requireKind(ctx, tokenBMC); err != nil {
		return nil, err
	}
	machine, ok := b.f.machines[req.Uuid]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("machine %q not found", req.Uuid))
	}
	return &infrav2.GetMachineBMCResponse{
		BmcDetails: &apiv2.MachineBMCDetails{
			Uuid:      machine.Uuid,
			Partition: machine.Partition.Id,
			BmcReport: &apiv2.MachineBMCReport{
				Uuid: machine.Uuid,
				Bmc: &apiv2.MachineBMC{
					Address:  BMCAddress,
					User:     "metal",
					Password: "secret",
				},
			},
		},
	}, nil
}

type componentService struct {
	infrav2connect.UnimplementedComponentServiceHandler
	f *fakeAPIServer
}

func (c *componentService) Ping(_ context.Context, req *infrav2.ComponentServicePingRequest) (*infrav2.ComponentServicePingResponse, error) {
	c.f.log.Info("ping", "component", req.Type.String(), "identifier", req.Identifier)
	return &infrav2.ComponentServicePingResponse{}, nil
}
