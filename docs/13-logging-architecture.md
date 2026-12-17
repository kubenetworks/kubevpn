# Logging Architecture

## Overview

KubeVPN runs as three processes: **CLI** (user-facing command), **User Daemon** (unprivileged, control plane), and **Root Daemon** (privileged, data plane). Each has different logging requirements:

| Process | Output | Format | Destination |
|---|---|---|---|
| CLI | Simple progress messages | `message\n` | stdout |
| User/Root Daemon | Full structured log | `2006-01-02 15:04:05.000 file.go:42 info: message` | log file (lumberjack) |
| Daemon → CLI | Progress streamed to user | `message\n` | gRPC stream → CLI stdout |

### Detached Unix process streams

Before launching either the daemon or sudo, the CLI redirects stdin to the null device and
stdout/stderr to a private **0600 regular file**, `~/.kubevpn/log/user_daemon.startup.log` or
`root_daemon.startup.log`. This includes sudo's background monitor: no long-lived process keeps
CLI output pipes open after the foreground command exits. Sudo authentication uses the controlling
terminal; normal CLI progress continues over gRPC.

These startup logs capture raw output (including early panics and command errors) separately from
the rotating structured logs. They remain available on success and failure and are atomically
replaced at the next actual launch. They do not rotate, so unusually noisy raw stderr can grow the
file; routine daemon logging still uses lumberjack. The CLI closes its copy of the descriptor after
launch, but the child retains its own. See [35-daemon-bootstrap.md](35-daemon-bootstrap.md).

Structured logs retain lumberjack's `100MB` size limit, three backups, three-day retention, and
midnight rotation. The rotation timer is bound to the daemon context: shutdown cancels it and waits
for the goroutine before closing the log file. Rotation errors are also written to stderr, so a
failed file sink cannot hide the error; detached daemons capture that fallback in the startup log.

## Architecture

```
┌─────────────────────────────────────────────────────────────┐
│ CLI Process                                                  │
│                                                              │
│  PreRunE: cmd.SetContext(WithLogger(ctx, NewClientLogger())) │
│       │                                                      │
│       ▼                                                      │
│  plog.G(ctx) ──→ clientLogger ──→ stdout (message only)      │
│                                                              │
│  gRPC stream recv ──→ print to stdout (message only)         │
│                                                              │
│  plog.G(context.Background()) ──→ global L ──→ stderr        │
│                                   (server-format, InfoLevel) │
└─────────────────────────────────────────────────────────────┘
                          ▲ gRPC stream (req.Level)
                          │
┌─────────────────────────┼───────────────────────────────────┐
│ Daemon Process           │                                    │
│                          │                                    │
│  Per-RPC logger (server-format, level = req.Level)            │
│       │                                                      │
│       ├──→ svr.LogFile (timestamp + [connID=… tun=…] + file:line) │
│       │    Debug only when req.Level=Debug (--debug)          │
│       │                                                      │
│       └──→ StreamHook ──→ gRPC stream (message only)         │
│            streamLevel = req.Level (Info default, Debug w/ --debug) │
│                                                              │
│  plog.G(context.Background()) ──→ global L ──→ logFile       │
│                                   (server-format, DebugLevel)│
└──────────────────────────────────────────────────────────────┘
```

### Key principle: one logger, two outputs, one level (the request's)

The daemon's per-RPC logger uses **server-format** as its primary formatter and its **level is
`req.Level`** — the CLI's `--debug` intent: **Info by default, Debug when the user passed
`--debug`**. Both outputs follow that level: the **log file** (`svr.LogFile`) and the **StreamHook**
(message-only → gRPC stream → CLI). So a non-`--debug` connection records no Debug lines at all
(file included) — which is what keeps per-packet tracing (gated by `IsDebugEnabled(ctx)`) from
flooding the file — while a `--debug` connection records Debug to both the file and the CLI. The
long-running background tasks a connect spawns (TUN, routes, DNS, per-packet) run on this logger's
context, so they inherit the connection's level too.

> This replaced an earlier "file is ALWAYS Debug" design: that made `IsDebugEnabled(ctx)` permanently
> true in the daemon and let per-packet logging flood the log file on every connection regardless of
> `--debug` (see docs/50). The global fallback `L` (used only by `context.Background()` logs) does
> still sit at Debug — see Rule 1.

