# Daemon Bootstrap & IPC Lifecycle

## 1. Overview

KubeVPN runs two long-lived background daemons — an unprivileged **user daemon** and a
privileged **root (sudo) daemon** — that the CLI talks to over local Unix-domain-socket gRPC.
This document covers the *mechanics* of those processes: how a daemon binds its socket, writes
its PID file, serves gRPC (with HTTP downgrade), detects its own staleness, and how the client
side caches connections, negotiates versions, and spawns daemons on demand.

The *responsibility split* (which RPC runs where) is in
[02-dual-daemon.md](02-dual-daemon.md) and [14-rpc-daemon-mapping.md](14-rpc-daemon-mapping.md);
this doc is the process/transport layer beneath them.

Server side: `SvrOption` (`pkg/daemon/daemon.go`), launched by `CmdDaemon`
(`cmd/kubevpn/cmds/daemon.go`). Client side: `GetClient` / `GetReadOnlyClient` /
`StartupDaemon` / `runDaemon` (`pkg/daemon/client.go`).

## 2. Two Processes, Fixed Paths

Each daemon owns a fixed triple of files under the kubevpn config dir, keyed by privilege:

| | User daemon | Root daemon |
|---|---|---|
| Socket | `user_daemon.sock` | `root_daemon.sock` |
| PID file | `user_daemon.pid` | `root_daemon.pid` |
| Log file | `user_daemon.log` | `root_daemon.log` |
| pprof port | `config.PProfPort` | `config.SudoPProfPort` |

Resolved via `config.GetSockPath/GetPidPath/GetDaemonLogPath(isSudo)`. The `--sudo` flag on
`kubevpn daemon` selects which side this process is.

The user-owned `~/.kubevpn` directory tree is created and migrated to `0700`; sensitive files
(the persisted DB, client ID, config, and temporary kubeconfigs) use `0600`. Only the
unprivileged startup path performs permission migration — the root daemon shares these paths
but never recursively changes their ownership or permissions. Socket files remain `0666` so the
unprivileged user daemon can connect to the root-owned socket, while the `0700` parent directory
blocks other OS users. Windows ACLs are separate from these POSIX modes.

## 3. Server Startup (`SvrOption.Start`)

```
Start(ctx)
  ├── acquire role instance lock       ── held until Serve exits; second process fails fast
  ├── probe pre-existing socket        ── reclaim only refused socket + dead PID; timeouts preserve it
  ├── initLogging(isSudo)              ── lumberjack rotating file; wire logrus/klog/gvisor/plog
  ├── remove stale socket; net.Listen("unix", sockPath)
  │     └── SetUnlinkOnClose(false)   ── do NOT unlink on close (stale-detection owns the file)
  ├── go detectUnixSocksFile(ctx)     ── self-staleness watchdog (§5)
  ├── chmod socket 0666 (FileModeSocket)   ── user→root IPC; private parent blocks other UIDs
  ├── writePIDToFile(isSudo)          ── os.Getpid() → pid file (FileModeFile 0644)
  ├── grpc.NewServer(
  │       ChainUnary : UnaryPanicHandler → UnaryClassifyInterceptor
  │       ChainStream: StreamPanicHandler → StreamClassifyInterceptor)
  ├── admin.Register + health server + reflection.Register
  ├── h2c downgrading http.Server (§4)
  ├── svr = action.Server{Cancel: cleanup, IsSudo, GetClient, LogFile, ID}
  │     └── if !IsSudo: startRecoveryHealth(healthServer, RestoreAndReconcile)
  │         └── recovery health NOT_SERVING until replay returns, then SERVING
  ├── RegisterDaemonServer(grpc, svr)
  └── downgradingServer.Serve(lis)    ── blocks until ctx cancel / Close
```

The interceptor order matters: the **panic handler is outermost** (turns panics into
`codes.Internal`), then the **classify interceptor** maps remaining handler errors to gRPC status
codes carrying exit-code detail — see [31-exit-codes.md](31-exit-codes.md) and
[13-logging-architecture.md](13-logging-architecture.md).

