# Retry and Context Safety Optimization Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make pod copy, HTTP downloads, Docker polling, tunnel reconnects, DHCP/rent-IP initialization, and existing retry waits safe and context-aware without changing core packet replay rules.

**Architecture:** Each subsystem retains its own retry policy. A small HTTP-specific helper is shared by the regular downloader and krew generator; no generic retry framework is introduced. Long-lived daemon sessions and detached bounded cleanup remain detached, while bounded operations explicitly receive their caller's context.

**Tech Stack:** Go 1.26+, `context`, `io.Pipe`, `archive/tar`, `httptest`, `net.Pipe`, `fake.NewSimpleClientset`, real gRPC test servers, `k8s.io/apimachinery/pkg/util/wait`, `k8s.io/kubectl/pkg/cmd/exec`.

## Global Constraints

- Do not modify any existing file under `cmd/`.
- Do not change MTU; `config.DefaultMTU` remains 1415.
- Do not add a generic project-wide retry framework.
- Do not retry caller cancellation, deadline expiry, permanent API failures, or normal EOF.
- Continue positive TCP short writes only on the same connection; never replay a partially written frame on another connection.
- Preserve `Forwarder.DialContext` and `MaxRetries` for compatibility; only the tunnel dial callback becomes single-attempt.
- Preserve `CopyOptions.Run()` and the existing download APIs as compatibility wrappers.
- Use `plog.G(ctx)` with the `plog` import alias when logging.
- Wrap errors with `%w`; use lowercase error text without trailing punctuation.
- Every task runs its focused tests before its commit. Do not commit unrelated untracked plan files.
- No test that lacks the `integration` build tag may contact a real cluster. Use fake clientsets, `httptest`, `net.Pipe`, and local gRPC listeners.
- `fake.Clientset` does not model ResourceVersion conflicts; do not assert conflict counts from it.

## File Map

| File | Responsibility |
|---|---|
| `pkg/cp/cp.go` | Context-aware copy execution and tar producer error propagation |
| `pkg/cp/retry.go` | Complete-copy retry policy and cancellable retry delay |
| `pkg/cp/retry_integration_test.go` | Real tar/untar pipeline with controllable remote executor |
| `pkg/run/volume.go` | Pass the run context into pod copy |
| `pkg/util/exec_retry.go` | Share transient exec classification and provide context-aware exec retry |
| `pkg/util/http_retry.go` | Context-compatible file/stream download entry points |
| `pkg/util/httputil/retry.go` | HTTP-only retry policy and bounded default client |
| `pkg/util/httputil/retry_integration_test.go` | Real HTTP retry/cancellation tests |
| `pkg/util/krew/http.go` | Delegate krew downloads to the HTTP-only helper |
| `pkg/util/upgrade.go` | Context-compatible manifest and binary download variants |
| `pkg/upgrade/upgrade.go` | Propagate the upgrade context through fallback and installation |
| `pkg/util/docker.go` | Cancellable Docker running-state polling |
| `pkg/util/docker_context_test.go` | Docker polling state/cancellation tests |
| `pkg/endpoint/forwarder.go` | Make the tunnel callback perform one dial |
| `pkg/endpoint/forwarder_test.go` | Verify single dial while preserving public retry behavior |
| `pkg/nodeagent/runtime.go` | Cap tunnel restart delay and reset it after stable operation |
| `pkg/nodeagent/runtime_test.go` | Restart-delay sequence and stable-reset tests |
| `pkg/xds/internal/leases/manager.go` | Fail permanent DHCP initialization errors immediately |
| `pkg/xds/internal/leases/tun_config_init_test.go` | DHCP transient recovery and permanent-error tests |
| `pkg/network/address.go` | Preserve the final rent-IP cause and avoid a trailing wait |
| `pkg/network/network_transport_integration_test.go` | Real gRPC rent-IP failure/conflict tests |
| `pkg/cluster/manager/api_read_retry.go` | Context-aware K8s read retry |
| `pkg/cluster/manager/api_read_retry_test.go` | Cancellation during K8s retry delay |
| `pkg/cluster/manager/discovery.go` | Pass context to `retryAPIRead` |
| `pkg/util/exec_retry_test.go` | Cancellation during pod-exec retry delay |
| `pkg/util/pod.go` | Pass context to `retryTransientExec` |
| `pkg/tunnel/device.go` | Cancellable single-packet TUN read backoff |
| `pkg/tunnel/tun_device_tolerate_test.go` | Cancellation during single-read retry delay |

---

### Task 1: Safe, Context-Aware Pod Copy

**Files:**
- Modify: `pkg/cp/cp.go`
- Create: `pkg/cp/retry.go`
- Create: `pkg/cp/retry_integration_test.go`
- Modify: `pkg/util/exec_retry.go`
- Modify: `pkg/run/volume.go:58`

**Interfaces:**
- Consumes: `exec.RemoteExecutor`, `util.DefaultRemoteExecutor{Ctx: ctx}`, and the existing `CopyOptions.untarAll`.
- Produces: `func (o *CopyOptions) RunContext(ctx context.Context) error`; existing `Run()` remains. `util.IsTransientExecStreamErr(err error) bool` is exported for the copy retry policy.

- [ ] **Step 1: Add failing end-to-end copy tests**

Create `pkg/cp/retry_integration_test.go` with a fake executor that feeds actual tar archives to `ExecOptions` and the real untar implementation:

```go
package cp

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type scriptedCopyExecutor struct {
	calls    int
	archives [][]byte
	errs     []error
	called   chan struct{}
}

func (e *scriptedCopyExecutor) Execute(_ *url.URL, _ *restclient.Config, _ io.Reader, stdout, _ io.Writer, _ bool, _ remotecommand.TerminalSizeQueue) error {
	i := e.calls
	e.calls++
	if e.called != nil {
		e.called <- struct{}{}
	}
	if i < len(e.archives) {
		if _, err := stdout.Write(e.archives[i]); err != nil {
			return err
		}
	}
	if i < len(e.errs) {
		return e.errs[i]
	}
	return nil
}

func (e *scriptedCopyExecutor) ExecuteWithContext(_ context.Context, u *url.URL, c *restclient.Config, in io.Reader, out, errOut io.Writer, tty bool, q remotecommand.TerminalSizeQueue) error {
	return e.Execute(u, c, in, out, errOut, tty, q)
}

func makeCopyArchive(t *testing.T, content string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: "src/file.txt", Mode: 0o600, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newCopyPipeline(executor *scriptedCopyExecutor, maxTries int) (*CopyOptions, fileSpec, localPath) {
	o := &CopyOptions{
		Clientset: fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}),
		ClientConfig: &restclient.Config{
			Host: "https://127.0.0.1", APIPath: "/api",
			GroupVersion: &schema.GroupVersion{Version: "v1"},
			NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		},
		MaxTries: maxTries,
		executor: executor,
	}
	o.ErrOut = io.Discard
	src := fileSpec{PodName: "p", PodNamespace: "default", File: remotePath("/src")}
	return o, src, localPath(os.TempDir())
}

func TestCopyPipeline_TransientFailureRestartsCompleteArchive(t *testing.T) {
	full := makeCopyArchive(t, "complete")
	executor := &scriptedCopyExecutor{
		archives: [][]byte{full[:len(full)/2], full},
		errs: []error{fmt.Errorf("remote stream: %w", io.EOF), nil},
	}
	o, src, _ := newCopyPipeline(executor, 1)
	dest := localPath(t.TempDir())
	if err := o.retryCopyFromPod(context.Background(), src, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest.String(), "file.txt"))
	if err != nil || string(got) != "complete" {
		t.Fatalf("copied content=%q err=%v", got, err)
	}
	if executor.calls != 2 {
		t.Fatalf("executions=%d, want 2", executor.calls)
	}
}

func TestCopyPipeline_NormalEOFAndPermanentErrorDoNotRetry(t *testing.T) {
	t.Run("normal EOF", func(t *testing.T) {
		executor := &scriptedCopyExecutor{archives: [][]byte{makeCopyArchive(t, "ok")}}
		o, src, _ := newCopyPipeline(executor, 10)
		if err := o.retryCopyFromPod(context.Background(), src, localPath(t.TempDir())); err != nil {
			t.Fatal(err)
		}
		if executor.calls != 1 {
			t.Fatalf("normal EOF caused %d executions", executor.calls)
		}
	})
	t.Run("permanent error", func(t *testing.T) {
		permanent := errors.New("command terminated with exit code 1")
		executor := &scriptedCopyExecutor{errs: []error{permanent}}
		o, src, _ := newCopyPipeline(executor, 10)
		if err := o.retryCopyFromPod(context.Background(), src, localPath(t.TempDir())); err == nil || executor.calls != 1 {
			t.Fatalf("permanent error retried: calls=%d err=%v", executor.calls, err)
		}
	})
}

func TestCopyPipeline_CancelRetryDelay(t *testing.T) {
	executor := &scriptedCopyExecutor{
		errs: []error{fmt.Errorf("remote stream: %w", io.EOF)},
		called: make(chan struct{}, 1),
	}
	o, src, _ := newCopyPipeline(executor, -1)
	old := copyRetryBackoff
	copyRetryBackoff.Duration = time.Hour
	copyRetryBackoff.Factor = 1
	t.Cleanup(func() { copyRetryBackoff = old })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- o.retryCopyFromPod(ctx, src, localPath(t.TempDir())) }()
	<-executor.called
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("copy remained in retry delay after cancellation")
	}
}
```

Use a fresh temporary destination per subtest. Do not call `t.Parallel()` because the cancellation test replaces `copyRetryBackoff`.

- [ ] **Step 2: Run the copy tests and verify the missing API fails**

Run: `go test ./pkg/cp -run 'TestCopyPipeline_' -count=1`
Expected: compilation fails because `retryCopyFromPod`, `copyRetryBackoff`, and `CopyOptions.executor` do not exist.

- [ ] **Step 3: Implement complete-copy retry and context propagation**

Create `pkg/cp/retry.go`:

```go
package cp

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

var copyRetryBackoff = struct {
	Duration time.Duration
	Factor   float64
	Cap      time.Duration
}{Duration: 500 * time.Millisecond, Factor: 2, Cap: 5 * time.Second}

func (o *CopyOptions) retryCopyFromPod(ctx context.Context, src fileSpec, dest localPath) error {
	delay := copyRetryBackoff.Duration
	for retries := 0; ; {
		err := o.copyFromPod(ctx, src, dest)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == io.EOF || !util.IsTransientExecStreamErr(err) {
			return err
		}
		if o.MaxTries >= 0 && retries >= o.MaxTries {
			return err
		}
		retries++
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(time.Duration(float64(delay)*copyRetryBackoff.Factor), copyRetryBackoff.Cap)
	}
}
```

In `pkg/util/exec_retry.go`, rename the classifier so both pod-exec and copy use the same predicates:

```go
// IsTransientExecStreamErr reports whether a pod exec/copy stream error is safe to retry.
func IsTransientExecStreamErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"error stream protocol error",
		"error copying from local connection to remote stream",
		"error copying from remote stream to local connection",
		"connection reset by peer",
		"unexpected eof",
		"broken pipe",
		"http2:",
		"use of closed network connection",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
```

Change the existing `retryTransientExec` predicate to call `IsTransientExecStreamErr`. Retain the following unexported wrapper until the existing tests migrate in Task 8:

```go
func isTransientExecStreamErr(err error) bool {
	return IsTransientExecStreamErr(err)
}
```

The later context task changes the retry helper's signature.

In `pkg/cp/cp.go`, add an unexported `executor exec.RemoteExecutor` field to `CopyOptions`, then use these entry points:

```go
// Run performs the copy using a background operation for compatibility.
func (o *CopyOptions) Run() error {
	return o.RunContext(context.Background())
}

// RunContext performs the copy and cancels remote I/O and retry waits with ctx.
func (o *CopyOptions) RunContext(ctx context.Context) error {
	srcSpec, err := extractFileSpec(o.args[0])
	if err != nil {
		return err
	}
	destSpec, err := extractFileSpec(o.args[1])
	if err != nil {
		return err
	}
	if len(srcSpec.PodName) != 0 && len(destSpec.PodName) != 0 {
		return fmt.Errorf("one of src or dest must be a local file specification")
	}
	if len(srcSpec.File.String()) == 0 || len(destSpec.File.String()) == 0 {
		return errors.New("filepath cannot be empty")
	}
	if len(srcSpec.PodName) != 0 {
		return o.retryCopyFromPod(ctx, srcSpec, destSpec.File.(localPath))
	}
	if len(destSpec.PodName) != 0 {
		return o.copyToPod(ctx, srcSpec, destSpec, &exec.ExecOptions{})
	}
	return fmt.Errorf("one of src or dest must be a remote file specification")
}
```

Pass `ctx` to `checkDestinationIsDir`, `copyToPod`, `copyFromPod`, and `execute`. `execute` injects the test executor or the context-aware production executor:

```go
func (o *CopyOptions) execute(ctx context.Context, options *exec.ExecOptions) error {
	if len(options.Namespace) == 0 {
		options.Namespace = o.Namespace
	}
	if len(o.Container) > 0 {
		options.ContainerName = o.Container
	}
	options.Config = o.ClientConfig
	options.PodClient = o.Clientset.CoreV1()
	if options.Executor == nil {
		if o.executor != nil {
			options.Executor = o.executor
		} else {
			options.Executor = &util.DefaultRemoteExecutor{Ctx: ctx}
		}
	}
	if err := options.Validate(); err != nil {
		return err
	}
	return options.Run()
}
```

Replace `TarPipe` and its retry fields with a single-attempt producer:

```go
func (o *CopyOptions) copyFromPod(ctx context.Context, src fileSpec, dest localPath) error {
	reader, writer := io.Pipe()
	srcFile := src.File.(remotePath)
	destFile := dest
	prefix := stripPathShortcuts(srcFile.StripSlashes().Clean().String())
	options := &exec.ExecOptions{
		StreamOptions: exec.StreamOptions{
			IOStreams: genericiooptions.IOStreams{Out: writer, ErrOut: o.ErrOut},
			Namespace: src.PodNamespace,
			PodName: src.PodName,
		},
		Command: []string{"tar", "cfh", "-", src.File.String()},
	}
	go func() {
		if err := o.execute(ctx, options); err != nil {
			_ = writer.CloseWithError(fmt.Errorf("remote tar: %w", err))
			return
		}
		_ = writer.Close()
	}()
	return o.untarAll(prefix, destFile, reader)
}
```

For the upload producer in `copyToPod`, propagate local tar failures:

```go
go func(src localPath, dest remotePath, writer *io.PipeWriter) {
	if err := makeTar(src, dest, writer); err != nil {
		_ = writer.CloseWithError(fmt.Errorf("local tar: %w", err))
		return
	}
	_ = writer.Close()
}(srcFile, destFile, writer)
```

The upload `checkDestinationIsDir` call and final `o.execute` call receive the same `ctx`. In `pkg/run/volume.go`, replace `copyOptions.Run()` with `copyOptions.RunContext(ctx)`.

- [ ] **Step 4: Run copy and affected package tests**

Run: `go test ./pkg/cp ./pkg/run ./pkg/util -run 'TestCopyPipeline_|TestIsTransientExecStreamErr|TestRetryTransientExec_' -count=1`
Expected: all selected tests pass. If the fake pod requires a running container, set one `ContainerStatus{Ready: true}` in the test fixture rather than bypassing validation.

- [ ] **Step 5: Commit the copy change**

```bash
git add pkg/cp/cp.go pkg/cp/retry.go pkg/cp/retry_integration_test.go pkg/util/exec_retry.go pkg/run/volume.go
git commit -m "fix: make pod copy retries safe and cancellable"
```

---

### Task 2: Context-Aware HTTP Retry and Upgrade Downloads

**Files:**
- Create: `pkg/util/httputil/retry.go`
- Create: `pkg/util/httputil/retry_integration_test.go`
- Modify: `pkg/util/file.go`
- Create: `pkg/util/http_retry.go`
- Modify: `pkg/util/krew/http.go`
- Modify: `pkg/util/upgrade.go`
- Modify: `pkg/upgrade/upgrade.go`

**Interfaces:**
- Consumes: standard `http.Client` and caller contexts.
- Produces: `httputil.Get(ctx context.Context, client *http.Client, uri string) (*http.Response, error)` and the four context variants listed in the approved spec.

- [ ] **Step 1: Write failing real-server HTTP tests**

Create `pkg/util/httputil/retry_integration_test.go`:

```go
package httputil

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestGet_TransientResponsesThenSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = io.WriteString(w, "release")
		}
	}))
	defer srv.Close()
	var delays []time.Duration
	old := waitForRetry
	waitForRetry = func(_ context.Context, d time.Duration) error { delays = append(delays, d); return nil }
	t.Cleanup(func() { waitForRetry = old })
	resp, err := Get(context.Background(), nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "release" || calls.Load() != 3 {
		t.Fatalf("body=%q calls=%d", body, calls.Load())
	}
	if len(delays) != 2 || delays[0] != 2*time.Second || delays[1] != 4*time.Second {
		t.Fatalf("delays=%v", delays)
	}
}

func TestGet_NoTrailingDelayAndPermanentResponse(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			var waits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
			}))
			defer srv.Close()
			old := waitForRetry
			waitForRetry = func(_ context.Context, _ time.Duration) error { waits.Add(1); return nil }
			t.Cleanup(func() { waitForRetry = old })
			resp, err := Get(context.Background(), nil, srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			wantCalls, wantWaits := int32(1), int32(0)
			if status == http.StatusNotFound {
				wantCalls, wantWaits = 4, 3
			}
			if calls.Load() != wantCalls || waits.Load() != wantWaits {
				t.Fatalf("calls=%d waits=%d", calls.Load(), waits.Load())
			}
		})
	}
}

func TestGet_CancelRetryWait(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	entered := make(chan struct{})
	old := waitForRetry
	waitForRetry = func(ctx context.Context, _ time.Duration) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { waitForRetry = old })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := Get(ctx, nil, srv.URL); done <- err }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTP retry ignored cancellation")
	}
}
```

