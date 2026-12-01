# Traffic Manager 单进程化与大版本 CLI 重构设计

- **日期：** 2026-12-01
- **状态：** 已与用户逐节确认，待书面 spec 审阅
- **范围：** traffic-manager 三容器合并、隐藏进程命令整理、全部 CLI 的参数/帮助/取消语义一致性
- **版本策略：** 面向下一个大版本；用户明确不要求保留旧命令或新旧镜像混合运行兼容性

## 1. 背景与问题

当前 traffic-manager Deployment 包含三个容器：

| 容器 | 命令 | 职责 |
|---|---|---|
| `vpn` | `kubevpn server -l gtcp://:10801 -l gudp://:10802` | VPN 数据面 |
| `xds` | `kubevpn xds` | Envoy xDS、DHCP、gRPC 管理面 |
| `dns` | `kubevpn dns` | 53/UDP DNS 转发 |

三个容器使用同一镜像并共享 Pod network namespace。独立容器带来三套 Go runtime、独立的资源声明、日志入口和故障边界，但各组件实际上属于同一个 manager 生命周期。

原 `server` 命令同时承担通用监听器/隧道运行时，node-agent 通过它启动 `tun:/tcp://...` 子进程。直接扩展 `server` 会影响 node-agent；扩展 `xds` 则会让控制面命令承担不符合其名称的进程编排职责。

此外，命令审查发现：

- `agent` 和 `agent-envoy-config` 是旧 per-pod Job 架构遗留，已无生产调用者；
- `once` 和 `ssh-daemon` 的名称不能准确表达实际行为；
- `reset`、`leave`、`run --no-proxy` 的帮助文本仍描述旧 sidecar 架构；
- 多个 streaming RPC 命令复制相同模板，并不一致地使用裸 `context.Background()`；
- `disconnect` 使用废弃的 `k8s.io/utils/pointer`，参数校验不足且包含拼写错误；
- `quit` 忽略部分失败后仍可能输出成功。

## 2. 目标

1. traffic-manager 变为一个容器、一个 Go 进程，内部并发运行 VPN、xDS/DHCP、DNS。
2. 减少重复 Go runtime 和独立资源预留，统一启动、日志、健康状态和退出。
3. 任一核心组件致命失败时，整个 manager 退出并由 Kubernetes 重启，不做进程内组件自愈。
4. 将原 `server` 重命名为 `tunnel`，新 `server` 专门作为 manager 统一入口。
5. 删除无调用者和不再需要的命令入口，使命名与职责一致。
6. 在同一大版本中修正全部 CLI 的参数、帮助文本、streaming RPC、取消和退出错误语义。
7. node-agent 保持每节点一个容器、一个隧道和每个已挂载 workload 一个 Envoy 进程的拓扑。

## 3. 非目标与兼容边界

- 不合并 node-agent 的容器，不改变其 DaemonSet、DHCP lease 或 Envoy supervision 模型。
- 不改变 VPN、xDS、DHCP、DNS 或 SSH 的网络协议。
- 不修改生成的 protobuf 文件。
- 不为了大版本而普遍重命名用户侧主命令。
- 不为旧 `server` 行为保留 alias；`once`、`ssh-daemon` 等被重命名的命令也不保留旧名称 alias。
- 不承诺旧镜像与新镜像混合运行；升级验证只覆盖旧三容器资源形状向新单容器资源形状收敛，以及同一大版本新镜像的正常工作。
- 不在 manager 内通过 shell、supervisor 或三个子进程伪装单容器；三个组件必须运行在同一 Go 进程内。
- 不引入进程内组件重启，避免组件状态反复分裂。

本设计是用户明确批准的 `cmd/` 冻结规则的大版本例外。完成本设计后，新的命令行为重新成为后续变更的兼容基线。

## 4. 最终命令面

### 4.1 隐藏进程命令

| 大版本命令 | 来源 | 职责 |
|---|---|---|
| `server` | 重新定义原 `server` | 单进程运行 VPN、xDS/DHCP、DNS |
| `tunnel` | 原 `server` 的通用能力 | 保留 `-l`、`--debug` 和监听器行为；node-agent 使用 |
| `node-agent` | 保留 | DaemonSet 主进程，监督 tunnel 和 Envoy |
| `daemon` | 保留、继续隐藏 | 本地 user/root daemon |
| `syncthing` | 保留、继续隐藏 | sync workload 文件同步 |
| `helm-init` | 原 `once` | Helm 安装初始化 |
| `ssh-start` | 原 `ssh-daemon` | 调用一次 SSH 启动 RPC 并返回结果 |

