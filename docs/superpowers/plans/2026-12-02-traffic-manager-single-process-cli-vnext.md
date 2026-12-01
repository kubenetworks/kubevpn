# Traffic Manager 单进程化与大版本 CLI 重构 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 将 traffic-manager 合并为一个容器和一个 Go 进程，并在同一大版本中完成隐藏命令、CLI 参数、帮助文本、stream 取消和退出错误语义重构。

**Architecture:** 新 `server` 通过 `trafficmanager.Run` 在同一个 errgroup 中运行 VPN、xDS/DHCP 和 DNS；原通用监听器命令迁到 `tunnel`。9002 上现有 gRPC health service 聚合成三组件 readiness，Deployment/Helm 使用原生 gRPC probes。CLI 使用统一的有界显式 Cancel stream helper，保留 daemon 只有收到 `rpc.Cancel` 才销毁会话的协议不变量。

**Tech Stack:** Go 1.26、Cobra、errgroup、gRPC health、miekg/dns、Kubernetes client-go/fake clientset、Helm、go test。

## Global Constraints

- 已批准 spec：`docs/superpowers/specs/2026-12-01-traffic-manager-single-process-cli-vnext-design.md`；每个任务开始前阅读该 spec 与相关 `docs/`。
- 用户明确要求使用 **worktree + subagent**。执行 Task 1 前调用 `superpowers:using-git-worktrees` 创建 integration worktree；每个任务由新的 subagent 在独立 worktree/branch 完成，经过 spec 符合性与代码质量两阶段 review 后再 cherry-pick 到 integration branch。
- 任务默认按编号串行合入，因为多个任务修改 `root.go`、命令 helper 和资源生成。不得让多个 agent 并发修改 integration worktree。
- 每个任务都是独立可构建、可测试、可提交的交付物；不得留下只有后续任务才能编译的中间状态。
- 测试先写并确认按预期失败，再写最小实现；每个任务结束运行 `go build ./...` 和受影响 package 的 `go test`。
- 非 `integration` 测试不得连接真实集群或使用 ambient kubeconfig；需要真实集群的测试使用 `//go:build integration`。
- 错误文本小写、无尾随标点，使用 `%w`；日志使用 `plog` alias；使用 `k8s.io/utils/ptr`，不引入 `pointer`。
- 不修改 `pkg/daemon/rpc/*.pb.go` 或其他生成文件。
- 大版本不保留旧命令 alias，不承诺新旧镜像混合运行；Service 名称、ClusterIP、端口号和协议保持不变。
- 最终最低 Kubernetes 版本为 **1.24+**；manager 初始 request/limit 为 **500m/512Mi、2 CPU/2Gi**；关闭上限 **25s**，CLI 显式取消/清理上限 **30s**。
- 正常 stream EOF 不得取消后台 VPN 会话；只有显式 `rpc.Cancel` 才触发 daemon 的 `ListenCancel`。
- 每个 commit 只包含本任务文件。仓库已有的两个无关未跟踪 plan 文件不得 `git add`。
- 每个 commit message 末尾包含 `Co-Authored-By: Kimi <noreply@anthropic.com>`。

## File Map

- `cmd/kubevpn/cmds/{server,tunnel,helm_init,ssh_start}.go`：最终进程入口。
- `cmd/kubevpn/cmds/{progress,stream}.go`：统一进度渲染、显式 Cancel 和清理 context。
- `pkg/trafficmanager/{run,health,supervise}.go`：三组件预检、聚合 health、errgroup 生命周期。
- `pkg/dns/forward_server.go`：预绑定 PacketConn、可取消 Serve、组件 logger。
- `pkg/xds/{xds,server,watcher}.go`：可注入 client/watch 的运行时和 health registration。
- `pkg/cluster/manager/resources.go`、`charts/kubevpn/templates/deployment.yaml`：单容器、资源与 probes。
- `pkg/process_command_contract_test.go`：最终隐藏命令面。
- `pkg/trafficmanager/*_test.go`、`pkg/dns/*_test.go`、`pkg/xds/*_test.go`、`cmd/kubevpn/cmds/*_test.go`：真实组件与 stream 集成测试。

---

### Task 1: 删除旧 per-pod agent 死命令

**Files:**
- Create: `pkg/process_command_contract_test.go`
- Delete: `cmd/kubevpn/cmds/agent.go`
- Delete: `pkg/agent/`
- Modify: `cmd/kubevpn/cmds/root.go:71-73`

**Interfaces:**
- Consumes: 当前 root command 注册表。
- Produces: `rootCommandNames(t *testing.T) map[string]bool`，后续任务复用该 test helper；最终不再注册 `agent`、`agent-envoy-config`。

- [ ] **Step 1: 写失败的命令面测试**

```go
package pkg_test

import (
	"testing"

	"github.com/wencaiwulue/kubevpn/cmd/kubevpn/cmds"
)

func rootCommandNames(t *testing.T) map[string]bool {
	t.Helper()
	root := cmds.NewKubeVPNCommand()
	names := make(map[string]bool)
	for _, cmd := range root.Commands() {
		names[cmd.Name()] = true
	}
	return names
}

func TestLegacyAgentCommandsRemoved(t *testing.T) {
	names := rootCommandNames(t)
	for _, name := range []string{"agent", "agent-envoy-config"} {
		if names[name] {
			t.Errorf("legacy command %q is still registered", name)
		}
	}
}
```

- [ ] **Step 2: 确认测试先失败**

Run: `go test ./pkg -run TestLegacyAgentCommandsRemoved -v`
Expected: FAIL，两个旧命令仍注册。

- [ ] **Step 3: 删除实现与注册**

```bash
git rm cmd/kubevpn/cmds/agent.go
git rm -r pkg/agent
```

从 `root.go` 的隐藏命令组删除：

```go
CmdAgent(factory),
CmdAgentEnvoyConfig(factory),
```

保留 `inject.RenderEnvoyBootstrap`，因为 `RenderEnvoyBootstrapWithAdmin` 和 node-agent supervisor 仍使用它。

- [ ] **Step 4: 验证没有生产引用并运行测试**

```bash
rg -n 'CmdAgent|agent-envoy-config|kubevpn/v2/pkg/agent' cmd pkg --glob '*.go'
go test ./pkg ./pkg/inject ./pkg/nodeagent -run 'TestLegacyAgentCommandsRemoved|TestGenNodeAgentDaemonSet|TestBuildTunnelCommand' -v
go build ./...
```

Expected: `rg` 无命中；测试和 build PASS。

- [ ] **Step 5: 提交**

```bash
git add cmd/kubevpn/cmds/root.go cmd/kubevpn/cmds/agent.go pkg/agent pkg/process_command_contract_test.go
git commit -m "refactor: remove legacy per-pod agent commands" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 2: 重命名 Helm 初始化与 SSH 启动命令

**Files:**
- Rename: `cmd/kubevpn/cmds/once.go` → `cmd/kubevpn/cmds/helm_init.go`
- Rename: `cmd/kubevpn/cmds/sshdaemon.go` → `cmd/kubevpn/cmds/ssh_start.go`
- Modify: `cmd/kubevpn/cmds/root.go`
- Modify: `charts/kubevpn/templates/job.yaml:34-38`
- Modify: `pkg/daemon/handler/tunnel.go:47`
- Test: `pkg/process_command_contract_test.go`

**Interfaces:**
- Produces: `CmdHelmInit(cmdutil.Factory) *cobra.Command` (`helm-init`) 和 `CmdSSHStart(cmdutil.Factory) *cobra.Command` (`ssh-start`)；旧名称不注册。

- [ ] **Step 1: 添加失败测试**

```go
func TestInternalLifecycleCommandNames(t *testing.T) {
	names := rootCommandNames(t)
	for _, name := range []string{"helm-init", "ssh-start"} {
		if !names[name] {
			t.Errorf("command %q is not registered", name)
		}
	}
	for _, name := range []string{"once", "ssh-daemon"} {
		if names[name] {
			t.Errorf("old command %q is still registered", name)
		}
	}
}
```

- [ ] **Step 2: 确认失败**

Run: `go test ./pkg -run TestInternalLifecycleCommandNames -v`
Expected: FAIL，新名称不存在。

- [ ] **Step 3: 使用 git mv 并修改命令与调用点**

```bash
git mv cmd/kubevpn/cmds/once.go cmd/kubevpn/cmds/helm_init.go
git mv cmd/kubevpn/cmds/sshdaemon.go cmd/kubevpn/cmds/ssh_start.go
```

分别重命名函数并设置：

```go
func CmdHelmInit(factory cmdutil.Factory) *cobra.Command
func CmdSSHStart(cmdutil.Factory) *cobra.Command
```

Cobra `Use` 分别为 `helm-init`、`ssh-start`。root 注册改为：

```go
CmdHelmInit(factory),
CmdSSHStart(factory),
```

Helm Job command 改为：

```yaml
command:
  - kubevpn
  - helm-init
  - --image
  - "{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"