- [ ] **Step 2: Verify the HTTP helper is missing**

Run: `go test ./pkg/util/httputil -count=1`
Expected: compilation fails because `Get` and `waitForRetry` do not exist.

- [ ] **Step 3: Implement the HTTP-only retry helper**

Create `pkg/util/httputil/retry.go`:

```go
package httputil

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

const (
	maxAttempts = 4
	drainLimit  = 4096
)

var defaultClient = &http.Client{Transport: func() http.RoundTripper {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	return transport
}()}

var waitForRetry = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func Get(ctx context.Context, client *http.Client, uri string) (*http.Response, error) {
	if client == nil {
		client = defaultClient
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if !shouldRetry(ctx, resp, err) {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimit))
			_ = resp.Body.Close()
		}
		if attempt == maxAttempts-1 {
			return resp, err
		}
		delay := min(2*time.Second*(1<<attempt), 10*time.Second)
		if err := waitForRetry(ctx, delay); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func shouldRetry(ctx context.Context, resp *http.Response, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if err != nil {
		var netErr net.Error
		return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
			strings.Contains(strings.ToLower(err.Error()), "http2:")
	}
	if resp == nil {
		return false
	}
	return resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusRequestTimeout ||
		resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
}
```

The final `return nil, nil` is unreachable but keeps the loop total. `Get` returns the last response for HTTP failures so existing status handling remains intact.

- [ ] **Step 4: Add context-compatible download and upgrade APIs**

In `pkg/util/file.go`, make existing exported functions wrappers and remove the old local `getWithRetry`, `checkRetry`, `backoff`, and retry constants:

```go
func DownloadFileWithName(uri, name string) (string, error) {
	return DownloadFileWithNameContext(context.Background(), uri, name)
}

func DownloadFileStream(uri string) ([]byte, error) {
	return DownloadFileStreamContext(context.Background(), uri)
}
```

Create `pkg/util/http_retry.go` with the existing file-writing logic moved into context variants; `httputil.Get` supplies the response:

```go
package util

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/wencaiwulue/kubevpn/v2/pkg/util/httputil"
)

func getWithRetry(ctx context.Context, uri string) (*http.Response, error) {
	return httputil.Get(ctx, nil, uri)
}

func DownloadFileWithNameContext(ctx context.Context, uri, name string) (string, error) {
	resp, err := getWithRetry(ctx, uri)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading file %s failed. status code: %d, expected: %d", uri, resp.StatusCode, http.StatusOK)
	}
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		return "", err
	}
	out, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	defer out.Close()
	if _, err = io.Copy(out, resp.Body); err != nil {
		return "", fmt.Errorf("failed to save file %s: %w", filepath.Join(dir, name), err)
	}
	return filepath.Join(dir, name), nil
}

func DownloadFileStreamContext(ctx context.Context, uri string) ([]byte, error) {
	resp, err := getWithRetry(ctx, uri)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading file %s failed. status code: %d, expected: %d", uri, resp.StatusCode, http.StatusOK)
	}
	return io.ReadAll(resp.Body)
}
```

Keep `drainBody` only if another caller still uses it; otherwise remove it after `rg -n 'drainBody|getWithRetry|checkRetry' pkg/util pkg/upgrade`.

Replace `pkg/util/krew/http.go` with:

```go
package main

import (
	"context"
	"net/http"

	"github.com/wencaiwulue/kubevpn/v2/pkg/util/httputil"
)

func getWithRetry(uri string) (*http.Response, error) {
	return httputil.Get(context.Background(), nil, uri)
}
```

In `pkg/util/upgrade.go`, add compatibility wrappers and context variants. `GetManifestContext` contains the existing mirror loop and parsing, but each mirror request is:

```go
req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, a, nil)
if reqErr != nil {
	errs = append(errs, reqErr)
	continue
}
resp, err = httpCli.Do(req)
```

`DownloadContext` contains the existing file/progress logic, replacing `client.Get(url)` with:

```go
req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
if err != nil {
	return err
}
get, err := client.Do(req)
```

The old `GetManifest` and `Download` call the new variants with `context.Background()`.

In `pkg/upgrade/upgrade.go`:

- `needsUpgrade` calls `util.GetManifestContext(ctx, ...)` and `util.DownloadFileStreamContext(ctx, v)`.
- `downloadAndInstall` gains `ctx context.Context` and calls `util.DownloadContext(ctx, ...)`.
- `Main` calls `downloadAndInstall(ctx, client, url)`.

- [ ] **Step 5: Run HTTP and upgrade tests**

Run: `go test ./pkg/util/httputil ./pkg/util ./pkg/upgrade ./pkg/util/krew -count=1`
Expected: all tests pass, including real-server retry and cancellation tests.

- [ ] **Step 6: Commit the HTTP change**

```bash
git add pkg/util/httputil/retry.go pkg/util/httputil/retry_integration_test.go pkg/util/file.go pkg/util/http_retry.go pkg/util/krew/http.go pkg/util/upgrade.go pkg/upgrade/upgrade.go
git commit -m "fix: propagate context through HTTP retries and upgrades"
```

---

### Task 3: Docker Polling Cancellation

**Files:**
- Modify: `pkg/util/docker.go:173`
- Create: `pkg/util/docker_context_test.go`

**Interfaces:**
- Consumes: existing `ContainerInspect(ctx, name)`.
- Produces: `WaitDockerContainerRunning` returns `ctx.Err()` on cancellation; a package-level `inspectContainer` seam is used only by tests.

