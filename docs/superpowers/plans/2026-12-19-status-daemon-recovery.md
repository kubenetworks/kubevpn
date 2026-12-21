# Status Automatic Daemon Recovery Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `kubevpn status` start both daemons and wait for persisted connection replay before querying status, without a startup/replay race.

**Architecture:** Register a standard gRPC health service named `kubevpn.recovery` on the user daemon. Mark it `NOT_SERVING` before `RestoreAndReconcile` and `SERVING` only after the recovery call returns. `status` starts both daemons, waits for that service with a bounded health client, then uses the existing Status RPC and output formats.

**Tech Stack:** Go 1.26, gRPC health protocol, Unix sockets, Cobra, lifecycle Store, Go integration tests with isolated daemon helper processes.

## Global Constraints

- Approved spec: `docs/superpowers/specs/2026-12-19-status-daemon-recovery-design.md`.
- Only `status` receives a `cmd/` freeze exception. Its successful table/wide/JSON/YAML output remains unchanged; `connection list` remains read-only.
- Do not edit `pkg/daemon/rpc/*.pb.go`, `pkg/syncthing/auto/gui.files.go`, or any protobuf definition. The standard health protocol is sufficient.
- `kubevpn.recovery = SERVING` means the replay attempt returned, not that all connections are healthy.
- Recovery wait is 60 seconds with a 50ms poll interval, bounded by any earlier caller deadline. Timeout/cancellation never kills a daemon or deletes state.
- Do not restart or disconnect the host's active `hongkong` VPN. Tests use short isolated HOME directories and helper processes, with no live cluster.
- No new recovery subcommand, user-facing flags, dependencies, or generated files.
- Use `plog` with the `plog` alias. Errors are lowercase, have no trailing punctuation, and wrap with `%w`.
- Tests must use real gRPC servers and real daemon helper processes, not single-function substitutes. No test needs a kubeconfig or a real cluster.
- Before every commit run, in this order: `go build ./...`, `go vet ./pkg/...`, `go test ./pkg/...`, `make ut-compile`.

---

### Task 1: Recovery health service and daemon restart integration

**Files:**
- Create: `pkg/daemon/recovery.go`
- Create: `pkg/daemon/recovery_test.go`
- Create: `pkg/daemon/recovery_integration_test.go`
- Modify: `pkg/daemon/daemon.go:110,135-142`
- Modify: `docs/35-daemon-bootstrap.md:113-158`

**Interfaces:**
- Produces: `WaitForRecovery(ctx context.Context) error` for Task 2.
- Produces: `startRecoveryHealth(server *health.Server, restore func())` for `SvrOption.Start`.
- Internal test seam: `waitForRecovery(ctx context.Context, sockPath string) error`.
- Health service name: exactly `kubevpn.recovery`.

- [ ] **Step 1: Write the failing health lifecycle test**

Create `pkg/daemon/recovery_test.go`:

```go
//go:build !windows

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

func newRecoveryTestServer(t *testing.T, restore func()) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "kv-recovery-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "recovery.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	healthServer := health.NewServer()
	grpcServer := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(grpcServer, healthServer)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})
	startRecoveryHealth(healthServer, restore)
	return sockPath
}

func TestRecoveryHealthWaitsForRestore(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	sockPath := newRecoveryTestServer(t, func() {
		close(started)
		<-release
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waitForRecovery(ctx, sockPath) }()
	<-started
	select {
	case err := <-done:
		t.Fatalf("recovery wait returned before replay completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("recovery wait failed: %v", err)
	}
}

func TestRecoveryHealthImmediateCompletion(t *testing.T) {
	sockPath := newRecoveryTestServer(t, func() {})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForRecovery(ctx, sockPath); err != nil {
		t.Fatalf("empty recovery did not complete: %v", err)
	}
}

func TestRecoveryHealthHonorsContext(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	sockPath := newRecoveryTestServer(t, func() { <-release })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := waitForRecovery(ctx, sockPath)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("recovery wait error=%v, want DeadlineExceeded", err)
	}
}
```

- [ ] **Step 2: Write the failing real-daemon restart tests**

Create `pkg/daemon/recovery_integration_test.go`:

```go
//go:build !windows

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func startRecoveryDaemon(t *testing.T, home string, sudo bool) (*exec.Cmd, string) {
	t.Helper()
	id := "recovery-user"
	sockPath := filepath.Join(home, ".kubevpn", "daemon", config.SockPath)
	cmd := exec.Command(os.Args[0])
	cmd.Env = daemonHelperEnv(home, "instance")
	if sudo {
		id = "recovery-root"
		sockPath = filepath.Join(home, ".kubevpn", "daemon", config.SudoSockPath)
		cmd.Env = append(cmd.Env, "KUBEVPN_DAEMON_START_SUDO=1")
	}
	cmd.Env = append(cmd.Env, "KUBEVPN_DAEMON_INSTANCE_ID="+id)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start recovery daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	waitForDaemonIdentity(t, sockPath, id)
	return cmd, sockPath
}

func stopRecoveryDaemon(cmd *exec.Cmd) {
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}

func TestIntegration_RecoveryHealthAcrossDaemonRestart(t *testing.T) {
	home := newDaemonTestHome(t)
	first, sockPath := startRecoveryDaemon(t, home, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForRecovery(ctx, sockPath); err != nil {
		t.Fatalf("first daemon recovery did not complete: %v", err)
	}
	stopRecoveryDaemon(first)
	_, sockPath = startRecoveryDaemon(t, home, false)
	if err := waitForRecovery(ctx, sockPath); err != nil {
		t.Fatalf("restarted daemon recovery did not complete: %v", err)
	}
}

func TestIntegration_RecoveryHealthIsUserOnly(t *testing.T) {
	home := newDaemonTestHome(t)
	_, sockPath := startRecoveryDaemon(t, home, true)
	conn, err := grpc.NewClient("unix:"+sockPath, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: recoveryServiceName})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("sudo recovery health error=%v, want NotFound", err)
	}
}
```

- [ ] **Step 3: Run the tests to verify RED**

Run:

```sh
go test ./pkg/daemon -run 'Test(RecoveryHealth|Integration_RecoveryHealth)' -count=1
```

Expected: compilation fails because `startRecoveryHealth`, `waitForRecovery`, and `recoveryServiceName` are undefined.

- [ ] **Step 4: Implement recovery health and the bounded client wait**

Create `pkg/daemon/recovery.go`:

```go
package daemon

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

const recoveryServiceName = "kubevpn.recovery"

var (
	recoveryWaitTimeout  = 60 * time.Second
	recoveryPollInterval = 50 * time.Millisecond
)

// startRecoveryHealth publishes readiness only after the complete recovery
// attempt returns. Serving means replay finished, not that every connection is healthy.
func startRecoveryHealth(server *health.Server, restore func()) {
	server.SetServingStatus(recoveryServiceName, grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	go func() {
		defer server.SetServingStatus(recoveryServiceName, grpc_health_v1.HealthCheckResponse_SERVING)
		restore()
	}()
}

// WaitForRecovery waits for the user daemon's replay to finish.
func WaitForRecovery(ctx context.Context) error {
	return waitForRecovery(ctx, config.GetSockPath(false))
}

func waitForRecovery(ctx context.Context, sockPath string) error {
	waitCtx, cancel := context.WithTimeout(ctx, recoveryWaitTimeout)
	defer cancel()
	conn, err := grpc.NewClient("unix:"+sockPath, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy())
	if err != nil {
		return fmt.Errorf("create recovery health client: %w", err)
	}
	defer conn.Close()
	client := grpc_health_v1.NewHealthClient(conn)
	ticker := time.NewTicker(recoveryPollInterval)
	defer ticker.Stop()
	for {
		response, checkErr := client.Check(waitCtx, &grpc_health_v1.HealthCheckRequest{Service: recoveryServiceName})
		if checkErr == nil && response.Status == grpc_health_v1.HealthCheckResponse_SERVING {
			return nil
		}
		if checkErr != nil && status.Code(checkErr) != codes.Unavailable && status.Code(checkErr) != codes.NotFound {
			return fmt.Errorf("check daemon recovery health: %w", checkErr)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("wait for daemon recovery: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}
```

- [ ] **Step 5: Register recovery health on the user daemon**

In `pkg/daemon/daemon.go`, replace the direct health registration with a variable:

```go
healthServer := health.NewServer()
grpc_health_v1.RegisterHealthServer(svr, healthServer)
```

Keep the existing `!o.IsSudo` block, but start recovery through the new helper:

```go
if !o.IsSudo {
	startRecoveryHealth(healthServer, func() { o.svr.RestoreAndReconcile(o.ctx) })
	// Continuously track root-daemon liveness so `kubevpn status` reflects a crashed
	// root daemon within ~one probe interval instead of waiting for the 90s heartbeat.
	go o.svr.MonitorSudoLiveness(o.ctx)
}
```