`cleanup` (passed as `action.Server.Cancel`) quits the server, closes the HTTP server (required
or the daemon will not exit), and closes the log file.

## 4. Single Port, gRPC + HTTP (`createDowngradingHandler` / h2c)

The daemon serves both gRPC and plain HTTP on the one Unix socket. `createDowngradingHandler`
routes by request shape:

- `ProtoMajor == 2` **and** `Content-Type: application/grpc` → the gRPC server.
- everything else → `http.DefaultServeMux` (used by the SSH WebSocket terminal handlers in
  `pkg/daemon/handler`, registered via blank import — see [15-ssh-architecture.md](15-ssh-architecture.md)).

It is wrapped in `h2c.NewHandler` so HTTP/2 works **without TLS** (cleartext) over the local
socket. `GetTCPClient` returns a raw `net.Conn` to the same socket for the HTTP/WebSocket path.

## 5. Self-Staleness Watchdog (`detectUnixSocksFile`)

A daemon stops itself if it becomes stale. Two triggers run concurrently:

1. **fsnotify** watcher on the PID file — reacts to changes immediately.
2. **2-second poll** loop — a fallback heartbeat.

Both run the same check `f()`:
- socket file gone (`os.ErrNotExist`) ⇒ `Stop()`.
- otherwise dial the socket (uncached) and call `Identify`; if the returned `ID` differs from this
  process's random `ID` ⇒ a newer daemon took over ⇒ `Stop()`.

The `ID` is a 32-byte random base64 string generated per process in `CmdDaemon.PreRunE`. This is
why `SetUnlinkOnClose(false)` is used — the file's presence/identity is a liveness signal, not just
a socket artifact.

## 6. Client Side (`GetClient` / `GetReadOnlyClient`)

`GetClient(isSudo)` returns a **cached** `rpc.DaemonClient` (`daemonClient` / `sudoDaemonClient`
guarded by `clientMu`):

1. If the socket file is missing ⇒ `ErrDaemonNotRunning`.
2. Return the cached client if present.
3. Otherwise `grpc.NewClient("unix:"+sock, insecure, WithNoProxy)`.
4. **Health gate**: gRPC health `Check` with `DaemonProbeTimeout`; non-`SERVING` ⇒ `ErrDaemonNotRunning`.
5. **Version negotiation**: call `Upgrade{ClientVersion}` with the same bounded probe policy. If
   `NeedUpgrade`, send `Quit` with the separate, longer `DaemonQuitTimeout`; **do not cache**, and
   return `ErrDaemonVersionMismatch` so the caller spawns a fresh daemon.
6. Cache and return.

`GetReadOnlyClient` uses the same socket, cache, health, and version negotiation path, but never
starts, stops, or retires a daemon. When `Upgrade` returns `NeedUpgrade`, it closes the probe
connection and returns `ErrDaemonVersionMismatch` without calling `Quit`.
`status` calls `StartupDaemon` and then waits for the named health service
`kubevpn.recovery` before acquiring the normal client with `GetClient(false)` and issuing its
Status RPC. Live acquisition errors are returned; `status` never falls back to offline Store data.
The user daemon's `startRecoveryHealth` wrapper marks this service `NOT_SERVING` before
`RestoreAndReconcile` and `SERVING` only after the complete replay attempt returns. The wait polls
every 50ms with a 60-second maximum and respects an earlier caller deadline. Readiness means replay
finished; it does not assert that every recovered connection is healthy. The sudo daemon does not
register this service. `connection list` and its offline Store fallback remain read-only.

`getClientWithoutCache` is the uncached variant used by the watchdog (it must not poison the
cache).

## 7. Spawning Daemons (`StartupDaemon` / `runDaemon`)

`StartupDaemon` ensures **both** daemons exist: it `GetClient(false)` then `GetClient(true)`,
calling `runDaemon` for whichever is absent.