The same StreamHook also carries the connect progress-step markers (used to drive the CLI spinner)
without polluting the log file — see [30-connect-progress.md](30-connect-progress.md).

```go
// Daemon per-RPC setup (writer.go newServerStreamLogger / initStreamLogger):
logger := plog.GetLoggerForServer(streamLevel, svr.LogFile) // file: req.Level (default Info)
logger.AddHook(&plog.StreamHook{                                      // message-only → gRPC stream
    Writer: newStreamWriter(sendMsg),
    Level:  log.Level(streamLevel),  // req.Level: Info default, Debug with --debug
})
ctx = plog.WithLogger(resp.Context(), logger)
```

Connect/Proxy/Sync/Disconnect/Quit/Leave/Reset/Unsync/Uninstall all carry `Level` (populated by `plog.GetLogLevel()` in the CLI command handler) so the daemon's StreamHook forwards logs at the user-requested level. The zero-value guard in `newServerStreamLogger` treats a missing Level as Info (e.g. from an older client).

## Design Rules

### 1. Global `L` is immutable

`L` is initialized once as server-format at `InfoLevel`. The daemon upgrades it to `DebugLevel` after redirecting output to the log file (`daemon.go`). CLI never mutates `L`.

```go
// pkg/log/context.go — initialized once at package init
var L = InitLoggerForServer()  // server-format, InfoLevel, stderr

// pkg/daemon/daemon.go — daemon upgrades after output redirect
plog.L.SetOutput(l)         // redirect to lumberjack log file
plog.L.SetLevel(log.DebugLevel)  // enable debug in log file
```

### 2. CLI logger lives in `cmd.Context()`

CLI commands create a client-format logger and inject it into `cmd.Context()`:

```go
// Every CLI command's PreRunE:
cmd.SetContext(plog.WithLogger(cmd.Context(), plog.NewClientLogger()))
```

`NewClientLogger()` returns a message-only logger writing to stdout. Respects `--debug` flag via `config.Debug`.

### 3. File and stream both follow `req.Level`

The per-RPC logger's level IS `req.Level`, and both the file (`svr.LogFile`) and the StreamHook use it:
- no `--debug` → level `Info` → neither the file nor the CLI gets Debug lines (no `[Client-0] Connected`,
  `[Transport] Using TLS mode`, and — importantly — no per-packet lines to flood the file)
- `--debug` → level `Debug` → both the file and the CLI get Debug lines

The StreamHook's own `Level` is set to the same `req.Level` (redundant with the logger level, but
harmless): entries the logger admits are exactly those at/above `req.Level`, and the hook forwards
them to the CLI.

### 3a. Per-connection tagging (`connID`, `tun`) and `kubevpn logs` filtering

Connection-scoped handlers tag their context with the connection ID via
`plog.WithField(ctx, plog.FieldConnID, id)`, and the data plane adds the TUN device name via
`plog.WithField(ctx, plog.FieldTun, name)` (`pkg/tunnel/device_handler.go`, `tunHandler`). The server format renders them as a
`[connID=xxxx tun=utun5]` prefix (via `GenStr`), so concurrent operations sharing one daemon log
file can be filtered apart. The StreamHook uses the message-only client format, so the prefix never
reaches CLI stdout. endpoint/tunnel/gVISOR logs inherit the tags automatically through `plog.GetFields(ctx)`.

The root daemon tags `connID` from `req.ConnectionID` **as soon as the request arrives** (idempotency
guard, setup, data plane, and cleanup all carry it). The user daemon tags it only after computing the
ID from the namespace UID (needs the cluster client up), so its earliest connect lines are untagged;
`tun` exists only on the root daemon's data plane. A few one-time `context.Background()` setup logs
carry no tag at all.

