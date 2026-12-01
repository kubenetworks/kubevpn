# Retry Safety and Context Propagation Design

Date: 2026-12-01
Status: Approved

## Summary

This change fixes confirmed retry and context-lifecycle defects without introducing a
project-wide retry framework. It preserves the tunnel's packet-framing guarantees,
keeps the existing MTU unchanged, and retains long-lived daemon sessions and detached
cleanup where those are intentional.

The work has three themes:

1. Propagate caller cancellation through bounded operations and retry waits.
2. Give each retry layer one clear owner and stop retrying permanent errors.
3. Replace unsafe tar byte-offset resumption with complete, cancellable copy retries.

## Goals

- Ordinary downloads, pod execution, Docker polling, and retry waits honor caller
  cancellation and return the actual cancellation cause.
- Normal EOF is never treated as a failed copy attempt.
- Remote execution errors reach the untar path instead of being logged and converted
  into a normal pipe EOF.
- The tunnel connection slot owns reconnect pacing; its dial callback performs only
  one dial per invocation.
- HTTP retry behavior covers useful transient failures and never sleeps after the
  final failed attempt.
- Permanent DHCP initialization errors fail promptly, while transient startup races
  retain bounded backoff.
- `rentIP` preserves the last real failure instead of reporting every exhausted retry
  sequence as an IP conflict.
- Tests exercise multi-component behavior, including cancellation during a wait.

## Non-goals

- No MTU change. The existing 1415-byte default remains a separate design topic.
- No generic retry scheduler or replacement of all `wait.Backoff` call sites.
- No change to short-write continuation, zero-progress route fallback, or the rule
  that a partially written frame must never be replayed on another connection.
- No mechanical replacement of every `context.Background()` in the repository.
- No changes to existing command parameters or frozen files under `cmd/`.
- No redesign of DNS request lifetime, agent lease lifetime, or other unrelated
  long-lived services.

## Design rules

### Context ownership

A bounded operation receives its caller's context. Its I/O, retry delay, and polling
wait all terminate when that context is cancelled. Cancellation returns
`context.Canceled` or `context.DeadlineExceeded`; it is not reported as success.

A long-lived daemon session deliberately does not inherit a single RPC context.
`SessionLifecycle` therefore continues to derive from `context.Background()`.
Cleanup may detach from an already-cancelled request, but should have its own bounded
lifetime. Existing bounded cleanup remains unchanged.

A bare `<-time.After(delay)` is not considered cancellation-aware. Waits that belong
to a cancellable operation use a timer selected against `ctx.Done()` or a
context-aware Kubernetes wait helper.

### Retry ownership

The connection slot owns reconnect attempts for the core tunnel. The dial function
below it does not perform a second five-attempt retry loop. Lower-level stream writes
continue positive short writes only on the same connection, and routed writes fall
back only when no bytes were written.

Retries require an error that can plausibly succeed on a fresh attempt. Caller
cancellation, deadline expiry, authentication/authorization failures, and invalid
requests do not trigger another attempt. The final error retains the last meaningful
cause and uses `%w` when wrapped.

## Component designs

### 1. Pod copy (`pkg/cp`)

#### Context-compatible API

Add `CopyOptions.RunContext(ctx)` and keep `Run()` as a compatibility wrapper. The
new context flows through source/destination handling, remote command execution, and
copy retry waits. The `pkg/run` volume path calls `RunContext(ctx)` so cancellation
of the surrounding operation stops pod I/O and retry waits.

Both copy directions use the context-aware executor. Existing callers that only know
`Run()` retain source compatibility.

#### Error propagation

The goroutine producing tar data closes its pipe with `CloseWithError` when execution
fails. A successful producer closes normally. The error is wrapped before being sent
through the pipe so an execution error equal to `io.EOF` remains distinguishable from
normal producer completion.

The local tar producer follows the same rule: a local archiving failure is delivered
to the remote-exec consumer rather than only being logged.

#### Safe retry semantics

Remove `tail -c+N` byte-offset resumption. A suffix beginning at an arbitrary tar
stream offset is not a valid independent tar archive and cannot provide a general
safe resume mechanism.

For a remote-to-local copy, one attempt creates a fresh remote tar stream and untars
it into the destination. A transient stream/transport failure may start another
complete copy attempt. Every attempt therefore starts with a valid archive header;
no partially transmitted archive suffix is fed to `archive/tar` as a new archive.