- [ ] **Step 1: Write failing Docker cancellation tests**

```go
package util

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
)

func TestWaitDockerContainerRunning_ContextStates(t *testing.T) {
	old := inspectContainer
	t.Cleanup(func() { inspectContainer = old })
	t.Run("cancel before inspection", func(t *testing.T) {
		calls := 0
		inspectContainer = func(context.Context, string) (types.ContainerJSON, error) { calls++; return types.ContainerJSON{}, nil }
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := WaitDockerContainerRunning(ctx, "sidecar"); !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("cancel after pending inspection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		inspectContainer = func(context.Context, string) (types.ContainerJSON, error) {
			calls++
			cancel()
			return types.ContainerJSON{State: &types.ContainerState{Running: false}}, nil
		}
		started := time.Now()
		if err := WaitDockerContainerRunning(ctx, "sidecar"); !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
		if time.Since(started) >= time.Second {
			t.Fatal("cancellation waited for the polling interval")
		}
	})
	t.Run("running", func(t *testing.T) {
		inspectContainer = func(context.Context, string) (types.ContainerJSON, error) {
			return types.ContainerJSON{State: &types.ContainerState{Running: true}}, nil
		}
		if err := WaitDockerContainerRunning(context.Background(), "sidecar"); err != nil {
			t.Fatal(err)
		}
	})
}
```

- [ ] **Step 2: Verify cancellation currently fails**

Run: `go test ./pkg/util -run TestWaitDockerContainerRunning_ContextStates -count=1`
Expected: compilation fails because `inspectContainer` does not exist; after introducing only the seam, the old implementation returns nil on cancellation and the tests fail.

- [ ] **Step 3: Implement cancellable polling**

In `docker.go`, add `var inspectContainer = ContainerInspect` and replace the wait function:

```go
func WaitDockerContainerRunning(ctx context.Context, name string) error {
	plog.G(ctx).Infof("Wait container %s to be running...", name)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		inspect, err := inspectContainer(ctx, name)
		if err != nil {
			return err
		}
		if inspect.State != nil && (inspect.State.Status == "exited" || inspect.State.Status == "dead" || inspect.State.Dead) {
			return fmt.Errorf("container status: %s", inspect.State.Status)
		}
		if inspect.State != nil && inspect.State.Running {
			plog.G(ctx).Infof("Container %s is running now", name)
			return nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
```

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/util -run 'TestWaitDockerContainerRunning_ContextStates|TestRunLogs' -count=1`
Expected: PASS.

```bash
git add pkg/util/docker.go pkg/util/docker_context_test.go
git commit -m "fix: honor cancellation while waiting for Docker containers"
```

---

### Task 4: Remove Nested Tunnel Dial Retries

**Files:**
- Modify: `pkg/endpoint/forwarder.go:90`
- Modify: `pkg/endpoint/forwarder_test.go:10`

**Interfaces:**
- Consumes: `Forwarder.dial(ctx)` and the existing `connSlot` retry loop.
- Produces: `TunnelConfig().DialContext` performs one underlying dial. Public `Forwarder.DialContext` is unchanged.

- [ ] **Step 1: Update the integration test to require one dial**

In `TestTunnelConfigTypedConnectorBoundary`, make the transporter return `raw` on the first call and require `attempts == 1`. Add this failure case:

```go
func TestTunnelConfigDialDoesNotRetryInternally(t *testing.T) {
	attempts := 0
	f := &Forwarder{
		Addr: "pipe",
		MaxRetries: 5,
		Transporter: &mockTransporter{dialFn: func(context.Context, string) (net.Conn, error) {
			attempts++
			return nil, net.ErrClosed
		}},
		Connector: &mockConnector{connectFn: func(_ context.Context, c net.Conn) (net.Conn, error) { return c, nil }},
	}
	conn, err := f.TunnelConfig().DialContext(context.Background())
	if !errors.Is(err, net.ErrClosed) || conn != nil {
		t.Fatalf("conn=%v err=%v", conn, err)
	}
	if attempts != 1 {
		t.Fatalf("tunnel callback performed %d dials, want 1", attempts)
	}
}
```

Add `errors` to the test imports. Keep `TestForwarder_DialContext_RetryOnError` unchanged and still expecting three calls.

- [ ] **Step 2: Verify the new test fails**

Run: `go test ./pkg/endpoint -run 'TestTunnelConfigDialDoesNotRetryInternally|TestForwarder_DialContext_RetryOnError' -count=1`
Expected: the new test reports five attempts; the public retry test passes.

- [ ] **Step 3: Make the tunnel callback single-attempt**

Replace the callback body in `Forwarder.TunnelConfig`:

```go
return &tunnel.DialConfig{Addr: f.Addr, DialContext: func(ctx context.Context) (*wire.Conn, error) {
	conn, err := f.dial(ctx)
	if err != nil {
		return nil, err
	}
	framed, ok := conn.(*wire.Conn)
	if !ok || framed == nil {
		if !ok && conn != nil {
			_ = conn.Close()
		}
		return nil, fmt.Errorf("tunnel connector returned %T, expected non-nil *wire.Conn", conn)
	}
	return framed, nil
}}
```

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/endpoint ./pkg/tunnel -run 'TestTunnelConfig|TestForwarder_|TestConnSlot|TestRetry' -count=1`
Expected: PASS.

```bash
git add pkg/endpoint/forwarder.go pkg/endpoint/forwarder_test.go
git commit -m "fix: leave tunnel reconnect retries to the connection slot"
```

---

### Task 5: Correct Node-Agent Restart Backoff

**Files:**
- Modify: `pkg/nodeagent/runtime.go:188`
- Create: `pkg/nodeagent/runtime_test.go`

**Interfaces:**
- Consumes: the existing node-agent process context.
- Produces: `tunnelRestartDelay(current time.Duration, stable bool) (wait, next time.Duration)` with a 10s cap and stable reset.

- [ ] **Step 1: Write the failing restart policy test**