```

SSH remote command 改为：

```go
serverIP, stderr, err := pkgssh.RemoteRun(cli, fmt.Sprintf("kubevpn ssh-start --client-ip %s", clientIP.String()), nil)
```

- [ ] **Step 4: 验证**

```bash
go test ./pkg ./pkg/daemon/handler -run 'TestInternalLifecycleCommandNames|TestNonexistent' -v
go test ./pkg/daemon/handler -v
helm template kubevpn charts/kubevpn | rg -A3 'command:'
go build ./...
```

Expected: 测试 PASS；Helm 输出包含 `helm-init`，不包含 `- once`。

- [ ] **Step 5: 提交**

```bash
git add cmd/kubevpn/cmds/helm_init.go cmd/kubevpn/cmds/ssh_start.go cmd/kubevpn/cmds/root.go charts/kubevpn/templates/job.yaml pkg/daemon/handler/tunnel.go pkg/process_command_contract_test.go
git commit -m "refactor: clarify internal lifecycle command names" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 3: 引入 tunnel 并切换 node-agent，暂保留旧 server 行为

**Files:**
- Rename: `cmd/kubevpn/cmds/server.go` → `cmd/kubevpn/cmds/tunnel.go`
- Create: `cmd/kubevpn/cmds/server.go`
- Modify: `cmd/kubevpn/cmds/root.go`
- Modify: `pkg/nodeagent/runtime.go:180-185`
- Test: `pkg/nodeagent/runtime_test.go:20-35`
- Test: `pkg/process_command_contract_test.go`

**Interfaces:**
- Produces: `CmdTunnel(cmdutil.Factory) *cobra.Command`，保留 `-l`、`--debug` 和 endpoint/handler 行为；临时 `CmdServer` 仅包装旧行为，Task 8 才替换它。

- [ ] **Step 1: 修改 node-agent 测试形成失败断言**

```go
func TestBuildTunnelCommand_UsesTunnelSubcommand(t *testing.T) {
	cmd := buildTunnelCommand(context.Background(), "kubevpn", "kubevpn-traffic-manager.kubevpn", "node-a")
	if len(cmd.Args) < 2 || cmd.Args[1] != "tunnel" {
		t.Fatalf("node-agent must invoke tunnel, got %v", cmd.Args)
	}
}
```

在命令面测试增加：

```go
func TestTunnelCommandRegistered(t *testing.T) {
	if !rootCommandNames(t)["tunnel"] {
		t.Fatal("tunnel command is not registered")
	}
}
```

- [ ] **Step 2: 确认失败**

```bash
go test ./pkg/nodeagent -run TestBuildTunnelCommand_UsesTunnelSubcommand -v
go test ./pkg -run TestTunnelCommandRegistered -v
```

Expected: 两项均 FAIL。

- [ ] **Step 3: 保留历史并移动实现**

```bash
git mv cmd/kubevpn/cmds/server.go cmd/kubevpn/cmds/tunnel.go
```

在 `tunnel.go` 将函数改为 `CmdTunnel`，`Use: "tunnel"`，示例改为 `kubevpn tunnel`。新建临时 `server.go`：

```go
package cmds

import (
	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// CmdServer temporarily preserves the pre-vnext behavior until the unified
// traffic-manager runtime is available.
func CmdServer(f cmdutil.Factory) *cobra.Command {
	cmd := CmdTunnel(f)
	cmd.Use = "server"
	return cmd
}
```

root 同时注册 `CmdTunnel(factory)` 与 `CmdServer(factory)`。node-agent 改为：

```go
cmd := exec.CommandContext(ctx, executable, "tunnel", "--debug", "-l", url)
```

- [ ] **Step 4: 验证旧 manager 与新 node-agent 都可构建**

```bash
go test ./pkg/nodeagent ./pkg -run 'TestBuildTunnelCommand|TestTunnelCommandRegistered|TestCLICommandContract' -v
go test ./pkg -run TestCLICommandContract -v
go build ./...
```

Expected: PASS；旧 `server` 仍存在，因此当前三容器 Deployment 在此 commit 仍可运行。

- [ ] **Step 5: 提交**

```bash
git add cmd/kubevpn/cmds/server.go cmd/kubevpn/cmds/tunnel.go cmd/kubevpn/cmds/root.go pkg/nodeagent/runtime.go pkg/nodeagent/runtime_test.go pkg/process_command_contract_test.go
git commit -m "refactor: introduce tunnel command for node agents" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 4: DNS 支持预绑定、取消和组件日志

**Files:**
- Modify: `pkg/dns/forward_server.go`
- Create: `pkg/dns/forward_server_serve_integration_test.go`

**Interfaces:**
- Produces:
  - `Listen(network, address string) (net.PacketConn, error)`
  - `Serve(ctx context.Context, conn net.PacketConn, forwardDNS *miekgdns.ClientConfig, logger *log.Entry) error`
  - 暂时保留 `ListenAndServe` 包装，Task 8 删除旧 DNS 命令后移除。

- [ ] **Step 1: 写真实 DNS 查询与取消测试**

```go
package dns

import (
	"context"
	"net"
	"testing"
	"time"

	miekgdns "github.com/miekg/dns"
)

func TestIntegration_ServeAnswersAndStopsOnCancel(t *testing.T) {
	host, port, _ := startMockUpstream(t, func(w miekgdns.ResponseWriter, r *miekgdns.Msg) {
		m := new(miekgdns.Msg)
		m.SetReply(r)
		rr, _ := miekgdns.NewRR("example.test. 30 IN A 10.0.0.8")
		m.Answer = []miekgdns.RR{rr}
		_ = w.WriteMsg(m)
	})
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil { t.Fatal(err) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, conn, &miekgdns.ClientConfig{Servers: []string{host}, Port: port}, nil)
	}()
	client := &miekgdns.Client{Net: "udp", Timeout: time.Second}
	query := new(miekgdns.Msg)
	query.SetQuestion("example.test.", miekgdns.TypeA)
	response, _, err := client.Exchange(query, conn.LocalAddr().String())
	if err != nil || len(response.Answer) != 1 {
		t.Fatalf("DNS exchange response=%v err=%v", response, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil { t.Fatalf("Serve returned %v", err) }
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not stop after cancellation")
	}
}
```

- [ ] **Step 2: 确认编译失败**

Run: `go test ./pkg/dns -run TestIntegration_ServeAnswersAndStopsOnCancel -v`
Expected: FAIL，`undefined: Serve`。

- [ ] **Step 3: 实现预绑定和可取消 Serve**

在 `forward_server.go` 使用以下完整入口；`server` 增加 `logger *log.Entry`，日志 helper 缺省使用 `log.NewEntry(plog.L)`，不使用 `context.Background()`：

```go
func Listen(network, address string) (net.PacketConn, error) {
	if network == "" { network = "udp" }
	return net.ListenPacket(network, address)
}

func Serve(ctx context.Context, conn net.PacketConn, forwardDNS *miekgdns.ClientConfig, logger *log.Entry) error {
	if conn == nil { return fmt.Errorf("dns packet connection is required") }
	if forwardDNS == nil { return fmt.Errorf("dns upstream config is required") }
	if forwardDNS.Port == "" { forwardDNS.Port = strconv.Itoa(config.PortDNS) }
	if logger == nil { logger = log.NewEntry(plog.L) }
	handler := &server{
		dnsCache: cache.NewLRUExpireCache(dnsCacheCapacity),
		forwardDNS: forwardDNS,
		logger: logger,
	}
	srv := &miekgdns.Server{PacketConn: conn, Handler: handler}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	err := srv.ActivateAndServe()
	_ = srv.Shutdown()
	if ctx.Err() != nil { return nil }
	return err
}

func ListenAndServe(network, address string, forwardDNS *miekgdns.ClientConfig) error {
	conn, err := Listen(network, address)
	if err != nil { return err }
	return Serve(context.Background(), conn, forwardDNS, nil)
}

func (s *server) log() *log.Entry {
	if s.logger != nil { return s.logger }
	return log.NewEntry(plog.L)
}
```

将 cache-hit 日志改为 `s.log().Debugf(...)`。保留其余解析、缓存和 upstream 逻辑。

- [ ] **Step 4: 验证取消、缓存和既有 DNS 测试**

```bash
go test ./pkg/dns -run 'TestIntegration_ServeAnswersAndStopsOnCancel|TestServeDNS' -v
go test ./pkg/dns -v
go build ./...
```

Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add pkg/dns/forward_server.go pkg/dns/forward_server_serve_integration_test.go
git commit -m "feat: make DNS forwarding cancellable" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 5: xDS 增加可注入运行时与 health 回调

**Files:**
- Modify: `pkg/xds/xds.go`
- Modify: `pkg/xds/server.go`
- Modify: `pkg/xds/watcher.go`
- Create: `pkg/xds/runtime_integration_test.go`

**Interfaces:**
- Produces:

```go
type WatchFunc func(context.Context, chan<- NotifyMessage, ...OnDHCPChange) error

type RunOptions struct {
	Factory   cmdutil.Factory
	Clientset kubernetes.Interface
	Namespace string
	Port      uint
	Logger    *log.Entry
	Health    *health.Server
	Ready     func()
	Watch     WatchFunc
}