`MaxTries` retains its meaning as the maximum number of additional retries after the
initial attempt. A negative value permits continued retries until the caller cancels.
Zero disables retries. Permanent errors and normal EOF return immediately.

The delay starts at 500ms, doubles between retries, and is capped at 5s. The wait is
context-aware. A later successful complete copy replaces files written by a failed
attempt through the existing untar behavior; a failed final attempt may leave partial
output, as before, and returns an error rather than claiming success.

### 2. HTTP downloads and client upgrade (`pkg/util`, `pkg/upgrade`)

#### Context-compatible API

Add context-accepting variants for file/stream downloads and upgrade manifest/binary
requests:

- `DownloadFileWithNameContext(ctx, uri, name)`
- `DownloadFileStreamContext(ctx, uri)`
- `GetManifestContext(ctx, client, goos, arch)`
- `DownloadContext(ctx, client, url, filename, stdout, stderr)`

The existing functions remain compatibility wrappers. New in-repository callers that
already own a context use the context variants. The upgrade fallback that reads
`stable.txt` also uses the upgrade operation's context.

The standalone krew generator has no external caller context; it uses its own
background operation while receiving the same bounded HTTP and retry behavior.

#### Request and response lifetime

Each attempt uses `http.NewRequestWithContext`. The file/stream retry client clones
the default transport and sets a 30-second response-header timeout. Upgrade helpers
retain the timeout and transport policy of their supplied HTTP client. There is no
new short whole-response timeout in the file/stream helpers: they return a response
whose body is read afterward, and cancelling a header-only timeout before returning
would incorrectly break large body downloads.

The caller's context remains attached to the response body. Compatibility wrappers
use a background context, but still receive response-header bounds and corrected
retry behavior.

Every retryable response is closed after the existing bounded drain. A successful
response body is owned and closed by the caller.

#### Retry policy

Only idempotent GET requests are involved. At most four total attempts are made.
Retryable conditions are:

- transient request/transport errors, excluding caller cancellation/deadline;
- HTTP 404, retained for release-asset propagation;
- HTTP 408 and 429;
- HTTP 5xx responses.

Non-retryable responses and errors return immediately. Delays between attempts are
2s, 4s, and 8s, retaining the existing 10s cap. No delay occurs after the fourth and
final attempt. Each delay responds to context cancellation.

This policy does not resume a partially downloaded body. A failed body read returns
an error; retrying a complete download can be added later only with explicit file
replacement semantics.

### 3. Docker polling (`pkg/util/docker.go`)

`WaitDockerContainerRunning` retains its 1s polling cadence, but its wait uses a
context-aware timer. Context cancellation returns `ctx.Err()` and does not emit the
success message. A running container still returns nil; exited/dead containers and
inspect failures retain their existing errors.

### 4. Tunnel dial ownership (`pkg/endpoint`, `pkg/tunnel`)

`Forwarder.TunnelConfig()` builds a dial callback that invokes exactly one
`Forwarder.dial(ctx)` attempt. The connection slot remains responsible for reconnect
backoff, cancellation, generation fencing, and route re-registration.

The existing public `Forwarder.DialContext` behavior and `MaxRetries` field remain
for compatibility with other callers. They are not used to multiply attempts inside
one tunnel slot attempt.

No packet read/write fallback code changes.

### 5. Node-agent tunnel restart (`pkg/nodeagent/runtime.go`)

The restart delay sequence is:

```text
1s -> 2s -> 4s -> 8s -> 10s -> 10s ...
```

The next delay is calculated with an explicit 10s cap, so the sequence no longer
jumps from 8s to 16s. A tunnel process that remains alive for at least one minute is
considered stable; if it later exits, the next restart delay resets to 1s. Every wait
continues to select on the node-agent context.

### 6. DHCP initialization (`pkg/xds/internal/leases`)

`initDHCPWithRetry` keeps its eight-step, context-aware exponential backoff. It stops
immediately for caller cancellation/deadline and definitive API failures including
Unauthorized, Forbidden, Invalid, and BadRequest.

NotFound remains handled by `Manager.InitDHCP` through ConfigMap creation. A creation
race such as AlreadyExists may be retried so the next attempt can observe the object.
Transient transport and server failures retain the existing retry behavior. The last
initialization error is still returned when the retry budget is exhausted.

### 7. TUN IP allocation (`pkg/network/address.go`)