```go
package nodeagent

import (
	"testing"
	"time"
)

func TestTunnelRestartDelay_SequenceAndStableReset(t *testing.T) {
	current := time.Second
	wantWaits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i, want := range wantWaits {
		wait, next := tunnelRestartDelay(current, false)
		if wait != want {
			t.Fatalf("step %d wait=%v want=%v", i, wait, want)
		}
		current = next
	}
	wait, next := tunnelRestartDelay(current, true)
	if wait != time.Second || next != 2*time.Second {
		t.Fatalf("stable reset wait=%v next=%v", wait, next)
	}
}
```

- [ ] **Step 2: Verify the helper is absent and document the old failure**

Run: `go test ./pkg/nodeagent -run TestTunnelRestartDelay_SequenceAndStableReset -count=1`
Expected: compilation fails because the helper does not exist. The old loop is known to produce 16s after 8s and never reset after stable execution.

- [ ] **Step 3: Implement capped delay and stable reset**

Add to `runtime.go`:

```go
func tunnelRestartDelay(current time.Duration, stable bool) (wait, next time.Duration) {
	if stable || current <= 0 {
		current = time.Second
	}
	return current, min(current*2, 10*time.Second)
}
```

In `maintainTunnel`, record a valid start time only after `cmd.Start()` succeeds:

```go
started := time.Time{}
err = cmd.Start()
if err == nil {
	started = time.Now()
	plog.G(ctx).Infof("tunnel to %s started", managerService)
	err = cmd.Wait()
}
_ = logFile.Close()
if ctx.Err() != nil {
	return
}
stable := !started.IsZero() && time.Since(started) >= time.Minute
wait, next := tunnelRestartDelay(backoff, stable)
plog.G(ctx).Warnf("[node-agent] tunnel exited, reconnecting: %v", err)
timer := time.NewTimer(wait)
select {
case <-ctx.Done():
	timer.Stop()
	return
case <-timer.C:
}
backoff = next
```

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/nodeagent -count=1`
Expected: PASS.

```bash
git add pkg/nodeagent/runtime.go pkg/nodeagent/runtime_test.go
git commit -m "fix: cap and reset node-agent tunnel restart backoff"
```

---

### Task 6: DHCP Permanent Errors Fail Fast

**Files:**
- Modify: `pkg/xds/internal/leases/manager.go:224`
- Modify: `pkg/xds/internal/leases/tun_config_init_test.go`

**Interfaces:**
- Consumes: `dhcp.Manager.InitDHCP(ctx)` and `initDHCPBackoff`.
- Produces: permanent DHCP initialization errors return after one attempt; transient failures retain the existing eight-step policy.

- [ ] **Step 1: Add a failing Forbidden integration test**

Append to `tun_config_init_test.go`:

```go
func TestInit_ForbiddenFailsWithoutRetry(t *testing.T) {
	setFastInitBackoff(t, 8)
	clientset := fake.NewSimpleClientset(trafficManagerObjects()...)
	var calls atomic.Int32
	clientset.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, config.ConfigMapPodTrafficManager, errors.New("RBAC denied"))
	})
	s, err := newManager(context.Background(), clientset, "kubevpn")
	if err == nil || s != nil || !apierrors.IsForbidden(err) {
		t.Fatalf("server=%v err=%v", s, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Forbidden attempted %d times", calls.Load())
	}
}
```

Add `errors`, `apierrors "k8s.io/apimachinery/pkg/api/errors"`, and `schema "k8s.io/apimachinery/pkg/runtime/schema"` to the imports. Existing transient recovery and connection-refused exhaustion tests remain unchanged.

- [ ] **Step 2: Verify Forbidden is retried by the old implementation**

Run: `go test ./pkg/xds/internal/leases -run 'TestInit_ForbiddenFailsWithoutRetry|TestInit_TransientAPIFailure_RecoversAndServes' -count=1`
Expected: the new test reports eight calls; transient recovery passes.

- [ ] **Step 3: Classify permanent initialization failures**

Add the required `errors` and `apierrors` imports in `manager.go`, then use:

```go
func permanentDHCPInitError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) ||
		apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)
}
```

In the `initDHCPWithRetry` callback, handle the error as follows:

```go
if err := mgr.InitDHCP(ctx); err != nil {
	if permanentDHCPInitError(err) {
		return false, err
	}
	lastErr = err
	plog.G(ctx).Warnf("[TunConfig] InitDHCP failed, will retry: %v", err)
	return false, nil
}
return true, nil
```

The outer function continues returning `lastErr` after transient exhaustion and returns a permanent error directly.

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/xds/internal/leases -run 'TestInit_' -count=1`
Expected: all initialization tests pass.

```bash
git add pkg/xds/internal/leases/manager.go pkg/xds/internal/leases/tun_config_init_test.go
git commit -m "fix: fail permanent DHCP initialization errors promptly"
```

---

### Task 7: Preserve Rent-IP Exhaustion Causes

**Files:**
- Modify: `pkg/network/address.go:49`
- Modify: `pkg/network/network_transport_integration_test.go`

**Interfaces:**
- Consumes: existing real gRPC test listener and seeded transport generation.
- Produces: `rentIPMaxRetries` defaults to 15; exhausted errors wrap the last RPC/conflict cause and no final failure waits for another generation.

- [ ] **Step 1: Add real gRPC failure and conflict tests**

Create a wrapper around `rpc.UnimplementedTunConfigServiceServer` in `network_transport_integration_test.go`:

```go
type rentIPExhaustionServer struct {
	rpc.UnimplementedTunConfigServiceServer
	calls atomic.Int32
	err   error
	ip    string
}

func (s *rentIPExhaustionServer) GetTunIP(context.Context, *rpc.TunIPRequest) (*rpc.TunIPResponse, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return &rpc.TunIPResponse{IPv4: s.ip}, nil
}

func newRentIPExhaustionRuntime(t *testing.T, service *rentIPExhaustionServer, attempts int) *Runtime {
	t.Helper()
	old := rentIPMaxRetries
	rentIPMaxRetries = attempts
	t.Cleanup(func() { rentIPMaxRetries = old })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	rpc.RegisterTunConfigServiceServer(server, service)
	go server.Serve(ln)
	t.Cleanup(server.Stop)
	t.Cleanup(func() { ln.Close() })
	nm := New(Config{ManagerNamespace: "test-ns", OwnerID: "exhaustion"})
	seedTransportEndpoint(t, nm, ln.Addr().String())
	return nm
}

func TestRentIPExhaustionPreservesCause(t *testing.T) {
	t.Run("transport", func(t *testing.T) {
		service := &rentIPExhaustionServer{err: status.Error(codes.Unavailable, "bootstrap unavailable")}
		nm := newRentIPExhaustionRuntime(t, service, 1)
		defer nm.Stop()
		err := nm.rentIP(context.Background())
		if err == nil || !strings.Contains(err.Error(), "bootstrap unavailable") || errors.Is(err, config.ErrTunIPConflict) {
			t.Fatalf("err=%v", err)
		}
		if service.calls.Load() != 1 {
			t.Fatalf("calls=%d", service.calls.Load())
		}
	})
	t.Run("local conflict", func(t *testing.T) {
		service := &rentIPExhaustionServer{ip: "127.0.0.1/32"}
		nm := newRentIPExhaustionRuntime(t, service, 2)
		defer nm.Stop()
		err := nm.rentIP(context.Background())
		if !errors.Is(err, config.ErrTunIPConflict) || service.calls.Load() != 2 {
			t.Fatalf("calls=%d err=%v", service.calls.Load(), err)
		}
	})
}
```

Add `strings` if it is not already imported. Do not run these subtests in parallel because they replace `rentIPMaxRetries`.

- [ ] **Step 2: Verify the old error classification fails**

Run: `go test ./pkg/network -run TestRentIPExhaustionPreservesCause -count=1`
Expected: compilation fails because `rentIPMaxRetries` is absent. After introducing only the variable, the transport case incorrectly wraps `ErrTunIPConflict`; the local-conflict case passes.

- [ ] **Step 3: Preserve the last cause and skip the final generation wait**

In `address.go`, replace the local constant with:

```go
var rentIPMaxRetries = 15
```

Before the loop declare `var lastErr error`. Use `rentIPMaxRetries` as the loop bound. On RPC failure, set `lastErr = err` before classification. In the DeadlineExceeded/Unavailable branch:

```go
nm.transport.signalTransportFailure(generation.id, err)
if i+1 >= rentIPMaxRetries {
	break
}
select {
case <-generation.ctx.Done():
case <-ctx.Done():
	return ctx.Err()
}
```

On a local conflict, set:

```go
lastErr = fmt.Errorf("allocated TUN IP %s conflicts with a local interface: %w", v4.IP, config.ErrTunIPConflict)
```

After the loop, return the retained cause:

```go
if lastErr != nil {
	return fmt.Errorf("get TUN IP from xds after %d attempts: %w", rentIPMaxRetries, lastErr)
}
return fmt.Errorf("failed to allocate a non-conflicting TUN IP after %d attempts: %w", rentIPMaxRetries, config.ErrTunIPConflict)
```