Do not register `kubevpn.recovery` on the sudo daemon.

- [ ] **Step 6: Document the recovery-health contract**

In `docs/35-daemon-bootstrap.md`, replace the statement that Status uses read-only acquisition with:

```markdown
`status` calls `StartupDaemon` and then waits for the named health service
`kubevpn.recovery` before issuing its Status RPC. The user daemon marks this service
`NOT_SERVING` before `RestoreAndReconcile` and `SERVING` only after the complete replay
attempt returns. The wait polls every 50ms with a 60-second maximum and respects an
earlier caller deadline. Readiness means replay finished; it does not assert that every
recovered connection is healthy. The sudo daemon does not register this service.
`connection list` and its offline Store fallback remain read-only.
```

- [ ] **Step 7: Run focused tests and the required verification loop**

Run:

```sh
go test ./pkg/daemon -run 'Test(RecoveryHealth|Integration_RecoveryHealth)' -count=1
go test ./pkg/daemon/action -run '^TestRestoreAndReconcileReplaysStoreWithoutLegacyDB$' -count=1
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Expected: all commands exit 0, including the real restart and user-only health tests.

- [ ] **Step 8: Commit Task 1**

```sh
git add pkg/daemon/recovery.go pkg/daemon/recovery_test.go \
  pkg/daemon/recovery_integration_test.go pkg/daemon/daemon.go \
  docs/35-daemon-bootstrap.md
git commit -m "feat: expose daemon recovery readiness"
```

---

### Task 2: Automatic status startup, command ordering tests, and rule updates

**Files:**
- Modify: `cmd/kubevpn/cmds/status.go:26-35,76-101`
- Create: `cmd/kubevpn/cmds/status_recovery_test.go`
- Modify: `cmd/kubevpn/cmds/readonly_test.go:26-33`
- Modify: `CLAUDE.md:67,340`
- Modify: `AGENTS.md:43-46`

**Interfaces:**
- Consumes: `daemon.StartupDaemon(ctx context.Context) error`.
- Consumes: `daemon.WaitForRecovery(ctx context.Context) error` from Task 1.
- Test seams: `statusStartupDaemon` and `statusWaitForRecovery`.
- Query/output behavior after recovery remains the existing `queryReadOnlyStatus` and `genOutput` path.

- [ ] **Step 1: Write failing command-order and startup-error tests**

Create `cmd/kubevpn/cmds/status_recovery_test.go`:

```go
package cmds

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestStatusStartsDaemonsAndWaitsBeforeQuery(t *testing.T) {
	oldStart, oldWait, oldClient, oldSnapshot := statusStartupDaemon, statusWaitForRecovery, readOnlyDaemonClient, readOnlySnapshot
	t.Cleanup(func() {
		statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait
		readOnlyDaemonClient, readOnlySnapshot = oldClient, oldSnapshot
	})
	var calls []string
	statusStartupDaemon = func(context.Context) error {
		calls = append(calls, "startup")
		return nil
	}
	statusWaitForRecovery = func(context.Context) error {
		calls = append(calls, "wait")
		return nil
	}
	client := &readOnlyRPCClient{statusResponse: &rpc.StatusResponse{}}
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) {
		calls = append(calls, "query")
		return client, nil
	}
	readOnlySnapshot = func() (lifecycle.State, error) {
		t.Fatal("status used offline Store after successful recovery")
		return lifecycle.State{}, nil
	}
	cmd := CmdStatus(nil)
	cmd.SetArgs([]string{"--output", "json"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status recovery failed: %v\n%s", err, output.String())
	}
	if want := []string{"startup", "wait", "query"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("call order=%v, want %v", calls, want)
	}
}

func TestStatusRecoveryStopsOnStartupFailure(t *testing.T) {
	startupErr := errors.New("startup failed")
	oldStart, oldWait := statusStartupDaemon, statusWaitForRecovery
	t.Cleanup(func() { statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait })
	statusStartupDaemon = func(context.Context) error { return startupErr }
	statusWaitForRecovery = func(context.Context) error {
		t.Fatal("recovery wait ran after startup failure")
		return nil
	}
	cmd := CmdStatus(nil)
	cmd.SetArgs([]string{"--output", "json"})
	if err := cmd.Execute(); !errors.Is(err, startupErr) {
		t.Fatalf("status error=%v, want startup failure", err)
	}
}