`rentIP` retains its maximum of 15 attempts, 10s per-call timeout, generation failure
signalling, and local-conflict detection.

It records the latest RPC error or local-conflict cause. After exhaustion, the return
error wraps that cause. Transport failures therefore remain distinguishable from
`ErrTunIPConflict`, while a sequence that genuinely ends in local IP conflicts still
reports the conflict sentinel.

Caller cancellation returns the context cause and is never retried.

### 8. Context-aware existing backoffs

The K8s read-only API retry and pod-exec retry retain their current attempt counts,
error predicates, and principal delays. Their implementations use context-aware
backoff so cancellation during a long sleep does not wait for the old delay to
finish.

The single-packet TUN read loop replaces its 100ms `time.Sleep` with the same
cancellable timer behavior already present in the batched loop. Its ten-consecutive-
error limit and successful-read reset do not change.

The atomic file-replacement retry remains unchanged: its 20ms sleeps are bounded to
approximately one second total. Existing 2s/10s watcher intervals and ConfigMap
conflict retry policies also remain unchanged.

## Context audit outcomes

### Intentional and retained

- `SessionLifecycle` uses `Background()` so a VPN session outlives the connect RPC.
- Detached or `WithoutCancel` cleanup avoids losing required cleanup when the
  originating request has ended; existing cleanup paths use bounded lifetimes.
- `wire.Conn` cancellation closes the transport to unblock active I/O without taking
  the I/O mutexes.
- Transport supervisors, watchers, and node-agent restart waits generally propagate
  cancellation correctly.
- DNS upstream fan-out has an independent 5s timeout even though the DNS library does
  not provide a request context.

### Recorded follow-ups, not changed in this increment

- `pkg/tunnel/internal/netstack/tcp.go` uses `Background()` for local forwarder dials.
  This drops session cancellation and logging fields, although the dialer has a 5s
  timeout. Moving to the stack context requires a focused lifecycle regression test.
- Some node-agent iptables cleanup calls use a detached context without a timeout.
  They should receive an independent cleanup deadline in a separate cleanup-focused
  change.
- Some legacy `net.Conn` methods use `Background()` because the interface has no
  context parameter. Their existing Close, done-channel, or write-deadline behavior
  must be evaluated before changing them; the presence of `Background()` alone is
  not evidence of a leak.

## Testing

The tests use real component pipelines where practical rather than isolated helper
calls alone.

### Pod copy integration

Use a controllable remote executor connected to the real tar/untar pipeline:

1. A healthy archive is copied and normal EOF causes no additional execution.
2. The first execution fails transiently after producing archive data; the second
   execution supplies a complete archive; extracted files exactly match the source.
3. The retry starts from a fresh archive, not a byte suffix.
4. Permanent execution failure is returned without another attempt.
5. Cancellation during retry delay returns promptly with the context cause.
6. Producer failures are observable by the consumer rather than becoming silent EOF.

### HTTP integration

Use `httptest.Server` and real response bodies:

- 404/5xx followed by success proves retry and complete body delivery.
- A non-retryable client response is returned immediately.
- Four retryable responses produce four requests and no trailing delay.
- Cancellation during a delay stops the operation and closes outstanding resources.
- A context-variant download observes caller cancellation during body handling.

### Docker and tunnel lifecycle

- Docker polling covers running, exited, and cancellation states; cancellation never
  logs or returns success.
- A counting dialer wired to the tunnel configuration proves one callback invocation
  performs one dial. Existing connection-slot tests continue to prove reconnect
  pacing, generation changes, and cancellation.

### K8s and network integration

- A fake clientset returns transient DHCP initialization failures before success,
  then separately returns a permanent authorization error and verifies one attempt.
- The real gRPC rent-IP test setup covers transient recovery, final error
  preservation, local conflicts, and cancellation.
- Context-aware K8s API, pod-exec, and TUN read waits are cancelled while sleeping
  and return promptly.
- Existing multi-user DHCP, connection lifecycle, and framed-I/O integration tests
  must remain green.

## Verification

Run in this order:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Run `make ut` with the remote test-cluster context when the cluster is available.
Real-TUN tests remain on-demand and require their documented privileges.

## Commit boundaries

Use separate logical commits for pod copy, HTTP/upgrade, Docker/tunnel dialing,
node-agent/DHCP/rent-IP behavior, and context-aware backoff where dependencies allow.
Each commit includes its tests and passes the verification loop before submission.