func Run(ctx context.Context, opts RunOptions) error
func WatchClient(ctx context.Context, clientset kubernetes.Interface, namespace string, notifyCh chan<- NotifyMessage, callbacks ...OnDHCPChange) error
```

现有 `Main` 暂时保留为 factory wrapper。

- [ ] **Step 1: 写 fake clientset + 真 gRPC 健康/DHCP 测试**

```go
func TestIntegration_RunServesAggregateHealthAndDHCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil { t.Fatal(err) }
	port := uint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil { t.Fatal(err) }
	clientset := fake.NewSimpleClientset(trafficManagerObjects()...)
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, RunOptions{
			Clientset: clientset, Namespace: "kubevpn", Port: port,
			Health: healthServer, Ready: func() {
				healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
			},
		})
	}()
	conn, err := grpc.DialContext(ctx, fmt.Sprintf("127.0.0.1:%d", port),
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil { t.Fatal(err) }
	defer conn.Close()
	healthResponse, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil || healthResponse.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health response=%v err=%v", healthResponse, err)
	}
	ip, err := rpc.NewTunConfigServiceClient(conn).GetTunIP(ctx, &rpc.TunIPRequest{OwnerID: "runtime", Namespace: "kubevpn"})
	if err != nil || ip.IPv4 == "" { t.Fatalf("DHCP response=%v err=%v", ip, err) }
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
}
```

- [ ] **Step 2: 确认失败**

Run: `go test ./pkg/xds -run TestIntegration_RunServesAggregateHealthAndDHCP -v`
Expected: FAIL，`Run`/`WatchClient` 未定义。

- [ ] **Step 3: 抽取 WatchClient 和 RunOptions**

将现有 informer 主体移到 `WatchClient`，参数直接接收 `kubernetes.Interface` 和 namespace；现有 `Watch(factory...)` 继续负责 factory→client 转换后委托给它。

将当前 `Main` 的初始化、TunConfigServer、watcher、processor 主体移入 `Run`。默认值必须是：

```go
if opts.Logger == nil { opts.Logger = plog.G(ctx) }
if opts.Clientset == nil { return fmt.Errorf("xds clientset is required") }
if opts.Namespace == "" { return fmt.Errorf("xds namespace is required") }
if opts.Watch == nil {
	opts.Watch = func(ctx context.Context, ch chan<- NotifyMessage, callbacks ...OnDHCPChange) error {
		return WatchClient(ctx, opts.Clientset, opts.Namespace, ch, callbacks...)
	}
}
```

`Main` 负责从 factory 获取 namespace/client，并传入 `Factory`、原 `Watch` closure。`NewTunConfigServer` 在 `opts.Factory != nil` 时收到 factory，否则不收到可变参数 factory。

- [ ] **Step 4: 注入 health server 与 ready callback**

`runServer` 改为：

```go
func runServer(ctx context.Context, server serverv3.Server, tunConfig *TunConfigServer,
	port uint, healthServer *health.Server, ready func()) error
```

若 `healthServer == nil`，创建 `health.NewServer()`；注册该实例而不是无条件新建。listener 成功绑定、全部 RPC 注册完成后：

```go
if ready != nil {
	ready()
} else {
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
}
```

保留现有 `grpcServer.Stop()`、listener close 和 worker join 顺序。

- [ ] **Step 5: 验证**

```bash
go test ./pkg/xds -run 'TestIntegration_RunServesAggregateHealthAndDHCP|TestInit_TransientAPIFailure_RecoversAndServes|TestIntegration_BasicAllocOverGRPC' -v
go test ./pkg/xds/...
go build ./...
```

Expected: PASS。

- [ ] **Step 6: 提交**

```bash
git add pkg/xds/xds.go pkg/xds/server.go pkg/xds/watcher.go pkg/xds/runtime_integration_test.go
git commit -m "feat: add injectable xDS runtime health" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 6: 实现聚合 health 与统一 supervisor

**Files:**
- Create: `pkg/trafficmanager/health.go`
- Create: `pkg/trafficmanager/supervise.go`
- Create: `pkg/trafficmanager/supervise_test.go`

**Interfaces:**
- Produces:
  - `type Component string`，值 `vpn`、`xds`、`dns`；
  - `newHealth(*health.Server) *componentHealth`；
  - `(*componentHealth).Ready(Component)`、`NotServing()`、`Server() *health.Server`；
  - `supervise(ctx context.Context, logger *log.Entry, components []componentRunner, health *componentHealth, timeout time.Duration) error`。

- [ ] **Step 1: 写 health 与致命错误传播测试**

```go
func TestSupervise_FirstFailureCancelsAllAndPreservesCause(t *testing.T) {
	sentinel := errors.New("dns exploded")
	healthServer := health.NewServer()
	h := newHealth(healthServer)
	h.Ready(VPN)
	h.Ready(XDS)
	h.Ready(DNS)
	stopped := make(chan struct{})
	err := supervise(context.Background(), log.NewEntry(plog.L), []componentRunner{
		{name: VPN, run: func(ctx context.Context) error { <-ctx.Done(); close(stopped); return ctx.Err() }},
		{name: DNS, run: func(ctx context.Context) error { return sentinel }},
		{name: XDS, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
	}, h, time.Second)
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "dns server") {
		t.Fatalf("supervise error = %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("sibling component was not canceled")
	}
	status, err := healthServer.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || status.Status != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("health = %v, %v", status, err)
	}
}
```

```go
func TestHealthRequiresEveryComponent(t *testing.T) {
	server := health.NewServer()
	h := newHealth(server)
	h.Ready(VPN)
	h.Ready(XDS)
	status, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || status.Status != healthpb.HealthCheckResponse_NOT_SERVING { t.Fatalf("early health = %v, %v", status, err) }
	h.Ready(DNS)
	status, err = server.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if err != nil || status.Status != healthpb.HealthCheckResponse_SERVING { t.Fatalf("ready health = %v, %v", status, err) }
}

func TestSuperviseParentCancellationIsNormal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := supervise(ctx, log.NewEntry(plog.L), []componentRunner{
		{name: VPN, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		{name: XDS, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
		{name: DNS, run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
	}, newHealth(nil), time.Second)
	if err != nil { t.Fatalf("normal cancellation returned %v", err) }
}

func TestSuperviseTimeoutStartsAtShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- supervise(ctx, log.NewEntry(plog.L), []componentRunner{
			{name: DNS, run: func(context.Context) error { close(started); <-release; return nil }},
		}, newHealth(nil), 40*time.Millisecond)
	}()
	<-started
	time.Sleep(60 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("running component timed out before shutdown: %v", err)
	default:
	}
	cancel()
	err := <-done
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) { t.Fatalf("shutdown timeout = %v", err) }
}
```

- [ ] **Step 2: 确认失败**

Run: `go test ./pkg/trafficmanager -v`
Expected: 编译 FAIL，类型和函数未定义。

- [ ] **Step 3: 实现聚合 health**

```go
type Component string

const (
	VPN Component = "vpn"
	XDS Component = "xds"
	DNS Component = "dns"
)

type componentHealth struct {
	mu     sync.Mutex
	server *health.Server
	ready  map[Component]bool
}

func newHealth(server *health.Server) *componentHealth {
	if server == nil { server = health.NewServer() }
	server.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	return &componentHealth{server: server, ready: make(map[Component]bool)}
}

func (h *componentHealth) Server() *health.Server { return h.server }

func (h *componentHealth) Ready(component Component) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready[component] = true
	if h.ready[VPN] && h.ready[XDS] && h.ready[DNS] {
		h.server.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	}
}

func (h *componentHealth) NotServing() {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.ready)
	h.server.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
}
```

- [ ] **Step 4: 实现 errgroup supervisor 和 25 秒上限**

```go
type componentRunner struct {
	name Component
	run  func(context.Context) error
}

func supervise(ctx context.Context, logger *log.Entry, components []componentRunner, h *componentHealth, timeout time.Duration) error {
	g, groupCtx := errgroup.WithContext(ctx)
	stopping := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			h.NotServing()
			close(stopping)
		})
	}
	stopAfterFunc := context.AfterFunc(ctx, stop)
	defer stopAfterFunc()
	for _, component := range components {
		component := component
		g.Go(func() error {
			defer stop()
			err := component.run(groupCtx)
			if groupCtx.Err() != nil && (err == nil || errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) || errors.Is(err, grpc.ErrServerStopped)) {
				return nil
			}
			if err == nil {
				return fmt.Errorf("%s server exited unexpectedly", component.name)
			}
			return fmt.Errorf("%s server: %w", component.name, err)
		})
	}
	done := make(chan error, 1)
	go func() { done <- g.Wait() }()
	select {
	case err := <-done:
		if ctx.Err() != nil { return nil }
		return err
	case <-stopping:
	}
	if timeout <= 0 { timeout = 25 * time.Second }
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if ctx.Err() != nil { return nil }
		return err
	case <-timer.C:
		logger.Errorf("traffic manager shutdown timed out: %v", context.DeadlineExceeded)
		return fmt.Errorf("traffic manager shutdown: %w", context.DeadlineExceeded)
	}
}
```