删除以下命令入口：

| 删除项 | 处理 |
|---|---|
| `xds` | 删除 Cobra 入口；`xds.Main` 及底层实现由新 `server` 复用 |
| `dns` | 删除 Cobra 入口；DNS server 实现由新 `server` 复用 |
| `agent` | 删除命令及仅服务于旧 agent 的 `pkg/agent` |
| `agent-envoy-config` | 删除命令；保留当前 supervisor 仍使用的 Envoy bootstrap 渲染实现 |

需要同步修改：

- `pkg/nodeagent/runtime.go` 的子进程参数由 `server` 改为 `tunnel`；
- Helm hook 由 `once` 改为 `helm-init`；
- 远端 SSH 调用由 `ssh-daemon` 改为 `ssh-start`；
- root command 注册、命令契约测试、当前设计文档和 chart 文档。

### 4.2 用户侧命令

以下名称和主体职责保持不变：

- `connect` / `disconnect`
- `proxy` / `leave`
- `proxy-out`
- `sync` / `unsync`
- `run`
- `status`、`connection`、`route`、`reset`、`uninstall`、`quit`、`logs`、`ssh`
- `alias`、`mcp`、`upgrade`、`version`、`image copy`、`options`

保留这些边界的理由：

- `leave` 按 OwnerID 删除当前用户规则，`reset` 强制删除所有用户规则；
- `proxy-out` 是独立、无 TUN、无 daemon 的前台代理，`connect --socks` 是连接生命周期内的托管代理；
- `connection list` 面向连接选择，`status` 面向完整状态；
- `route search` 等名称虽可进一步调整，但没有足够收益支撑额外破坏。

## 5. 进程与代码结构

最终拓扑：

```text
traffic-manager Pod：1 个容器、1 个 Go 进程
└── kubevpn server --debug
    ├── VPN listeners：10801/TCP、10802/TCP
    ├── xDS + DHCP：9002/TCP
    └── DNS：53/UDP

每个 node-agent Pod：1 个业务容器
└── kubevpn node-agent
    ├── kubevpn tunnel --debug -l tun:/tcp://...
    └── N 个 Envoy 进程（本节点每个已挂载 workload 一个）
```

新增 `trafficmanager.Run` 作为顶层编排层：

```text
cmd/kubevpn/cmds/server.go
        │
        ▼
trafficmanager.Run(ctx, options)
        │
        ├── handler.Run + endpoint.Serve
        ├── xds.Main
        └── dns.Serve
```

依赖方向为 `cmd → trafficmanager → {endpoint/handler, xds, dns}`。不要把 VPN 编排反向塞入 `pkg/xds`，避免通过 `handler`/`inject` 形成 import cycle。`pkg/cluster/manager` 继续只负责 Kubernetes 资源生命周期。

`CmdServer` 不接受位置参数，也不接受 `-l`；端口由 manager 配置固定。`CmdTunnel` 保留原通用 listener flag。

## 6. Deployment、Service 与资源

代码生成与 Helm chart 统一为一个容器：

```yaml
containers:
  - name: manager
    command: ["kubevpn"]
    args: ["server", "--debug"]
    envFrom:
      - secretRef:
          name: kubevpn-traffic-manager
    ports:
      - { name: tunnel-tcp, containerPort: 10801, protocol: TCP }
      - { name: tunnel-gudp, containerPort: 10802, protocol: TCP }
      - { name: xds, containerPort: 9002, protocol: TCP }
      - { name: dns, containerPort: 53, protocol: UDP }
    securityContext:
      privileged: false
```

要求：

- 使用新 `manager` 容器名，不再把合并容器称为 `vpn`；
- 旧 `vpn` 常量只用于识别遗留 sidecar，不与新 manager 容器混用；
- Service 名称、ClusterIP 和四个端口不变；
- `Recreate` rollout 策略不变，避免两个 DHCP lease writer 同时存在；
- 镜像、TLS Secret、ServiceAccount、imagePullSecret 传播方式不变；
- manager 不启动 kubevpn 子进程。