`kubevpn logs --connection-id <id>` / `--tun <name>` filter on these tags with **lenient** semantics
(shared `pkg/daemon/logfile.Stream`): a line is kept when it has no such tag (shared/early/setup logs, or
the user daemon which has no tun) **or** its tag matches; only a line tagged with a *different* value
is dropped. Tags match as whole tokens, so `connID=abc` doesn't match `connID=abcdef`. `--lines N`
still seeks the last N raw lines before filtering. The CLI and the Logs RPC call the same reader; the
CLI reads the local files directly without starting or acquiring a daemon, while the RPC adapts each
emitted string to `LogResponse`. If only one log is unreadable, the reader emits a warning containing
its path and continues with the other; if both are unreadable, it returns their joined errors. The
reader first opens each initial file and sends a complete USER snapshot followed by ROOT using ordinary
file reads, including an unterminated final line at EOF. Follow mode then opens each ready source once
at the exact consumed offset. File identity and size are revalidated before that open; replacement or
truncation recomputes the recent offset rather than seeking a shorter file past its existing content.
The same tail handles new lines and rotation/reopen. Windows uses hpcloud/tail's polling watcher
because the pinned fsnotify/inotify implementation can deadlock during cancellation; other platforms
retain inotify. One source closing does not close its peer; real terminal errors are retained and
joined. On cancellation or output failure, cleanup kills every producer,
drains each unbuffered `Lines` channel until closure, and waits for tail termination, so a blocked
producer cannot deadlock shutdown.

### Lifecycle diagnostics and read-only log access

`SessionLifecycle.Teardown` detaches the per-RPC logger after cancellation; joined resource cleanup
is owned separately by handler/network runtime and the lifecycle Manager. Connection logs keep
`connID`; lifecycle failures retain structured resource/operation context and Store `LastError`
without serializing kubeconfig or other sensitive DomainPayloads. A failed disconnect is logged as
partial and classified `CleanupFailed=92`, never followed by blanket cleanup success.

The shared LogReader reads existing user/root files after partial cleanup and after daemon shutdown.
It does not open the lifecycle Store, start a daemon, replay connections, or repair resources. Log
rotation remains External to the lifecycle graph. See
[57-resource-lifecycle.md](57-resource-lifecycle.md).

### Default anomaly summaries

Normal traffic remains quiet at Info. Data-path owners run an independent one-second sampler;
operations still active after five seconds emit `datapath_stall`, with reminders at most every
30 seconds per stage. Successful completion of warned work emits `datapath_recovered` once.
Cancellation, failed admission and generation retirement do not imply recovery. Long-lived
session queues use `scope=session`; individual client socket stages carry their generation.
The server sampler belongs to `tunnel.peerRegistry`'s service lifetime, not its first accepted
connection; client device diagnostics follow the existing device owner.

Stall summaries include stage, role, slot, peer TUN IP when known, queue depth/capacity,
current write-batch in-flight packets/bytes, completion counts and last-success age (`never`
before any success). An empty queue is not evidence that its consumer has completed a batch.
No claim of application delivery follows from local socket write completion. Sampling gaps
reset the observation baseline rather than immediately blaming a worker after a long pause.
Stage details and native gVisor summaries share a limit of 16 per sample, with omitted counts
and rotation. Drop flushing has a separate bounded budget; this is not a global 16-line limit.

`datapath_drop` counters distinguish `route_missing`, `all_routes_failed`, `invalid`, and
`oversized`. Packet-processing goroutines only update counters; the existing owner sampler
emits summaries. Peer/reason reminders are independent, pending counts are flushed even after
traffic stops, and quiet identities expire. Each owner retains at most 128 peer identities;
excess counts use `peer_tun_ip=untracked` instead of misattributing them to a tracked peer.
Peer addresses are read while their packet buffer is still owned, before release to the pool.

`gvisor_stats` adds native stack-counter evidence to the same sampler, without packet-path
hooks. It reports nonzero retransmission/RTO, forwarder-capacity, IP/UDP error, and native drop
deltas at most once per stack per 30 seconds. Each summary carries `stack_id`, role,
`scope=stack`, an accumulation window, current TCP connection gauges and outbound channel
queue depth/capacity. Only a server per-client stack has an attributable peer TUN IP; shared
client-local/inter-client statistics do not identify an individual peer. Stack IDs and baselines
survive retained-stack tunnel reconnects, not stack replacement.