- [ ] **Step 5: 验证并提交**

```bash
go test ./pkg/trafficmanager -v
go build ./...
git add pkg/trafficmanager/health.go pkg/trafficmanager/supervise.go pkg/trafficmanager/supervise_test.go
git commit -m "feat: supervise traffic manager components" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

Expected: 测试与 build PASS。

---

### Task 7: trafficmanager.Run 启动真实三组件

**Files:**
- Create: `pkg/trafficmanager/run.go`
- Create: `pkg/trafficmanager/run_integration_test.go`

**Interfaces:**
- Consumes: Task 4 DNS `Listen/Serve`、Task 5 `xds.RunOptions`、Task 6 health/supervisor。
- Produces:

```go
type Options struct {
	Factory         cmdutil.Factory
	Clientset       kubernetes.Interface
	Namespace       string
	Logger          *log.Logger
	VPNListeners    []string
	XDSPort         uint
	DNSNetwork      string
	DNSAddress      string
	DNSConfig       *miekgdns.ClientConfig
	ShutdownTimeout time.Duration
}

func Run(ctx context.Context, opts Options) error
```

- [ ] **Step 1: 写真实组件生命周期测试**

测试使用 fake clientset（namespace `kubevpn` 与 manager ConfigMap）、真实 UDP upstream、真实 `tcp://127.0.0.1:<freePort>` VPN listener、真实 DNS PacketConn 和 xDS gRPC。核心阶段必须包含：

```go
func TestIntegration_ManagerServesAllComponents(t *testing.T) {
	opts := newIntegrationOptions(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, opts) }()
	healthConn := dialGRPC(t, opts.XDSPort)
	defer healthConn.Close()
	waitHealthServing(t, healthConn)
	response, err := rpc.NewTunConfigServiceClient(healthConn).GetTunIP(ctx, &rpc.TunIPRequest{OwnerID: "integration", Namespace: "kubevpn"})
	if err != nil || response.IPv4 == "" { t.Fatalf("DHCP response=%v err=%v", response, err) }
	assertDNSAnswer(t, opts.DNSAddress, "example.test.", "10.0.0.8")
	assertTCPConnect(t, opts.VPNListeners[0])
	cancel()
	select {
	case err := <-done:
		if err != nil { t.Fatalf("Run returned %v", err) }
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not stop")
	}
}

func newIntegrationOptions(t *testing.T) Options {
	t.Helper()
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn", UID: "uid-manager"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: "kubevpn"}, Data: map[string]string{config.KeyTunIPPool: "", config.KeyEnvoy: ""}},
	)
	upstream := startDNSUpstream(t)
	return Options{
		Clientset: clientset, Namespace: "kubevpn", Logger: plog.L,
		VPNListeners: []string{fmt.Sprintf("tcp://127.0.0.1:%d", freeTCPPort(t))},
		XDSPort: freeTCPPort(t), DNSNetwork: "udp", DNSAddress: freeUDPAddress(t), DNSConfig: upstream,
		ShutdownTimeout: 2 * time.Second,
	}
}

func freeTCPPort(t *testing.T) uint {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil { t.Fatal(err) }
	port := uint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil { t.Fatal(err) }
	return port
}

func freeUDPAddress(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil { t.Fatal(err) }
	addr := conn.LocalAddr().String()
	if err := conn.Close(); err != nil { t.Fatal(err) }
	return addr
}

func startDNSUpstream(t *testing.T) *miekgdns.ClientConfig {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil { t.Fatal(err) }
	server := &miekgdns.Server{PacketConn: conn, Handler: miekgdns.HandlerFunc(func(w miekgdns.ResponseWriter, r *miekgdns.Msg) {
		m := new(miekgdns.Msg)
		m.SetReply(r)
		rr, _ := miekgdns.NewRR("example.test. 30 IN A 10.0.0.8")
		m.Answer = []miekgdns.RR{rr}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	host, port, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil { t.Fatal(err) }
	return &miekgdns.ClientConfig{Servers: []string{host}, Port: port}
}

func dialGRPC(t *testing.T, port uint) *grpc.ClientConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, fmt.Sprintf("127.0.0.1:%d", port), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil { t.Fatal(err) }
	return conn
}

func waitHealthServing(t *testing.T, conn *grpc.ClientConn) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		response, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{})
		if err == nil && response.Status == healthpb.HealthCheckResponse_SERVING { return }
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("aggregate health did not become SERVING")
}

func assertDNSAnswer(t *testing.T, address, name, wantIP string) {
	t.Helper()
	query := new(miekgdns.Msg)
	query.SetQuestion(name, miekgdns.TypeA)
	response, _, err := (&miekgdns.Client{Net: "udp", Timeout: time.Second}).Exchange(query, address)
	if err != nil || len(response.Answer) != 1 { t.Fatalf("DNS response=%v err=%v", response, err) }
	if response.Answer[0].(*miekgdns.A).A.String() != wantIP { t.Fatalf("unexpected DNS answer: %v", response.Answer[0]) }
}

func assertTCPConnect(t *testing.T, listenerURI string) {
	t.Helper()
	address := strings.TrimPrefix(listenerURI, "tcp://")
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil { t.Fatal(err) }
	_ = conn.Close()
}
```

这些 fixture 全部位于 `run_integration_test.go`，不得依赖 ambient kubeconfig；VPN 使用测试 TCP listener，真实 gtcp/TLS 由 Task 12 集群测试覆盖。

- [ ] **Step 2: 确认失败**

Run: `go test ./pkg/trafficmanager -run TestIntegration_ManagerServesAllComponents -v`
Expected: FAIL，`Run` 未定义。

- [ ] **Step 3: 实现预检和资源回收**

```go
func Run(ctx context.Context, opts Options) error {
	if opts.Logger == nil { opts.Logger = plog.L }
	if len(opts.VPNListeners) == 0 {
		opts.VPNListeners = []string{
			fmt.Sprintf("gtcp://:%d", config.PortTCP),
			fmt.Sprintf("gudp://:%d", config.PortUDP),
		}
	}
	if opts.XDSPort == 0 { opts.XDSPort = config.PortXDS }
	if opts.DNSNetwork == "" { opts.DNSNetwork = "udp" }
	if opts.DNSAddress == "" { opts.DNSAddress = fmt.Sprintf(":%d", config.PortDNS) }
	if opts.DNSConfig == nil { return fmt.Errorf("dns upstream config is required") }
	if opts.Clientset == nil {
		if opts.Factory == nil { return fmt.Errorf("kubernetes factory is required") }
		restConfig, err := opts.Factory.ToRESTConfig()
		if err != nil { return fmt.Errorf("load kubernetes rest config: %w", err) }
		opts.Clientset, err = kubernetes.NewForConfig(restConfig)
		if err != nil { return fmt.Errorf("create kubernetes client: %w", err) }
	}
	if opts.Namespace == "" {
		if opts.Factory == nil { return fmt.Errorf("kubernetes factory is required") }
		namespace, err := util.GetNamespace(opts.Factory)
		if err != nil { return fmt.Errorf("resolve manager namespace: %w", err) }
		opts.Namespace = namespace
	}
	servers, err := endpoint.GenerateServers(opts.VPNListeners, endpoint.NewRouteHub())
	if err != nil { return fmt.Errorf("create vpn listeners: %w", err) }
	dnsConn, err := dns.Listen(opts.DNSNetwork, opts.DNSAddress)
	if err != nil {
		for _, server := range servers { _ = server.Listener.Close() }
		return fmt.Errorf("listen dns: %w", err)
	}
	h := newHealth(nil)
	h.Ready(VPN)
	h.Ready(DNS)
	baseCtx := plog.WithLogger(ctx, opts.Logger)
	return supervise(baseCtx, plog.G(baseCtx), []componentRunner{
		{name: VPN, run: func(runCtx context.Context) error {
			return handler.Run(plog.WithField(runCtx, "component", string(VPN)), servers)
		}},
		{name: XDS, run: func(runCtx context.Context) error {
			xdsCtx := plog.WithField(runCtx, "component", string(XDS))
			return xds.Run(xdsCtx, xds.RunOptions{
				Factory: opts.Factory, Clientset: opts.Clientset, Namespace: opts.Namespace,
				Port: opts.XDSPort, Logger: plog.G(xdsCtx), Health: h.Server(),
				Ready: func() { h.Ready(XDS) },
			})
		}},
		{name: DNS, run: func(runCtx context.Context) error {
			return dns.Serve(runCtx, dnsConn, opts.DNSConfig,
				plog.G(plog.WithField(runCtx, "component", string(DNS))))
		}},
	}, h, opts.ShutdownTimeout)
}
```

- [ ] **Step 4: 验证真实组件和 supervisor**

```bash
go test ./pkg/trafficmanager -v
go test ./pkg/dns ./pkg/xds/...
go build ./...
```

Expected: health 在 xDS 初始化后才 SERVING；DHCP、DNS、VPN 均成功；cancel 后全部关闭。

- [ ] **Step 5: 提交**