初始资源：

| 配置 | Request | Limit |
|---|---:|---:|
| CPU | 500m | 2 |
| 内存 | 512Mi | 2Gi |

Helm 只保留一个 `resources`，删除 `resourcesSmall`。该数值是初始配置，不是性能结论；必须在相同 idle 和 connect+proxy 负载下测量旧三进程与新单进程的 RSS/CPU，并确认无 OOM 或异常重启。

## 7. 聚合健康与探针

复用 9002 gRPC 服务已经注册的 standard gRPC health service，不新增端口，不在探针中启动进程。

编排层持有聚合 health server 和三个组件的 ready 状态：

- **VPN ready：** 10801 和 10802 listeners 均已绑定；
- **DNS ready：** 53/UDP socket 已绑定；
- **xDS ready：** `TunConfigServer` 初始化完成，gRPC 服务已注册并成功监听。

health server 创建时必须立即把默认 overall status 设为 `NOT_SERVING`，避免 `health.NewServer()` 的默认状态造成短暂假 ready。只有三个组件都 ready，默认 overall status 才变为 `SERVING`。

`xds.Main` 接收编排层提供的 health server 和 ready callback，但不 import `trafficmanager`。VPN/DNS ready 由编排层在预绑定成功后设置。依赖方向保持单向。

Kubernetes startup、readiness、liveness 均使用原生 gRPC probe：

```yaml
grpc:
  port: 9002
```

语义：

- startup 等待三个组件全部初始化；
- readiness 未通过时，Service 不向该 Pod 的任何端口转发流量；
- liveness 检查聚合健康及 gRPC 响应，组件致命错误还会直接触发进程退出；
- 探针计时先沿用当前数值，再根据真实集群启动时间调整；
- 任一组件失败时 overall status 变为 `NOT_SERVING`，随后进入统一退出。

该设计将大版本的最低 Kubernetes 要求设为 **1.24+**。原 10802 TCP 探针和 `tcpProbes` helper 删除。

## 8. 启动、错误与正常退出

### 8.1 进程级初始化

新 `CmdServer` 只执行一次：

- server logger 和 `--debug` 级别；
- gVisor log emitter 和 automaxprocs；
- 单个 pprof listener；
- VPN/xDS/DNS 的 `component=vpn|xds|dns` 日志字段。

DNS 在构造时接收 logger，不再通过裸 `context.Background()` 获取全局日志。`tunnel` 保留原 `server` 的初始化行为；node-agent 重连和 Envoy supervision 不变。

### 8.2 启动

1. 读取 DNS upstream 配置，创建 VPN listeners、DNS UDP socket 和 health tracker；预检查失败时关闭已创建资源并返回。
2. 使用 `errgroup.WithContext` 启动三个组件。
3. 各组件完成初始化后上报 ready。
4. 全部 ready 后 overall health 变为 `SERVING`。
5. 主 goroutine 等待任一组件返回或父 context 取消。

`TunConfigServer` 初始化和有界重试仍是 xDS 的硬前置条件。attachment publisher 等当前允许降级的内部 worker 保持原语义，不因合并改为致命组件。

### 8.3 致命错误

任一组件主运行函数意外返回：

```text
记录第一个带 component 的错误
→ overall health = NOT_SERVING
→ cancel errgroup context
→ 关闭 VPN listeners 和活动连接
→ 停止 xDS gRPC、worker 和 lease 组件
→ 关闭 DNS socket
→ 等待三个组件退出
→ 进程返回非零错误
```

错误规则：

- 使用 `vpn server: %w`、`xds server: %w`、`dns server: %w` 保留错误链；
- 第一个错误是主要失败原因，后续取消产生的 `context.Canceled` 不覆盖它；
- 清理错误记录日志，不掩盖主要错误；
- 不做进程内组件重启。

### 8.4 正常终止

- SIGTERM/父 context 取消按正常关闭处理；
- 停止接收新流量并关闭三个组件；
- 父 context 已取消时，预期的 `context.Canceled` 映射为正常退出；
- 等待关闭最多 **25 秒**，超时记录错误并退出，避免 handler 卡死；
- DHCP 和 attachment 状态继续通过 ConfigMap 恢复，客户端使用现有重连机制。

## 9. CLI 参数、帮助与输出