func TestStatusRecoveryStopsOnWaitFailure(t *testing.T) {
	waitErr := errors.New("recovery wait failed")
	oldStart, oldWait := statusStartupDaemon, statusWaitForRecovery
	t.Cleanup(func() { statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait })
	statusStartupDaemon = func(context.Context) error { return nil }
	statusWaitForRecovery = func(context.Context) error { return waitErr }
	cmd := CmdStatus(nil)
	cmd.SetArgs([]string{"--output", "json"})
	if err := cmd.Execute(); !errors.Is(err, waitErr) {
		t.Fatalf("status error=%v, want recovery wait failure", err)
	}
}
```

Replace `TestStatusCommandHasNoDaemonStartupPreRun` in `readonly_test.go` with:

```go
func TestStatusStartsRecoveryButConnectionListDoesNot(t *testing.T) {
	if cmd := CmdStatus(nil); cmd.PreRunE == nil {
		t.Fatal("status does not start daemon recovery")
	}
	if cmd := cmdConnectionList(nil); cmd.PreRunE != nil {
		t.Fatal("connection list starts daemons in PreRunE")
	}
}
```

- [ ] **Step 2: Run the command tests to verify RED**

Run:

```sh
go test ./cmd/kubevpn/cmds -run 'TestStatus(Starts|Recovery)' -count=1
```

Expected: compilation fails because `statusStartupDaemon` and `statusWaitForRecovery` are undefined; the revised PreRun expectation also fails.

- [ ] **Step 3: Implement automatic startup and recovery wait**

Add the logging import to `cmd/kubevpn/cmds/status.go`:

```go
plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
```

Add these test seams near `readOnlyDaemonClient`:

```go
var (
	statusStartupDaemon   = daemon.StartupDaemon
	statusWaitForRecovery = daemon.WaitForRecovery
)
```

Add this `PreRunE` to `CmdStatus`, immediately before `RunE`:

```go
PreRunE: func(cmd *cobra.Command, args []string) error {
	cmd.SetContext(plog.WithLogger(cmd.Context(), plog.NewClientLogger()))
	if err := statusStartupDaemon(cmd.Context()); err != nil {
		return err
	}
	return statusWaitForRecovery(cmd.Context())
},
```

Keep the existing Status RPC, offline helper used by `connection list`, and all rendering code unchanged.

- [ ] **Step 4: Update the freeze exception documentation**

In `CLAUDE.md`, change the architecture label on line 67 to:

```markdown
cmd/kubevpn/cmds/     CLI command definitions (frozen; server.go rename and status recovery exceptions below)
```

Append to the `cmd/` rule on line 340:

```markdown
One additional user-approved exception applies only to `cmd/kubevpn/cmds/status.go`:
`status` may start both daemons and wait for `kubevpn.recovery` before querying, while
its successful output formats remain unchanged. `connection list` remains read-only.
```

In `AGENTS.md`, append to the `cmd/` constraint on lines 43-46:

```markdown
One additional user-approved exception applies only to `status`: it may start both
daemons and wait for `kubevpn.recovery` before querying. Successful output formats
remain unchanged, and `connection list` remains read-only.
```

- [ ] **Step 5: Run command tests and the complete verification loop**

Run:

```sh
go test ./cmd/kubevpn/cmds -run 'Test(Status|Offline|ReadOnly)' -count=1
go test ./pkg/daemon -run 'Test(RecoveryHealth|Integration_RecoveryHealth)' -count=1
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Expected: all commands exit 0. The old status read-only PreRun expectation is the only intentionally changed assertion; `connection list`, logs, and route-search remain read-only.

- [ ] **Step 6: Commit Task 2**

```sh
git add cmd/kubevpn/cmds/status.go cmd/kubevpn/cmds/status_recovery_test.go \
  cmd/kubevpn/cmds/readonly_test.go CLAUDE.md AGENTS.md
git commit -m "feat: recover daemons automatically for status"
```

## Final review checklist

- [ ] Confirm `git diff --check` passes and no generated files changed.
- [ ] Confirm the user daemon exposes `kubevpn.recovery`, the sudo daemon does not, and readiness follows the return of `RestoreAndReconcile`.
- [ ] Confirm the command order is startup → recovery wait → Status RPC → rendering, including empty Store behavior.
- [ ] Confirm `connection list` and other read-only commands are unchanged.
- [ ] Confirm the real daemon restart integration test passes without a live cluster or host VPN changes.
- [ ] Run the final whole-branch review before pushing or opening a PR.