```bash
git add pkg/trafficmanager/run.go pkg/trafficmanager/run_integration_test.go
git commit -m "feat: run traffic manager in one process" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

---

### Task 8: 新 server 成为统一入口并删除 xds/dns 命令

**Files:**
- Rewrite: `cmd/kubevpn/cmds/server.go`
- Delete: `cmd/kubevpn/cmds/xds.go`
- Delete: `cmd/kubevpn/cmds/dns.go`
- Modify: `cmd/kubevpn/cmds/root.go`
- Modify: `pkg/xds/xds.go`（删除无调用者的旧 `Main` wrapper）
- Modify: `pkg/dns/forward_server.go`（删除无调用者的旧 `ListenAndServe` wrapper）
- Test: `pkg/process_command_contract_test.go`

**Interfaces:**
- Consumes: `trafficmanager.Run`；临时旧 `CmdServer` wrapper 被替换。
- Produces: `kubevpn server --debug`；`xds`、`dns` 命令消失。

- [ ] **Step 1: 添加失败命令面测试**

```go
func TestUnifiedServerCommandSurface(t *testing.T) {
	names := rootCommandNames(t)
	if !names["server"] || !names["tunnel"] {
		t.Fatalf("server/tunnel must both be registered: %v", names)
	}
	for _, name := range []string{"xds", "dns"} {
		if names[name] { t.Errorf("standalone command %q is still registered", name) }
	}
}
```

- [ ] **Step 2: 确认失败**

Run: `go test ./pkg -run TestUnifiedServerCommandSurface -v`
Expected: FAIL，独立命令仍注册。

- [ ] **Step 3: 实现新 CmdServer**

实现签名为 `func CmdServer(f cmdutil.Factory) *cobra.Command`。保留原 server 的 gVisor emitter、automaxprocs、logger 初始化和单个 pprof。`RunE` 核心为：

```go
RunE: func(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	logger := plog.InitLoggerForServer()
	logger.SetLevel(util.If(config.Debug, log.DebugLevel, log.InfoLevel))
	conf, err := miekgdns.ClientConfigFromFile(resolvconf.Path())
	if err != nil { return fmt.Errorf("read dns upstream config: %w", err) }
	return trafficmanager.Run(plog.WithLogger(ctx, logger), trafficmanager.Options{
		Factory: f, Logger: logger, DNSConfig: conf,
	})
},
```

命令设置 `Use: "server"`、`Hidden: true`、`Args: cobra.NoArgs`，只保留 `--debug`，不注册 `-l`。gVisor/pprof/automaxprocs 的 `PreRun` 只执行一次。

- [ ] **Step 4: 删除旧入口和无调用者 wrapper**

```bash
git rm cmd/kubevpn/cmds/xds.go cmd/kubevpn/cmds/dns.go
```

从 root 删除 `CmdXDS(factory)`、`CmdDNS(factory)`；从 `pkg/xds/xds.go` 删除已无调用者的 `Main`，保留 `Run`；从 DNS 删除已无调用者的 `ListenAndServe`，保留生产使用的 `Listen/Serve`。

- [ ] **Step 5: 验证并提交**

```bash
go test ./pkg ./pkg/trafficmanager ./pkg/xds/... ./pkg/dns -v
go build ./...
git add cmd/kubevpn/cmds/server.go cmd/kubevpn/cmds/xds.go cmd/kubevpn/cmds/dns.go cmd/kubevpn/cmds/root.go pkg/xds/xds.go pkg/dns/forward_server.go pkg/process_command_contract_test.go
git commit -m "feat: make server the unified manager entrypoint" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

Expected: PASS；`kubevpn server --help` 不包含 `-l`，`tunnel --help` 保留 `-l`。

---

### Task 9: 合并 Deployment/Helm 容器、资源与 probes

**Files:**
- Modify: `pkg/config/config.go`
- Modify: `pkg/config/config_test.go`
- Modify: `pkg/cluster/manager/resources.go`
- Modify: `pkg/cluster/manager/{manager_test,resources_test,creation_test,upgrade_integration_test}.go`
- Modify: `pkg/handler/mode_sync_test.go`
- Modify: `charts/kubevpn/templates/deployment.yaml`
- Modify: `charts/kubevpn/values.yaml`

**Interfaces:**
- Produces: `config.ContainerTrafficManager = "manager"`；`grpcProbes(port int32)`；一个 manager 容器；Service 继续使用现有端口名常量，容器端口名使用 `tunnel-tcp`、`tunnel-gudp`、`xds`、`dns`。

- [ ] **Step 1: 将 Deployment 测试改为单容器/gRPC probe**

核心断言：

```go
containers := deploy.Spec.Template.Spec.Containers
if len(containers) != 1 { t.Fatalf("expected 1 manager container, got %d", len(containers)) }
manager := containers[0]
if manager.Name != "manager" || !slices.Contains(manager.Args, "server") { t.Fatalf("unexpected manager: %+v", manager) }
if len(manager.Ports) != 4 { t.Fatalf("expected four ports, got %d", len(manager.Ports)) }
for name, probe := range map[string]*v1.Probe{"liveness": manager.LivenessProbe, "readiness": manager.ReadinessProbe, "startup": manager.StartupProbe} {
	if probe == nil || probe.GRPC == nil || probe.GRPC.Port != 9002 || probe.TCPSocket != nil {
		t.Fatalf("%s probe must use aggregate gRPC 9002: %+v", name, probe)
	}
}
if manager.Resources.Requests.Cpu().String() != "500m" || manager.Resources.Requests.Memory().String() != "512Mi" {
	t.Fatalf("unexpected requests: %v", manager.Resources.Requests)
}
```

在 upgrade integration fixture 中显式构造旧拓扑，再执行现有 Upgrade：

```go
dep.Spec.Template.Spec.Containers = []v1.Container{
	{Name: "vpn", Image: "old-image"},
	{Name: "xds", Image: "old-image"},
	{Name: "dns", Image: "old-image"},
}
```

Upgrade 后加入：

```go
if !failRollout && (len(result.Spec.Template.Spec.Containers) != 1 || result.Spec.Template.Spec.Containers[0].Name != "manager") {
	t.Fatalf("legacy topology did not collapse: %+v", result.Spec.Template.Spec.Containers)
}
if !failRollout && (len(currentSvc.Spec.Ports) != 4 || currentSvc.ResourceVersion != "9") {
	t.Fatalf("service changed during topology upgrade: %+v", currentSvc)
}
```

- [ ] **Step 2: 确认失败**

```bash
go test ./pkg/cluster/manager -run 'TestGenDeploySpec|TestManagerUpgrade' -v
```

Expected: FAIL，当前仍是三容器 TCP probes。

- [ ] **Step 3: 重写 genDeploySpec 容器部分**

在 `pkg/config/config.go` 添加 `ContainerTrafficManager = "manager"`，删除已无生产用途的 `ContainerSidecarXDS`/`ContainerSidecarDNS`，保留用于遗留 sidecar 检测的 `ContainerSidecarVPN`/`ContainerSidecarEnvoy`；同步更新 config 与 handler 测试。保留现有 Deployment metadata、selector、Recreate、ServiceAccount、imagePullSecrets。只生成一个容器：

```go
{
	Name: config.ContainerTrafficManager,
	Image: image,
	Command: []string{"kubevpn"},
	Args: []string{"server", "--debug"},
	EnvFrom: []v1.EnvFromSource{{SecretRef: &v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: config.ConfigMapPodTrafficManager}}}},
	Ports: []v1.ContainerPort{
		{Name: "tunnel-tcp", ContainerPort: config.PortTCP, Protocol: v1.ProtocolTCP},
		{Name: "tunnel-gudp", ContainerPort: config.PortUDP, Protocol: v1.ProtocolTCP},
		{Name: "xds", ContainerPort: config.PortXDS, Protocol: v1.ProtocolTCP},
		{Name: "dns", ContainerPort: config.PortDNS, Protocol: v1.ProtocolUDP},
	},
	Resources: resourcesLarge,
	ImagePullPolicy: v1.PullIfNotPresent,
	SecurityContext: &v1.SecurityContext{Capabilities: &v1.Capabilities{Add: []v1.Capability{}}, Privileged: ptr.To(false)},
},
```

新 probe helper：

```go
func grpcProbes(port int32) (*v1.Probe, *v1.Probe, *v1.Probe) {
	handler := v1.ProbeHandler{GRPC: &v1.GRPCAction{Port: port}}
	return &v1.Probe{ProbeHandler: handler, InitialDelaySeconds: 5, PeriodSeconds: 15, FailureThreshold: 3},
		&v1.Probe{ProbeHandler: handler, InitialDelaySeconds: 3, PeriodSeconds: 10, FailureThreshold: 3},
		&v1.Probe{ProbeHandler: handler, InitialDelaySeconds: 1, PeriodSeconds: 2, FailureThreshold: 15}
}
```

三个 probe 都指向 manager；删除 `resourcesSmall` 和 `tcpProbes`。`genService` 不改端口名、端口或 targetPort。

- [ ] **Step 4: 合并 Helm deployment 和 values**