### 9.1 参数契约

- `server`、`tunnel` 及其他无位置参数命令使用 `cobra.NoArgs`，不多余参数静默忽略。
- `disconnect [CONNECTION_ID]`：
  - 最多一个 ID；
  - ID 与 `--all` 必须且只能提供一个；
  - 同时提供时明确报错；
  - 修正 `connecetion` 拼写；
  - 使用 `k8s.io/utils/ptr`。
- `unsync TYPE/NAME...`：至少一个 workload，拒绝无效位置参数并补齐资源补全。
- 已有 `ExactArgs`/`MinimumNArgs` 的命令保持主体语义。
- `connect/proxy --foreground` 帮助改为“前台运行，并在退出时执行对应清理”。

### 9.2 帮助文本

- `leave`：只删除当前 OwnerID 规则，不修改或恢复 workload 容器；
- `reset`：删除指定 workload 的所有用户规则，不修改 workload；
- `run --no-proxy`：表示不建立 node-agent 流量转发，不再描述注入容器；
- `helm-init`、`ssh-start`、`server`、`tunnel` 使用新职责描述和示例；
- 修正错误文本的大小写、拼写和基本语法；
- 成功消息只在对应操作成功后输出。

## 10. RPC context、取消与退出

### 10.1 普通用户操作

- 普通 unary RPC 使用 `cmd.Context()`，使用户取消和 deadline 正常传播；
- 长生命周期 streaming RPC 使用由 `context.WithoutCancel(cmd.Context())` 派生、且由 helper 持有 CancelFunc 的 stream context。它保留 context values，但不会在用户 Ctrl-C 时先于显式 Cancel 自动断开；
- RPC 初始 Send 和进度流接收使用上述 stream；渲染循环同时观察 `cmd.Context()`；
- Ctrl-C 时 helper 必须先在仍存活的 stream 上发送显式 `rpc.Cancel`，然后继续等待 daemon 结束响应。daemon 的 `ListenCancel` 只在收到该消息时取消会话，不能依赖 stream EOF 或 context error 代替；
- 从开始发送 Cancel 起，整个取消过程最多 **30 秒**，该上限同时覆盖 Send 阻塞和后续响应等待；超时仍未结束时调用 stream CancelFunc 强制关闭并返回超时错误。正常 EOF 或本地取消完成后也必须调用 CancelFunc 释放 stream 资源；
- `printProgressStream` 不再接受 nil context；
- 只有明确由本地取消导致的 `codes.Canceled` 才按正常取消处理；服务端主动 Canceled 不无条件映射为成功；
- 正常 RPC 返回产生的 stream EOF 仍不得销毁后台 VPN 会话，保持 `ListenCancel` 的现有不变量。

### 10.2 必须完成的清理

- foreground 退出后的 leave/disconnect，以及 quit/upgrade 清理，使用 `context.WithoutCancel` 保留 context values、脱离已取消的父 context；
- 清理统一增加 **30 秒超时**，不再使用无期限 `context.Background()`；
- `quit` 无论 user daemon 是否失败都继续尝试 sudo daemon，最后使用 `errors.Join` 返回失败；
- `CleanExtensionLib` 仍执行；只有两个 daemon 都成功时才打印 `Exited`。

### 10.3 共享 streaming helper

提取“打开 streaming RPC → 发送初始请求 → 渲染进度 → 发送显式 Cancel → 有界等待并强制关闭”的共享辅助函数。以下命令只提供 RPC opener、request 和 writer：

- `connect`
- `proxy`
- `sync`
- `leave`
- `unsync`
- `reset`
- `uninstall`
- `disconnect`
- `quit`

helper 必须保留现有 `ConnectionID` 捕获和 step/progress 渲染行为，不通过复制泛型模板制造第二套进度输出。

## 11. 测试设计

### 11.1 无集群集成测试

使用真实组件与 `fake.NewSimpleClientset()`/`httptest`，遵循多阶段集成测试，而不是用单函数单元测试替代。

#### 统一启动生命周期

1. 启动真实 VPN listeners、DNS 和 xDS/DHCP；
2. 验证全部初始化前 overall health 不是 `SERVING`；
3. 全部 ready 后分别执行 VPN 建连、DNS 查询和 DHCP gRPC 请求；
4. 验证日志带有正确 `component` 字段。

