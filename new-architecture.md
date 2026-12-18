# Connection Architecture V2

A new way to establish the connection between `metalctlv2 console <machine-uuid>` and the target ipmi interface of that machine.

## Current connection architecture

The current connection flow starts at the metal-console, which looks up the management server ip of the partition of the machine uuid, then a socket connection is established via https to metal-bmc, which then forwards this to a ipmitool execution of the SOL command.

This requires a open socket in the partition which is not ideal from a security standpoint. We want no open socket in a partition.

## New architecture

Every metal-bmc in every partition (two per partition by default) opens a connectrpc stream to metal-console in the control plane. metal-console runs as a single instance.

When a console request comes into metal-console, it still looks up the machine at metal-apiserver, picks one of the connected metal-bmc of the machine's partition and asks it to open a session stream. Console traffic is then forwarded through that stream to the `ipmitool sol activate` process on metal-bmc.

```text
User --ssh:2222--> metal-console <--WaitForConsoleSession (server stream)-- metal-bmc --ipmitool sol--> machine BMC
                                 <--Session (bidi stream, per session)----
```

All connections are initiated by metal-bmc, no listening socket in the partition is required.

### Scope

Only the metal-console <-> metal-bmc link changes. The user facing SSH server on port `2222`, the machine id as ssh user, the `LC_METAL_STACK_OIDC_TOKEN` environment variable and all authorization checks in `sessionHandler` (admin, authorized keys, firewall restriction, re-check of the allocation every 20s) stay as they are.

### API

Defined in `metal-stack/api` as `proto/metalstack/infra/v2/console.proto` (branch `console-stream`), served by metal-console, not by metal-apiserver.

- `ConsoleService.WaitForConsoleSession(WaitForConsoleSessionRequest{partition}) returns (stream WaitForConsoleSessionResponse)`
  - long lived control stream, kept open by every metal-bmc
  - carries `OpenConsoleSession{session_id, machine_uuid, initial_size, force}` and `ConsoleKeepalive` (every 30s)
- `ConsoleService.Session(stream ConsoleServiceSessionRequest) returns (stream ConsoleServiceSessionResponse)`
  - one bidi stream per console session, opened by metal-bmc after receiving `OpenConsoleSession`
  - metal-bmc -> metal-console: first message `ConsoleAttach{session_id, error?}`, then `ConsoleData` (console output) and finally `ConsoleExit{code}`
  - metal-console -> metal-bmc: `ConsoleData` (user input) and `TerminalSize` (resize)
- Typed frames, no inner SSH connection between metal-console and metal-bmc anymore. `ConsoleData` is limited to 32KiB, larger writes are split. Terminal width/height are validated to `1..1000`.
- Both rpcs require `INFRA_ROLE_EDITOR` and are `AUDITING_EXCLUDED`, the session stream carries keystrokes which may contain secrets.
- metal-console accepts a metal-bmc token if it has `INFRA_ROLE_EDITOR` or was granted both ConsoleService methods as infra method permissions (how metal-roles creates metal-bmc tokens). It checks this through `MethodService.TokenScopedList`.
- `ConsoleService` is excluded from the generated bundled clients because they all use the metal-apiserver base url. metal-bmc creates `infrav2connect.NewConsoleServiceClient` itself from a new `--console-url` setting.

### Authentication of metal-bmc

- metal-bmc uses the same infra token it already uses for the `BMCService` at metal-apiserver.
- metal-console validates the token by calling metal-apiserver with it on connect of the control stream and re-validates it periodically, the stream is closed if the token was revoked. The token must have `infra_role` >= `EDITOR`.
- Tokens contain no partition information, so the partition is self-asserted by metal-bmc in `WaitForConsoleSessionRequest`, exactly the same trust model as `BMCService.WaitForBMCCommand`. A follow-up issue should introduce partition scoped infra tokens to harden both services.

### Session handling in metal-console

- metal-console keeps an in-memory map of connected metal-bmc per partition and of active sessions per machine.
- Only one session per machine is allowed, a second request is rejected with "console already in use". Admins may set `LC_METAL_STACK_CONSOLE_FORCE=true` in the ssh environment, which closes the existing session first and passes `force` to metal-bmc.
- metal-bmc selection: random among the connected metal-bmc of the partition. If no `ConsoleAttach` arrives within 10s, or the attach error is retryable, the next one is tried. If none is left the user gets "no metal-bmc connected for partition X".
- metal-console writes its own structured audit log entry on session open and close: user, machine, metal-bmc, duration and termination reason (user disconnect, exit, force takeover, re-authorization failure).

### Session handling in metal-bmc

- Only the machine uuid is sent, metal-bmc looks up the BMC address and credentials itself. No credentials pass the stream.
- metal-bmc rejects machines which are not in its partition (`CONSOLE_ATTACH_ERROR_REASON_MACHINE_NOT_IN_PARTITION`, final).
- If a SOL session is already active, e.g. started outside of metal-console, metal-bmc reports `CONSOLE_ATTACH_ERROR_REASON_SOL_BUSY` (final), unless `force` is set, then it runs `sol deactivate` first.
- `CONSOLE_ATTACH_ERROR_REASON_BMC_UNREACHABLE` and `CONSOLE_ATTACH_ERROR_REASON_INTERNAL` are retryable on the other metal-bmc.

### Teardown

- User disconnects or a periodic re-authorization fails: metal-console cancels the `Session` stream, metal-bmc runs `sol deactivate`.
- `ipmitool` exits: metal-bmc sends `ConsoleExit{code}` and closes the stream, metal-console exits the user's ssh session with that code.
- A dropped control stream does not affect running sessions of that metal-bmc, new sessions are routed to the other one.

### Deployment

- metal-console: single replica, deployment strategy `Recreate`. Active sessions are dropped on redeploy, metal-bmc reconnects with backoff. Running multiple replicas would require shared session state and is out of scope.
- metal-console serves connectrpc on `METAL_CONSOLE_GRPC_PORT` (default `8080`, h2c) behind the existing control plane ingress with h2/grpc backend and long stream timeouts (>= 1h).
- metal-bmc session streams use HTTP/2 PING (`ReadIdleTimeout`) to survive idle typing gaps.

### Migration

- Release N: metal-console uses the stream if a metal-bmc of the partition is connected and falls back to the legacy TLS+SSH dial otherwise, controlled by `METAL_CONSOLE_LEGACY_FALLBACK` (default `true`, the BMC mTLS certificates are only required while it is enabled). metal-console and metal-bmc can be rolled out independently.
- Release N+1: the fallback, the BMC mTLS settings in `spec.go` and the listening port in metal-bmc are removed.