Helm 只保留一个 `manager` 容器，命令 `kubevpn server --debug`，四个端口与 Go 一致；三个 probes 使用：

```yaml
grpc:
  port: 9002
```

保留原 timings、envFrom、TLS、securityContext、`.Values.resources`。删除 xds/dns blocks 与 `values.yaml` 的 `resourcesSmall`。

- [ ] **Step 5: 验证并提交**

```bash
go test ./pkg/cluster/manager -v
go test ./pkg/handler -run 'TestCompile|TestStatusNamespace' -v
helm lint charts/kubevpn
helm template kubevpn charts/kubevpn | rg 'name: (manager|vpn|xds|dns)$|resourcesSmall|grpc:|port: 9002'
go build ./...
git add pkg/config/config.go pkg/config/config_test.go pkg/cluster/manager pkg/handler/mode_sync_test.go charts/kubevpn/templates/deployment.yaml charts/kubevpn/values.yaml
git commit -m "feat: collapse traffic manager into one container" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

Expected: Go tests/build/lint PASS；render 只有 manager，没有独立 vpn/xds/dns 或 resourcesSmall。

---

### Task 10: 统一 CLI 参数、帮助文本与 deprecated API

**Files:**
- Modify: `cmd/kubevpn/cmds/{connect,disconnect,proxy,leave,run,reset,unsync,status,logs,quit,uninstall,upgrade,version,mcp,ssh,proxy_out,helm_init,ssh_start,daemon,syncthing,server,tunnel}.go`
- Modify: `cmd/kubevpn/cmds/options.go`
- Modify: `cmd/kubevpn/cmds/nodeagent.go`
- Test: `pkg/cli_command_contract_test.go`
- Test: `pkg/process_command_contract_test.go`

**Interfaces:**
- Produces: `disconnect [CONNECTION_ID]` 的 ID/`--all` 互斥校验；`unsync` 至少一个 workload；无位置参数命令使用 `cobra.NoArgs`。

- [ ] **Step 1: 写参数校验测试**

```go
func TestDisconnectArgumentContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		all bool
		wantError bool
	}{
		{name: "id", args: []string{"abc"}, wantError: false},
		{name: "all", all: true, wantError: false},
		{name: "missing", wantError: true},
		{name: "both", args: []string{"abc"}, all: true, wantError: true},
		{name: "too many", args: []string{"a", "b"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := cmds.CmdDisconnect(nil)
			if err := cmd.Flags().Set("all", strconv.FormatBool(tc.all)); err != nil { t.Fatal(err) }
			err := cmd.Args(cmd, tc.args)
			if (err != nil) != tc.wantError { t.Fatalf("Args error=%v wantError=%v", err, tc.wantError) }
		})
	}
}
```

```go
func TestUnsyncArgumentContract(t *testing.T) {
	cmd := cmds.CmdUnsync(nil)
	if err := cmd.Args(cmd, nil); err == nil { t.Fatal("empty workloads must fail") }
	if err := cmd.Args(cmd, []string{"deployment/authors"}); err != nil { t.Fatalf("valid workload: %v", err) }
}

func TestNoPositionalArgumentContract(t *testing.T) {
	var f cmdutil.Factory
	commands := map[string]*cobra.Command{
		"server": cmds.CmdServer(f), "tunnel": cmds.CmdTunnel(f),
		"connect": cmds.CmdConnect(f), "status": cmds.CmdStatus(f),
		"logs": cmds.CmdLogs(f), "quit": cmds.CmdQuit(f),
		"upgrade": cmds.CmdUpgrade(f), "version": cmds.CmdVersion(f),
		"mcp": cmds.CmdMCP(f), "ssh": cmds.CmdSSH(f),
		"proxy-out": cmds.CmdProxyOut(f), "uninstall": cmds.CmdUninstall(f),
		"helm-init": cmds.CmdHelmInit(f), "ssh-start": cmds.CmdSSHStart(f),
		"daemon": cmds.CmdDaemon(f), "syncthing": cmds.CmdSyncthing(f),
		"options": cmds.CmdOptions(f), "node-agent": cmds.CmdNodeAgent(),
	}
	for name, cmd := range commands {
		if cmd.Args == nil { t.Errorf("%s has no Args validator", name); continue }
		if err := cmd.Args(cmd, []string{"unexpected"}); err == nil {
			t.Errorf("%s accepted an unexpected positional argument", name)
		}
	}
}
```

- [ ] **Step 2: 确认失败**

```bash
go test ./pkg -run 'TestDisconnectArgumentContract|TestUnsyncArgumentContract|TestNoPositionalArgumentContract' -v
```

Expected: FAIL，旧校验允许多个不符合契约的情况。

- [ ] **Step 3: 实现 disconnect 和 unsync 校验**

```go
Args: func(cmd *cobra.Command, args []string) error {
	if err := cobra.MaximumNArgs(1)(cmd, args); err != nil { return err }
	all, err := cmd.Flags().GetBool("all")
	if err != nil { return err }
	if (len(args) == 1) == all {
		return fmt.Errorf("specify exactly one connection ID or --all")
	}
	return nil
},
```

`disconnect` 的 `Use` 改为 `disconnect [CONNECTION_ID]`，将 `k8s.io/utils/pointer` 替换为 `k8s.io/utils/ptr`，`All: ptr.To(all)`。`unsync` 使用：

```go
Use: "unsync TYPE/NAME...",
Args: cobra.MatchAll(cobra.OnlyValidArgs, cobra.MinimumNArgs(1)),
ValidArgsFunction: utilcomp.ResourceTypeAndNameCompletionFunc(f),
```

为 Step 1 列出的无位置参数命令设置 `Args: cobra.NoArgs`。

- [ ] **Step 4: 修正帮助文本**

`leave` Long 必须表达“remove only the current connection OwnerID rules; never modify workload PodTemplates or containers”；`reset` 必须表达“remove all owners' rules for selected workloads; never modify workloads”；`run --no-proxy` flag 文案改为：

```go
"Do not publish node-agent traffic forwarding for this workload; only run the local container"
```

`connect/proxy --foreground` 统一为：

```go
"Run in the foreground and clean up the connection or proxy on exit"
```

同时修正触及文件中的 `connecetion`、`cluter`、`depooyment` 等拼写，保持错误文本小写无尾随标点。

- [ ] **Step 5: 验证并提交**

```bash
go test ./pkg -run 'Test.*ArgumentContract|TestUnifiedServerCommandSurface' -v
go test ./cmd/kubevpn/cmds -v
go build ./...
git add cmd/kubevpn/cmds pkg/cli_command_contract_test.go pkg/process_command_contract_test.go
git commit -m "refactor: tighten CLI argument and help contracts" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

Expected: PASS。

---

### Task 11: 统一 streaming RPC 显式取消、清理和 quit 错误

**Files:**
- Create: `cmd/kubevpn/cmds/stream.go`
- Create: `cmd/kubevpn/cmds/stream_integration_test.go`
- Modify: `cmd/kubevpn/cmds/progress.go`
- Modify: `cmd/kubevpn/cmds/{connect,proxy,sync,leave,unsync,reset,uninstall,disconnect,quit,version}.go`
- Modify: `cmd/kubevpn/cmds/progress_test.go`

**Interfaces:**
- Produces:

```go
var streamCancelTimeout = 30 * time.Second

func detachedCleanupContext(ctx context.Context) (context.Context, context.CancelFunc)

func runRPCStream[Req, Resp any](
	ctx context.Context,
	open func(context.Context) (grpc.ClientStream, error),
	req *Req,
	out io.Writer,
) (string, error)

func printProgressStream[T any](ctx context.Context, stream grpc.ClientStream, out io.Writer, forceCancel context.CancelFunc) (string, error)
```

- [ ] **Step 1: 建立真实 gRPC stream 测试 fixture**

使用以下完整 fixture 创建 bufconn 上的真实双向 gRPC stream：

```go
type streamTestService interface { Exchange(grpc.ServerStream) error }
type streamTestServiceFunc func(grpc.ServerStream) error
func (f streamTestServiceFunc) Exchange(stream grpc.ServerStream) error { return f(stream) }

type streamTestMode int
const (
	ackCancel streamTestMode = iota
	remoteCancel
	hangAfterCancel
	normalEOF
)

func startStreamTestServer(t *testing.T, mode streamTestMode) (func(context.Context) (grpc.ClientStream, error), <-chan struct{}) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	cancelSeen := make(chan struct{}, 1)
	clientDesc := &grpc.StreamDesc{StreamName: "Exchange", ServerStreams: true, ClientStreams: true}
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.Stream",
		HandlerType: (*streamTestService)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName: "Exchange", ServerStreams: true, ClientStreams: true,
			Handler: func(srv any, stream grpc.ServerStream) error {
				return srv.(streamTestService).Exchange(stream)
			},
		}},
	}, streamTestServiceFunc(func(stream grpc.ServerStream) error {
		var request rpc.ConnectRequest
		if err := stream.RecvMsg(&request); err != nil { return err }
		switch mode {
		case remoteCancel:
			return status.Error(codes.Canceled, "remote canceled")
		case normalEOF:
			return nil
		}
		var cancel rpc.Cancel
		if err := stream.RecvMsg(&cancel); err != nil { return err }
		cancelSeen <- struct{}{}
		if mode == hangAfterCancel {
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		return status.Error(codes.Canceled, "local cancel acknowledged")
	}))
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.DialContext(context.Background(), "bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = conn.Close(); server.Stop(); _ = listener.Close() })
	return func(ctx context.Context) (grpc.ClientStream, error) {
		return conn.NewStream(ctx, clientDesc, "/test.Stream/Exchange")
	}, cancelSeen
}
```