Rate-limited or budget-suppressed deltas are retained even if traffic stops. RST-only, gauge-only,
and normal idle activity stay silent. TCP RTO/retransmission here describes inner gVisor TCP,
not outer SSH/port-forward TCP or application deadlines; the pinned gVisor's SYN/SYN-ACK retries
are not included in these two counters. Resets can be normal. Native drop/error categories
overlap and are not added into a total-loss claim; outbound queue depth cannot reveal all
queue-full drops. These summaries neither change VPN health nor force reconnection. See
[18-gvisor-network-stack.md](18-gvisor-network-stack.md#84-native-stack-diagnostics).

`target_dial` in the netstack leaf reports the actual TCP target, `cluster`/`local` role,
source TUN IP, elapsed time, and typed reason (`timeout`, `refused`, `unreachable`, `other`).
It reuses the existing dial deadline, not per-SYN tracing. Failure counts are limited by reason
within each forwarder; success at another target does not reset them. Local-forwarder logs
retain the session logger without changing its existing dial cancellation policy.

These summaries use existing daemon/container logs without `--debug`. The stream hook remains
message-only, so inspect log files for structured transport fields. No new HTTP endpoint,
packet capture, profile upload or automatic panic is added. A permanently blocked logging sink
can still block a supervisor or owner waiting for its sampler; individual native source cleanup
does not wait for logging, but that is not a whole-owner shutdown guarantee. Profiles and
goroutine stacks remain separate on-demand tools; idle reads/watch streams alone are not deadlocks.

### 3b. In-cluster debug arguments

The traffic-manager `server` generated by `pkg/cluster/manager/resources.go` runs at Info by default.
`ensureControlSession` derives `ConnectOptions.ManagerDebug` from `ConnectRequest.Level`, and manager
creation and actual image upgrade pass that explicit value to deployment generation. These are the
**only** operations that apply manager debug args. Thus `kubevpn connect --debug` produces
`server --debug` on fresh creation or actual image upgrade (and `kubectl logs` shows Debug), while the
default produces `server`. The default non-debug behavior for newly created and upgraded managers is
unchanged and is the performance fix.

Manager reuse is intentionally non-mutating. Reusing an existing manager does not compare or rewrite
container args, patch its Deployment, or trigger a rollout; a same-version manager returns from
`UpgradeDeploy` without calling `manager.Upgrade`. Reuse therefore preserves Helm ownership of a
Helm-installed manager rather than modifying its Deployment. An already-registered connection also
skips manager creation and upgrade, retaining its existing control session and original debug intent.
A new connection never replaces an existing session's persisted debug intent. On manager-reuse and
same-version paths, a different `Level` also leaves the running manager args unchanged.

`ManagerDebug` is not serialized separately: daemon restart replay reconstructs it from the persisted
`RequestRaw.Level`, preserving the connection's original CLI intent. Replay alone does not toggle
debug for already-running manager state; only a fresh creation or an actual image upgrade applies the
replayed intent to generated args. This is request-scoped propagation, not the daemon process-global
`config.Debug` flag.

The `control-plane` container and injected fargate `server` sidecar retain their existing debug
arguments (`pkg/inject/container.go`). `control-plane` applies `config.Debug` to its logger in
`controlplane.Main`. The `dns` container has no debug flag and is left at Info.

### 4. `plog.G(context.Background())` fallback

Code using `context.Background()` falls back to global `L`:
- In CLI process: `L` is `InfoLevel` → debug messages suppressed, errors go to stderr
- In daemon process: `L` is `DebugLevel` after startup → all messages go to log file

### 5. Log levels

| Level | Log file | gRPC stream → CLI | CLI stdout |
|---|---|---|---|
| Debug | ✅ only with `--debug` (per-RPC logger at req.Level) | ✅ only with `--debug` | ✅ (only with `--debug`) |
| Info | ✅ | ✅ | ✅ |
| Warn | ✅ | ✅ | ✅ |
| Error | ✅ | ✅ | ✅ |

Exception: logs emitted with `context.Background()` fall back to the global `L`, which the daemon
holds at Debug (Rule 1) — a small number of one-time setup lines that are not per-connection.

## Component Reference

| Component | File | Purpose |
|---|---|---|
| `L` (global) | `pkg/log/context.go` | Immutable server-format fallback logger (InfoLevel default, DebugLevel in daemon) |
| `G(ctx)` | `pkg/log/context.go` | Get logger from context, fallback to `L` |
| `WithLogger(ctx, logger)` | `pkg/log/context.go` | Inject logger into context |
| `NewClientLogger()` | `pkg/log/logger.go` | Create client-format logger for CLI (message-only, stdout) |
| `GetLogLevel()` | `pkg/log/logger.go` | Return DebugLevel or InfoLevel based on `config.Debug`; CLI commands use it to populate RPC `Level` |
| `IsDebugEnabled(ctx)` | `pkg/log/context.go` | Guard expensive debug-only work (per-packet parsing) without relying on the global `config.Debug` flag |
| `GetLoggerForClient(level, out)` | `pkg/log/logger.go` | Create client-format logger for custom output |
| `GetLoggerForServer(level, out)` | `pkg/log/logger.go` | Create server-format logger (timestamp+file:line) |
| `StreamHook` | `pkg/log/logger.go` | Logrus hook: sends message-only text to a writer at its configured Level |
| `newServerStreamLogger` | `pkg/daemon/action/writer.go` | Build per-RPC logger: file and StreamHook both at streamLevel (req.Level) |
| `initStreamLogger` | `pkg/daemon/action/writer.go` | `newServerStreamLogger` + `WithLogger(resp.Context())` |
| `logfile.Stream` | `pkg/daemon/logfile/reader.go` | Shared local user/root log tail, lenient filters, follow, and partial-failure handling for CLI and Logs RPC |
| `plog.FieldConnID` | `pkg/log/context.go` | Shared ctx/log-filter field key `"connID"` → `[connID=xxxx]` prefix for per-connection isolation; `action.LogFieldConnID` is a compatibility alias |
| `serverFormat` | `pkg/log/logger.go` | `2006-01-02 15:04:05.000 file.go:42 level: message` |
| `format` (client) | `pkg/log/logger.go` | `message\n` |

## Log Output Examples

**CLI stdout** (`kubevpn connect`):
```
Starting connect to cluster
Forwarding port...
Allocated TUN IP: v4=198.18.0.5/32 v6=2001:2::5/128
Adding Pod IP and Service IP to route table...
Configuring DNS service...
Now you can access resources in the kubernetes cluster !
```

**Daemon log file with `connect --debug`** (`~/.kubevpn/daemon/daemon.log`):
```
2026-06-10 08:15:23.456 connect_elevate.go:89 info: Use manager namespace default
2026-06-10 08:15:23.567 connect.go:143 info: Starting connect to cluster
2026-06-10 08:15:23.600 gvisor_tcp_handler.go:73 debug: [Gvisor-TCP] Listening on :10801
2026-06-10 08:15:24.123 network.go:122 info: Forwarding port...
2026-06-10 08:15:24.200 transporter_tcp.go:29 debug: [Transport] Using TLS mode
2026-06-10 08:15:24.300 tun_client.go:126 debug: [Client-0] Connected to 127.0.0.1:51496
2026-06-10 08:15:24.310 tun_client.go:263 debug: [Client-0] OUTBOUND SRC: 198.18.0.5, DST: 10.0.0.5, Protocol: TCP, Length: 60
2026-06-10 08:15:24.320 tun_client.go:198 debug: [Client-0] INBOUND SRC: 10.0.0.5, DST: 198.18.0.5, Protocol: TCP, Length: 52
2026-06-10 08:15:25.234 network.go:204 info: Allocated TUN IP: v4=198.18.0.5/32 v6=2001:2::5/128
2026-06-10 08:15:25.345 tun_server.go:92 warning: [Perf] Slow tunInbound send blocked 25ms
2026-06-10 08:15:26.456 network.go:142 info: Adding Pod IP and Service IP to route table...
```

Note: connection-scoped debug lines (`[Gvisor-TCP]`, `[Transport]`, `[Client-0]`) reach both the
file and CLI only with `--debug`; global fallback logs are the exception described above.
Connection-scoped lines carry `[connID=xxxx]` so concurrent operations can be filtered apart.

At Debug, the client logs **every** packet on both directions of the data path: `OUTBOUND` in the
client read-tun path (`clientTransport.routeOutbound`, local app → cluster) and `INBOUND` in the
per-connection reader (`connSlot.readFromConn`, cluster → local app), each with src/dst/protocol/length.