`runDaemon(exe, isSudo)`:
1. Acquire the role's startup lock with `DaemonStartupLockTimeout` for waiters, then re-check
   `GetClient` because another CLI may have completed startup while this process waited. The lock
   is separate from the daemon's lifetime instance lock.
2. If the probe fails but the PID is alive, preserve the PID/socket. Timeout is not process-death
   evidence; non-`Unavailable` errors retain their fail-fast behavior. An `Unavailable` probe (for
   example, a listener briefly refusing connections during restart) is retried every 50ms within a
   bounded `DaemonProbeTimeout` window. Recovery returns the live client; persistent failure returns
   the probe error without launching a duplicate. A version-mismatched process gets
   `DaemonExitTimeout` to finish its cleanup before relaunch. The initial version-mismatch result is
   retained across the second probe, which may observe only `Unavailable` while the old listener is
   already closed.
3. Snapshot the previous PID contents/modification time instead of deleting the file.
4. Call the platform-specific `startDaemonProcess`, which launches via `pkg/daemon/elevate`
   (see [34-privilege-escalation.md](34-privilege-escalation.md)):
   - sudo + not admin → `RunCmdWithElevated(exe, ["daemon","--sudo"], output)` (UAC/sudo prompt)
   - sudo + admin → `RunCmd(exe, ["daemon","--sudo"], output)`
   - user → `RunCmd(exe, ["daemon"], output)`
   - Unix supplies a private regular startup-log file; Windows passes nil and keeps ShellExecute.
5. After launch/authentication returns, wait every **50ms** for a nonempty, changed PID file, with
   a **30-second** maximum (or the caller's earlier deadline). Cancellation and filesystem errors
   return directly; a failed wait does not proceed to client acquisition. On success, re-acquire
   the client. Cold client initialization is serialized per role, and startup probes inherit the
   caller's context.

Launch/readiness/client-acquisition failures include the daemon role and diagnostic log paths.
The readiness limit starts **after** sudo authentication, not while a user enters their password.
This is a PID-wait limit, **not** a complete `StartupDaemon` deadline: existing `GetClient`
health/version probes have their own `DaemonProbeTimeout`, and version-mismatch cleanup uses
`DaemonQuitTimeout`. Long-lived RPC streams do not inherit these bootstrap deadlines. A readiness
timeout does not kill an independently running daemon.

## 8. Logging & pprof

`initLogging` builds a **lumberjack** rotating logger (`100MB` max size, `3` backups, `3` days,
local time, daily `Rotate()` at midnight via `rotateLog`) and redirects logrus, std `log`, klog,
gvisor `glog`, and `plog.L` into it at Debug level; `rest` client warnings are silenced. The rotation
goroutine exits on daemon cancellation and is joined before the log file closes. Rotation failures
fall back to stderr/startup-log diagnostics. `CmdDaemon` additionally starts a pprof server per side
and, for the sudo daemon, dumps all pprof profiles to disk on exit.

## 9. Related Files

| File | Purpose |
|---|---|
| `pkg/daemon/daemon.go` | `SvrOption.Start/Stop`, h2c handler, watchdog, logging/rotation |
| `pkg/daemon/client.go` | `GetClient`, `StartupDaemon`, `runDaemon`, `GetTCPClient` |
| `cmd/kubevpn/cmds/daemon.go` | `CmdDaemon`, per-process random `ID`, pprof, `--sudo` flag |
| `pkg/config/const.go` | sock/pid/log path constants, `FileModeSocket`, `FileModeFile` |
| `pkg/daemon/rpc/classifyinterceptor.go` | unary/stream classify + panic interceptors |

## 10. Related Docs

- [02-dual-daemon.md](02-dual-daemon.md) — control-plane vs data-plane responsibility split
- [14-rpc-daemon-mapping.md](14-rpc-daemon-mapping.md) — which RPC runs in which daemon
- [34-privilege-escalation.md](34-privilege-escalation.md) — how daemons get launched/elevated
- [13-logging-architecture.md](13-logging-architecture.md) — log routing through the daemons
- [12-session-lifecycle.md](12-session-lifecycle.md) — per-RPC session cleanup atop this server