Keep terminal errors, parent cancellation, and successful response handling unchanged.

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/network -run 'TestRentIPExhaustionPreservesCause|TestRuntime_RentIP_|TestTransportIntegration_BootstrapRPCFailureRecovers' -count=1`
Expected: PASS.

```bash
git add pkg/network/address.go pkg/network/network_transport_integration_test.go
git commit -m "fix: preserve rent IP retry exhaustion causes"
```

---

### Task 8: Context-Aware K8s API and Pod-Exec Backoff

**Files:**
- Modify: `pkg/cluster/manager/api_read_retry.go`
- Modify: `pkg/cluster/manager/api_read_retry_test.go`
- Modify: `pkg/cluster/manager/discovery.go:115`
- Modify: `pkg/util/exec_retry.go`
- Modify: `pkg/util/exec_retry_test.go`
- Modify: `pkg/util/pod.go:65`

**Interfaces:**
- Consumes: existing `isTransientAPIReadErr`, `IsTransientExecStreamErr`, and retry backoff variables.
- Produces: `retryAPIRead(ctx context.Context, fn func() error) error` and `retryTransientExec(ctx context.Context, fn func() error) error`.

- [ ] **Step 1: Add cancellation-during-delay tests**

For the API test in `api_read_retry_test.go`:

```go
func TestRetryAPIRead_CancelDuringBackoff(t *testing.T) {
	old := connectReadRetryBackoff
	connectReadRetryBackoff = wait.Backoff{Steps: 2, Duration: time.Hour, Factor: 1}
	t.Cleanup(func() { connectReadRetryBackoff = old })
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- retryAPIRead(ctx, func() error {
			close(called)
			return io.EOF
		})
	}()
	<-called
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("API retry ignored cancellation")
	}
}
```

Add the analogous test in `exec_retry_test.go`, replacing `retryAPIRead` with `retryTransientExec` and `connectReadRetryBackoff` with `execStreamRetryBackoff`. Update existing calls to pass `context.Background()`.

- [ ] **Step 2: Verify the new signatures are absent**

Run: `go test ./pkg/cluster/manager ./pkg/util -run 'CancelDuringBackoff' -count=1`
Expected: compilation fails because the helpers do not accept contexts.

- [ ] **Step 3: Implement context-aware retry loops**

Use this implementation in `api_read_retry.go`:

```go
func retryAPIRead(ctx context.Context, fn func() error) error {
	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, connectReadRetryBackoff, func(context.Context) (bool, error) {
		err := fn()
		if err == nil {
			return true, nil
		}
		if !isTransientAPIReadErr(err) {
			return false, err
		}
		lastErr = err
		return false, nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if wait.Interrupted(err) && lastErr != nil {
		return lastErr
	}
	return err
}
```

Use this implementation in `exec_retry.go`:

```go
func retryTransientExec(ctx context.Context, fn func() error) error {
	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, execStreamRetryBackoff, func(context.Context) (bool, error) {
		err := fn()
		if err == nil {
			return true, nil
		}
		if !IsTransientExecStreamErr(err) {
			return false, err
		}
		lastErr = err
		return false, nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if wait.Interrupted(err) && lastErr != nil {
		return lastErr
	}
	return err
}
```

Change `DetectPodExists` to `retryAPIRead(ctx, ...)` and `Shell` to `retryTransientExec(ctx, ...)`.

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/cluster/manager ./pkg/util -run 'TestRetryAPIRead|TestDetectPodExists_|TestRetryTransientExec_|TestIsTransientExecStreamErr' -count=1`
Expected: PASS.

```bash
git add pkg/cluster/manager/api_read_retry.go pkg/cluster/manager/api_read_retry_test.go pkg/cluster/manager/discovery.go pkg/util/exec_retry.go pkg/util/exec_retry_test.go pkg/util/pod.go
git commit -m "fix: cancel K8s API and exec retry waits promptly"
```

---

### Task 9: Cancellable Single-Packet TUN Read Backoff

**Files:**
- Modify: `pkg/tunnel/device.go:147`
- Modify: `pkg/tunnel/tun_device_tolerate_test.go`

**Interfaces:**
- Consumes: existing `tunReadErrorBackoff` and `maxConsecutiveTunReadErrors`.
- Produces: single-packet and batched TUN reads have equivalent cancellation during their 100ms error delay.

- [ ] **Step 1: Add a cancellation-during-single-read-delay test**

```go
type failingSingleTUN struct {
	net.Conn
	firstRead chan struct{}
}

func (t *failingSingleTUN) Read([]byte) (int, error) {
	select {
	case <-t.firstRead:
	default:
		close(t.firstRead)
	}
	return 0, errors.New("transient TUN read")
}

func TestPumpTunSingle_CancelDuringReadBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tun := &failingSingleTUN{Conn: newMockTUN(), firstRead: make(chan struct{})}
	d := &tunDevice{tun: tun, errChan: make(chan error, 1)}
	done := make(chan struct{})
	go func() {
		d.pumpTunSingle(ctx, "[Test]", func(packet *packet) { packet.release() })
		close(done)
	}()
	<-tun.firstRead
	cancel()
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
		t.Fatal("single-read retry did not respond to cancellation")
	}
	select {
	case err := <-d.errChan:
		t.Fatalf("cancellation reported a fatal TUN error: %v", err)
	default:
	}
}
```

The wrapper embeds the existing `newMockTUN()` connection for non-read methods and drives the actual `pumpTunSingle` loop.

- [ ] **Step 2: Verify cancellation currently takes the full delay**

Run: `go test ./pkg/tunnel -run TestPumpTunSingle_CancelDuringReadBackoff -count=1`
Expected: the test exceeds 50ms while the old `time.Sleep(100ms)` is active.

- [ ] **Step 3: Replace the single-read sleep with a timer**

In `pumpTunSingle`, replace `time.Sleep(tunReadErrorBackoff)` with:

```go
timer := time.NewTimer(tunReadErrorBackoff)
select {
case <-ctx.Done():
	timer.Stop()
	return
case <-timer.C:
}
```

Keep the consecutive-error counter, logging, and ten-error fatal threshold unchanged.

- [ ] **Step 4: Test and commit**

Run: `go test ./pkg/tunnel -run 'TestPumpTun|TestStage4PumpErrorThresholdAndReset' -count=1`
Expected: PASS.

```bash
git add pkg/tunnel/device.go pkg/tunnel/tun_device_tolerate_test.go
git commit -m "fix: cancel single-packet TUN read backoff promptly"
```

---

### Task 10: Full Verification and Context Audit Record

**Files:**
- Modify only if behavior changed relative to existing documentation: `docs/12-session-lifecycle.md`, `docs/33-client-upgrade.md`
- No changes to the approved spec are needed unless implementation discovers a contract conflict.

**Interfaces:**
- Consumes: all preceding tasks.
- Produces: verified build/test results and a concise final context audit, including the two deferred items already listed in the spec.

- [ ] **Step 1: Inspect the complete diff and check unrelated files**

Run:

```bash
git status --short
git diff master --stat
git diff --check
rg -n 'time\.Sleep|<-time\.After' pkg/cp pkg/util pkg/endpoint pkg/nodeagent pkg/network pkg/xds/internal/leases pkg/cluster/manager pkg/tunnel
```

Expected: no whitespace errors. The two pre-existing untracked plan files under `docs/superpowers/plans/` remain uncommitted. Remaining sleeps are limited to intentional short/bounded or out-of-scope paths.

- [ ] **Step 2: Run the required verification loop**

Run in order:

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
```

Expected: all commands exit zero. If the cluster is available, switch to `kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027` and run `make ut`; otherwise report that the real-cluster suite was not run.

- [ ] **Step 3: Verify compatibility and retry invariants**

Run:

```bash
go test ./pkg/endpoint -run 'TestForwarder_DialContext_RetryOnError|TestTunnelConfigDialDoesNotRetryInternally' -count=1
go test ./pkg/tunnel -run 'Test.*Write|Test.*Route' -count=1
go test ./pkg/cp -run TestCopyPipeline_ -count=1
go test ./pkg/util/httputil -count=1
```

Expected: public forwarder retry remains, tunnel callback is single-attempt, no partial-frame replay regressions, and normal copy EOF is not retried.

- [ ] **Step 4: Report the final context assessment**

State these conclusions explicitly:

- Long-lived `SessionLifecycle` detachment is correct.
- Bounded cleanup remains detached and must retain its timeout.
- Ordinary download/exec/Docker/retry waits now honor their caller.
- The local netstack dial's `Background()` and unbounded node-agent iptables cleanup remain documented follow-ups; they were not silently changed.
- List actual verification commands and results, including any skipped real-cluster or real-TUN suites.