#### 故障传播

1. 分别注入 VPN、xDS、DNS 主组件错误；
2. 验证 health 变为 `NOT_SERVING`，其他组件被取消，listeners 全部关闭；
3. 验证第一个错误和 component 信息保留，后续 Canceled 不覆盖；
4. 验证正常取消、预检查失败资源回收及 25 秒关闭上限。

#### Deployment 升级

1. 从三容器 Deployment 执行 `Upgrade`；
2. 验证收敛为一个 `manager` 容器，Service 不变，策略仍为 `Recreate`；
3. 验证 Helm 渲染与代码生成一致，不再产生 `resourcesSmall`；
4. 验证 readiness 使用聚合 gRPC probe。

#### CLI 契约与 stream

1. 验证旧 `xds/dns/agent/agent-envoy-config/once/ssh-daemon` 入口消失，`tunnel/helm-init/ssh-start` 注册；
2. 覆盖 `disconnect`、`unsync` 和 `NoArgs` 校验；
3. 用真实 gRPC stream 验证本地 Ctrl-C 先送达显式 `rpc.Cancel`、30 秒无响应后强制关闭、远端主动 Canceled 返回错误，以及正常 EOF 不取消后台会话；
4. 验证清理脱离父 context 且有 30 秒超时；模拟 quit 部分失败，验证两个 daemon 都被尝试、返回 joined error、不错误打印 `Exited`；
5. 验证帮助文本不再把当前 node-agent 架构描述为 sidecar 注入。

非 `integration` 测试不得连接真实集群或使用 ambient kubeconfig。

### 11.2 真实集群验证

- 新安装后 manager 只有一个容器，聚合 readiness 正常；
- connect、DHCP、TCP/UDP、DNS、xDS、node-agent mesh 和 Service 流量正常；
- node-agent 每节点一个容器，子隧道命令为 `tunnel`；
- 从旧三容器资源形状升级到新镜像，验证 rollout、同版本客户端重连和状态恢复；
- 删除 manager Pod，验证单 Pod 恢复、DHCP 状态及节点附件收敛；
- Helm 全新安装验证 `helm-init`；
- 对比旧三进程与新单进程在相同 idle 和 connect+proxy 负载下的 RSS/CPU，记录结果并确认无 OOM 或异常重启。

最终验证链：

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/...
make ut-compile
make ut
helm lint charts/kubevpn
```

Windows 无集群测试仍不得依赖真实 kubeconfig。

## 12. 文档与提交边界

需要更新：

- `docs/24-traffic-manager-deployment.md`
- `docs/55-node-hosted-agent.md`
- `docs/15-ssh-architecture.md`
- TLS/local server 相关文档中的原 `server` 调用
- Helm README/values
- 架构说明中的 `trafficmanager` 编排层
- 当前文档中已删除或重命名命令的引用

历史 spec 保留历史语境，不为消除字符串命中而改写历史。`CLAUDE.md`/`AGENTS.md` 的冻结规则本身不因本次例外永久删除，但架构说明需要反映新编排层和命令职责。

一个 spec 不代表一个巨型 commit。实施按以下逻辑分别提交，每次提交前执行适用的构建和测试：

1. 删除旧 agent 死命令和独占实现；
2. 重命名 `once`/`ssh-daemon` 及调用点；
3. 原 `server` 改为 `tunnel` 并更新 node-agent；
4. 实现单进程 `server`、DNS 可取消 Serve 和聚合 health，删除独立 `xds`/`dns` Cobra 入口；
5. 合并 Deployment/Helm 容器、资源和探针；
6. 统一 CLI 参数、帮助、streaming context 和 quit 错误语义；
7. 更新受影响的现行架构文档并完成全量验证。

## 13. 验收标准

本设计完成必须同时满足：

- manager 只有一个容器、一个 Go 进程，四个 Service 端口均正常；
- node-agent 的容器/隧道/Envoy 模型不变，子命令为 `tunnel`；
- 三个组件统一 ready、统一致命退出、正常终止有界；
- 新命令面完整注册，旧入口和独占死代码删除；
- CLI 参数、帮助、取消和 quit 部分失败行为符合本文；
- 无集群与真实集群集成测试通过；
- 资源测量有记录，未出现 OOM 或异常重启；
- 当前设计文档、chart 与实现一致。