- [ ] **Step 2: 写四个失败测试**

```go
func TestRunRPCStream_LocalCancelSendsExplicitMessage(t *testing.T) {
	open, cancelSeen := startStreamTestServer(t, ackCancel)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](ctx, open, &rpc.ConnectRequest{}, io.Discard)
	if err != nil { t.Fatalf("local cancel returned %v", err) }
	select {
	case <-cancelSeen:
	case <-time.After(time.Second):
		t.Fatal("daemon did not receive explicit rpc.Cancel")
	}
}

func TestRunRPCStream_RemoteCanceledIsError(t *testing.T) {
	open, _ := startStreamTestServer(t, remoteCancel)
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](context.Background(), open, &rpc.ConnectRequest{}, io.Discard)
	if status.Code(err) != codes.Canceled { t.Fatalf("remote cancel error = %v", err) }
}

func TestRunRPCStream_CancelTimeoutForcesStreamClosed(t *testing.T) {
	open, _ := startStreamTestServer(t, hangAfterCancel)
	previous := streamCancelTimeout
	streamCancelTimeout = 20 * time.Millisecond
	t.Cleanup(func() { streamCancelTimeout = previous })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](ctx, open, &rpc.ConnectRequest{}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) { t.Fatalf("cancel timeout error = %v", err) }
}

func TestRunRPCStream_NormalEOFDoesNotSendCancel(t *testing.T) {
	open, cancelSeen := startStreamTestServer(t, normalEOF)
	_, err := runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](context.Background(), open, &rpc.ConnectRequest{}, io.Discard)
	if err != nil { t.Fatalf("normal EOF returned %v", err) }
	select {
	case <-cancelSeen:
		t.Fatal("normal EOF unexpectedly sent rpc.Cancel")
	default:
	}
}
```

保留并运行 `pkg/daemon/grpcutil` 的 `TestListenCancel_CancelsOnlyOnExplicitMessage`，证明协议不变量未改变。

- [ ] **Step 3: 确认失败**

```bash
go test ./cmd/kubevpn/cmds -run TestRunRPCStream -v
```

Expected: 编译 FAIL，`runRPCStream` 未定义。

- [ ] **Step 4: 实现 stream context 与有界显式 Cancel**

`runRPCStream` 必须以 `context.WithCancel(context.WithoutCancel(ctx))` 创建 stream，避免 Ctrl-C 在显式 Cancel 之前断开：

```go
func detachedCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

func runRPCStream[Req, Resp any](ctx context.Context, open func(context.Context) (grpc.ClientStream, error), req *Req, out io.Writer) (string, error) {
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stream, err := open(streamCtx)
	if err != nil { return "", err }
	if err := stream.SendMsg(req); err != nil { return "", fmt.Errorf("send daemon request: %w", err) }
	return printProgressStream[Resp](ctx, stream, out, cancel)
}
```

`printProgressStream` 保留现有 renderer、ConnectionID 捕获和 EOF 行为，并增加取消 watcher：

```go
done := make(chan struct{})
defer close(done)
var cancelErr error
var cancelMu sync.Mutex
setCancelErr := func(err error) { cancelMu.Lock(); cancelErr = err; cancelMu.Unlock() }
getCancelErr := func() error { cancelMu.Lock(); defer cancelMu.Unlock(); return cancelErr }
go func() {
	select {
	case <-ctx.Done():
		timer := time.NewTimer(streamCancelTimeout)
		defer timer.Stop()
		sent := make(chan error, 1)
		go func() { sent <- stream.SendMsg(&rpc.Cancel{}) }()
		select {
		case err := <-sent:
			if err != nil {
				setCancelErr(fmt.Errorf("send daemon cancel: %w", err))
				forceCancel()
				return
			}
		case <-timer.C:
			setCancelErr(fmt.Errorf("cancel daemon stream: %w", context.DeadlineExceeded))
			forceCancel()
			return
		case <-done:
			return
		}
		select {
		case <-timer.C:
			setCancelErr(fmt.Errorf("cancel daemon stream: %w", context.DeadlineExceeded))
			forceCancel()
		case <-done:
		}
	case <-done:
	}
}()
```

在 Recv 循环返回错误时通过 `getCancelErr()` 读取并优先返回取消错误。仅当 `ctx.Err()!=nil && getCancelErr()==nil` 时，才把 `codes.Canceled`/`context.Canceled` 视为本地正常取消；远端主动 Canceled 必须返回错误。`done` 只在函数顶部的单个 `defer close(done)` 关闭，不能在其他返回路径重复关闭。

- [ ] **Step 5: 迁移所有 streaming 命令**

各命令保留现有 request 构造，使用以下精确泛型与 opener：

```go
// connect: cli.Connect
_, err = runRPCStream[rpc.ConnectRequest, rpc.ConnectResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Connect(ctx)
}, req, os.Stdout)

// proxy: cli.Proxy
_, err = runRPCStream[rpc.ProxyRequest, rpc.ConnectResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Proxy(ctx)
}, req, os.Stdout)

// sync: cli.Sync
_, err = runRPCStream[rpc.SyncRequest, rpc.SyncResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Sync(ctx)
}, req, os.Stdout)

// leave: cli.Leave
_, err = runRPCStream[rpc.LeaveRequest, rpc.LeaveResponse](ctx, func(streamCtx context.Context) (grpc.ClientStream, error) {
	return cli.Leave(streamCtx)
}, req, os.Stdout)

// unsync: cli.Unsync
_, err = runRPCStream[rpc.UnsyncRequest, rpc.UnsyncResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Unsync(ctx)
}, req, os.Stdout)

// reset: cli.Reset
_, err = runRPCStream[rpc.ResetRequest, rpc.ResetResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Reset(ctx)
}, req, os.Stdout)

// uninstall: 先 best-effort disconnect，再 cli.Uninstall
_, disconnectErr := runRPCStream[rpc.DisconnectRequest, rpc.DisconnectResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Disconnect(ctx)
}, &rpc.DisconnectRequest{
	KubeconfigBytes: ptr.To(string(bytes)), Namespace: ptr.To(ns),
	SshJump: handler.SshConfigToRPC(sshConf), Level: plog.GetLogLevel(),
}, os.Stdout)
if disconnectErr != nil {
	plog.G(cmd.Context()).Warnf("Failed to disconnect from cluster: %v", disconnectErr)
}
_, err = runRPCStream[rpc.UninstallRequest, rpc.UninstallResponse](cmd.Context(), func(ctx context.Context) (grpc.ClientStream, error) {
	return cli.Uninstall(ctx)
}, req, os.Stdout)

// disconnect: cli.Disconnect
_, err = runRPCStream[rpc.DisconnectRequest, rpc.DisconnectResponse](ctx, func(streamCtx context.Context) (grpc.ClientStream, error) {
	return cli.Disconnect(streamCtx)
}, req, os.Stdout)

// quit: cli.Quit
_, err = runRPCStream[rpc.QuitRequest, rpc.QuitResponse](ctx, func(streamCtx context.Context) (grpc.ClientStream, error) {
	return cli.Quit(streamCtx)
}, &rpc.QuitRequest{Level: plog.GetLogLevel()}, os.Stdout)
```

foreground 的 leave/disconnect 先通过 `detachedCleanupContext` 创建 30 秒清理 context，再调用对应 helper。两个共享函数改为接收 context，并在内部使用上面的 stream helper：

```go
func disconnect(ctx context.Context, cli rpc.DaemonClient, bytes []byte, ns string, sshConf *pkgssh.SshConfig) error
func leave(ctx context.Context, cli rpc.DaemonClient, ns string, args []string) error
```

`connect`/`proxy` 的 foreground 分支在 `<-cmd.Context().Done()` 后分别创建 cleanupCtx 并传入这两个函数。`printConnectGRPCStream` 已无调用者，删除该 wrapper 并把既有测试迁移到 `runRPCStream`。

`version` 的普通 unary RPC 也改为使用命令 context：`getDaemonVersion(cmd.Context())`，函数内部调用 `cli.Version(ctx, &rpc.VersionRequest{})`。

`quit` 自身使用 `detachedCleanupContext`；CmdQuit 始终依次尝试 user 和 sudo：

```go
userErr := quit(cmd.Context(), false)
sudoErr := quit(cmd.Context(), true)
util.CleanExtensionLib()
if err := errors.Join(userErr, sudoErr); err != nil { return err }
printSuccess(os.Stdout, "Exited")
return nil
```

- [ ] **Step 6: 验证并提交**

```bash
go test ./cmd/kubevpn/cmds -run 'TestRunRPCStream|TestPrintProgressStream|TestConnect' -v
go test ./pkg/daemon/grpcutil -run TestListenCancel_CancelsOnlyOnExplicitMessage -v
go test ./cmd/kubevpn/cmds ./pkg/daemon/action -v
go build ./...
git add cmd/kubevpn/cmds
git commit -m "refactor: unify CLI stream cancellation and cleanup" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

Expected: 本地 Cancel 明确送达；远端 Canceled 返回错误；超时强制关闭；普通 EOF 不发送 Cancel；build PASS。

---

### Task 12: 文档、全量验证与真实集群验收

**Files:**
- Modify: `docs/24-traffic-manager-deployment.md`
- Modify: `docs/16-envoy-controlplane.md`
- Modify: `docs/55-node-hosted-agent.md`
- Modify: `docs/15-ssh-architecture.md`
- Modify: `docs/54-traffic-obfuscation.md`
- Modify: `CLAUDE.md`（架构图加入 `pkg/trafficmanager`，记录新 server/tunnel 职责）
- Modify: `charts/kubevpn/README.md`
- Modify: `pkg/handler/nodeboundary_function_integration_test.go`（`//go:build integration`）
- Create: `docs/superpowers/plans/2026-12-02-traffic-manager-resource-results.md`

**Interfaces:**
- Consumes: Tasks 1–11 的完整实现。
- Produces: 与实现一致的现行文档、真实集群生命周期结果和资源测量记录。

- [ ] **Step 1: 更新文档中的当前架构**

`docs/24` 必须写明：一个 `manager` 容器、`kubevpn server --debug`、四个端口、500m/512Mi 与 2/2Gi、聚合 gRPC probes、Kubernetes 1.24+、25 秒关闭。`docs/16` 将启动入口从独立 `xds.Main` 命令更新为 `server → trafficmanager.Run → xds.Run`，保留 `Main` 的历史描述不再作为当前架构。`docs/55` 当前章节写明 node-agent 调用 `kubevpn tunnel`，历史 §14–§21 保留历史语境。`docs/15` 改为 `ssh-start`；`docs/54` 通用本地监听器示例改为 `tunnel`。chart README 删除 `resourcesSmall`，加入单容器和 gRPC probe 要求。

- [ ] **Step 2: 搜索旧引用并只更新现行文档**

```bash
rg -n 'kubevpn (server|xds|dns|agent|once|ssh-daemon)|Cmd(XDS|DNS|Agent)|resourcesSmall|ContainerSidecarXDS|ContainerSidecarDNS' cmd pkg charts docs CLAUDE.md AGENTS.md --glob '*.go' --glob '*.md' --glob '*.yaml'
```

Expected: 生产代码无已删除命令调用；历史 spec 的命中保留并在 review 中说明，不改写历史。

- [ ] **Step 3: 写并运行真实集群生命周期测试**

扩展现有 `TestIntegration_NodeBoundaryFunction`，在 `01-connect/connect` 之后插入 `01-connect/single-process`，并在 `06-manager-restart` 的流量验证后再次调用同一断言：

```go
func assertSingleProcessManager(t *testing.T, u *sshUt) {
	t.Helper()
	managerPods, err := u.clientset.CoreV1().Pods("kubevpn").List(context.Background(), metav1.ListOptions{LabelSelector: "app=kubevpn-traffic-manager"})
	if err != nil || len(managerPods.Items) != 1 { t.Fatalf("manager pods=%d err=%v", len(managerPods.Items), err) }
	containers := managerPods.Items[0].Spec.Containers
	if len(containers) != 1 { t.Fatalf("expected one manager container, got %d", len(containers)) }
	manager := containers[0]
	if manager.Name != "manager" || !slices.Equal(manager.Args, []string{"server", "--debug"}) {
		t.Fatalf("unexpected manager container: %+v", manager)
	}
	for name, probe := range map[string]*corev1.Probe{"startup": manager.StartupProbe, "readiness": manager.ReadinessProbe, "liveness": manager.LivenessProbe} {
		if probe == nil || probe.GRPC == nil || probe.GRPC.Port != 9002 || probe.TCPSocket != nil {
			t.Fatalf("%s probe is not aggregate gRPC: %+v", name, probe)
		}
	}
	agentPods, err := u.clientset.CoreV1().Pods("kubevpn").List(context.Background(), metav1.ListOptions{LabelSelector: "app=kubevpn-nodeagent"})
	if err != nil || len(agentPods.Items) == 0 { t.Fatalf("node-agent pods=%d err=%v", len(agentPods.Items), err) }
	for _, pod := range agentPods.Items {
		if len(pod.Spec.Containers) != 1 || !slices.Equal(pod.Spec.Containers[0].Command, []string{"kubevpn", "node-agent"}) {
			t.Fatalf("unexpected node-agent container topology in %s: %+v", pod.Name, pod.Spec.Containers)
		}
		logs, err := exec.Command("kubectl", "-n", "kubevpn", "logs", pod.Name, "-c", "agent", "--tail=200").CombinedOutput()
		if err != nil || !strings.Contains(string(logs), "tunnel to") {
			t.Fatalf("node-agent tunnel is not running in %s: %v: %s", pod.Name, err, logs)
		}
	}
}
```

现有测试已经覆盖 connect、DHCP、TCP/UDP、DNS、Deployment/Service mesh、leave/re-proxy、manager 删除恢复和 quit；新增断言复用这些阶段，不另写只读资源形状的伪集成测试。切换集群：

```bash
kubectl config use-context kubernetes-admin-cf2096c3e67fb41a0b0cfc3de9a72f027 --kubeconfig=/data/.kube/config
```

- [ ] **Step 4: 验证 Helm 全新安装与 helm-init**

在独立 namespace 安装，并禁用共享 ClusterRole，避免影响现有 manager：

```bash
KUBECONFIG=/data/.kube/config helm upgrade --install kubevpn-vnext charts/kubevpn \
  --namespace kubevpn-helm-test --create-namespace \
  --set rbac.proxyClusterRole=false --wait --timeout 5m
kubectl --kubeconfig=/data/.kube/config -n kubevpn-helm-test wait --for=condition=complete job/kubevpn-traffic-manager --timeout=2m
kubectl --kubeconfig=/data/.kube/config -n kubevpn-helm-test get deployment kubevpn-traffic-manager -o jsonpath='{.spec.template.spec.containers[*].name}{"\n"}{.spec.template.spec.containers[*].args}{"\n"}{.spec.template.spec.containers[*].readinessProbe.grpc.port}{"\n"}'
```

Expected: 只输出 `manager`，args 为 `["server","--debug"]`，gRPC port 为 `9002`，Helm Job 完成。验证后运行 `KUBECONFIG=/data/.kube/config helm uninstall kubevpn-vnext --namespace kubevpn-helm-test --wait`，并确认 namespace 内 manager/Job 被清理。

- [ ] **Step 5: 运行完整验证链**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
make ut
helm lint charts/kubevpn
```

Expected: 全部通过。若出现本环境已知的 raw-socket `TestPing` 失败，必须原样记录输出并明确“完整 make ut 未全绿”，不得声称通过。

- [ ] **Step 6: 测量资源并记录结果**

在旧三进程镜像和新单进程镜像上分别测量 idle 与 connect+proxy 稳态：

```bash
kubectl --kubeconfig=/data/.kube/config -n kubevpn top pod -l app=kubevpn-traffic-manager --containers
kubectl --kubeconfig=/data/.kube/config -n kubevpn get pod -l app=kubevpn-traffic-manager -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.containerStatuses[*].restartCount}{"\n"}{end}'
```

`2026-12-02-traffic-manager-resource-results.md` 记录镜像、集群、负载、样本时间、每容器/总 CPU、内存、restartCount。只有记录真实数据后才能声明资源收益；发现 OOM 或异常重启则停止交付并修复。

- [ ] **Step 7: 提交文档与集成测试**

```bash
git add docs/24-traffic-manager-deployment.md docs/16-envoy-controlplane.md docs/55-node-hosted-agent.md docs/15-ssh-architecture.md docs/54-traffic-obfuscation.md CLAUDE.md charts/kubevpn/README.md pkg/handler/nodeboundary_function_integration_test.go docs/superpowers/plans/2026-12-02-traffic-manager-resource-results.md
git commit -m "docs: record single-process manager architecture" -m "Co-Authored-By: Kimi <noreply@anthropic.com>"
```

## Execution Completion Gate

只有满足以下条件才能调用 finishing-a-development-branch：

- 12 个任务均有独立 commit、两阶段 review 和合入后的 build/test 证据；
- manager 一个容器/一个进程，node-agent 拓扑不变；
- 所有旧命令入口和独占死代码删除；
- stream 显式 Cancel、30 秒超时、正常 EOF 不销毁会话均有真实 gRPC 测试；
- 无集群测试、编译、Helm lint 和真实集群生命周期结果已如实记录；
- 资源测量没有 OOM/异常重启，失败项未被隐藏；
- 两个无关未跟踪 plan 文件始终未加入任何 commit。
