# KubeVPN 统一资源生命周期管理设计

- **日期：** 2026-12-03
- **状态：** 已实施；无集群端到端验收通过，真实集群验收待执行
- **范围：** 本地 user/root daemon 与集群资源的统一生命周期协调；保留现有主 CLI 命令面
- **实施方式：** 一个总体设计、五个可独立交付和验证的实施阶段

## 1. 背景

当前 CLI 的主命令边界基本合理：`connect/disconnect`、`proxy/leave`、`sync/unsync`、`status`、
`logs`、`route`、`uninstall` 等分别承担明确的用户职责。问题主要位于命令下面的资源所有权、
级联清理、失败恢复和跨进程状态管理。

已确认的代表性问题包括：

1. 一个 `ConnectOptions` 只保存一个 `SyncOptions`，第二次 sync 会覆盖第一次的管理指针。
2. 一次 sync 多个 workload 后，部分 unsync 会停止整个 runtime 并清空全部管理状态。
3. user daemon disconnect 先拆除 root 数据面，再执行 sync cleanup；SyncRoute 清理可能因此
   无法访问 manager，进而保留 clone。
4. 清理错误被忽略后，connection 仍从 registry 和持久化记录中移除，CLI 可能显示成功，无法重试。
5. Sync 配置虽然被持久化，但 replay 不恢复 SyncSession 的查询和清理所有权。
6. CurrentConnectionID 只保存在内存，daemon 重启后隐式操作可能切换到另一条连接。
7. status/logs/route search 等查询可能启动 daemon 或触发非查询副作用。
8. alias inline kubeconfig 的普通命令路径、alias 执行路径和 status 查询路径语义不一致。

本设计建立统一资源模型和协调层，不重写底层网络与集群控制器。

## 2. 目标

1. 所有目标资源都有稳定身份、明确所有者、作用域、依赖关系、生命周期状态和恢复策略。
2. Connection 支持多个独立 SyncSession，不发生静默覆盖或部分删除误伤。
3. 创建、删除和恢复采用持久化意图、幂等 Adapter 和可重试状态收敛。
4. 子资源在其清理依赖仍可用时完成删除；共享依赖不因子资源删除而被误删。
5. 清理失败保留 `CleanupPending`、实际对象引用和错误信息，不假成功、不丢失重试入口。
6. user daemon 重启后恢复 Connection、CurrentConnectionID 和集群资源清理所有权。
7. 保留现有主命令名称、参数和主体流程，不新增通用 `resource list/get/delete` CLI。
8. status 等现有输出可以增加生命周期状态；清理失败使用准确的非零退出语义。
9. 查询不创建、修复或删除被查询资源。
10. 通过五个阶段逐步迁移，每个阶段均可构建、测试和回滚。

## 3. 非目标与兼容边界

- 不增加通用资源导向 CLI。
- 不改变 `connect/proxy/leave/sync/unsync/status/connection/route/logs/quit/uninstall` 等名称。
- 不改变 user daemon 控制面与 root daemon 数据面的权限和进程分工。
- 不重写 gVisor、DHCP、Envoy、Syncthing、TUN 或 SSH 协议实现。
- 不将 manager/node-agent 内部的 attachment、DHCP lease、Envoy 子进程 reconcile 迁入本框架。
- 不把 Kubernetes 对象复制成本地事实源；Kubernetes 始终是集群对象的实际事实源。
- 不让 root daemon 直接写用户生命周期数据库。
- 不为 LogFile、AliasProfile 或外部 Docker 容器强行建立持久状态机。
- 不承诺损坏或不完整的 Store 可以执行破坏性 orphan 清理。
- 不手工编辑生成的 protobuf 文件；必要 additive 字段通过 `.proto` 修改和 `make gen` 生成。

现有 CLI 允许以下兼容性扩展：

- status 表格的 `STATUS` 可展示更多生命周期值。
- status JSON/YAML 可增加生命周期字段。
- 清理失败、重复 sync 和父资源删除冲突返回更准确的错误与退出码。
- status/logs/route search 取消隐式资源创建或恢复副作用。

## 4. 总体架构

```text
现有 CLI
  │
  ▼
现有 daemon RPC
  │
  ▼
ResourceManager（user daemon，统一生命周期协调者）
  ├── ResourceCatalog：资源身份、类型和所有者
  ├── ResourceGraph：Owner 与 Requires 关系
  ├── StateStore：状态、错误、重试和恢复元数据
  └── LifecycleRunner：Ensure、Delete、Observe、Recover、Retry
          │
          ├── LocalAdapter
          │     └── SOCKS、临时文件等
          ├── RootDataPlaneAdapter
          │     └── RPC → root daemon → DataSession / TUN / DNS / routes
          └── ClusterAdapter
                └── Kubernetes → ProxyRule / SyncClone / TrafficManager
```

所有权和执行权分离：

- ResourceManager 管生命周期元数据、依赖顺序、并发准入和恢复。
- root daemon 管特权数据面的真实运行时对象。
- Kubernetes 管集群对象的实际状态。
- 现有 `handler/network/inject/syncworkload` 等由 Adapter 复用。
- user daemon 不可用时，已运行的 root 数据面继续存在；恢复协调不等于立即杀死 root 资源。

## 5. 资源作用域

| 作用域 | 示例 | 管理方式 |
|---|---|---|
| `Daemon` | Connection、SyncSession、ManagedSOCKS、DataPlaneRef、TempKubeconfig | 进入全局资源图和持久化 Store |
| `Cluster` | ProxyAttachment、SyncRoute、SyncClone、TrafficManager | 本地保存引用与状态，Kubernetes 保存真实对象 |
| `Process` | run、ssh、proxy-out、mcp 前台会话 | 复用 Runner 和清理规则，不强制注册到 user daemon |
| `External` | 日志、alias YAML、未指定 `--rm` 的 Docker 容器 | 观察和引用，不强行接管创建或删除 |

并非所有资源都进入同一数据库。只有需要跨命令、跨进程或跨重启恢复的资源进入全局持久化图。

## 6. 统一资源模型

### 6.1 ResourceRecord

```go
type ResourceKey struct {
    Kind Kind
    ID   string
}

type ResourceRecord struct {
    Key            ResourceKey
    Scope          Scope
    Owner          *ResourceKey
    Requires       []ResourceKey
    ObjectRef      ObjectRef
    Phase          Phase
    Health         Health
    RecoveryPolicy RecoveryPolicy
    Revision       uint64
    OperationID    string
    LastError      string
    DomainRef      DomainRef
}
```

- `ResourceKey`：Kind 与稳定 ID 的组合。
- `Owner`：唯一生命周期所有者；Owner 删除时必须级联处理子资源。
- `Requires`：创建、运行或删除的顺序依赖，不表示所有权。
- `ObjectRef`：Kubernetes UID、namespace/name、本地路径或进程句柄引用。
- `DomainRef`：标识带版本的 DomainPayload，不使用无约束通用 `map[string]any`。
- `Revision`：用于迟到写入检测和乐观并发控制。

### 6.2 Owner 与 Requires 的区别

Connection 依赖共享 TrafficManager，但不拥有它：

```text
Connection --Requires--> TrafficManager
```

因此删除 Connection 不会删除 TrafficManager。只有独立 `uninstall` 操作可以删除共享 manager。

## 7. 资源目录与身份

| Kind | 稳定身份 | Owner / 范围 |
|---|---|---|
| `Connection` | 现有 ConnectionID | user daemon，全局持久化 |
| `DataPlaneRef` | ConnectionID | Connection，root 实际执行 |
| `ProxyAttachment` | workload UID + OwnerID + 规范化 header 集合 | Connection |
| `SyncSession` | ConnectionID + source workload 规范身份 | Connection |
| `SyncRoute` | SyncSessionID | SyncSession |
| `SyncClone` | 创建后使用 Kubernetes UID，同时保留 namespace/name | SyncSession |
| `ManagedSOCKS` | ConnectionID，单例 | Connection |
| `Route` | ConnectionID + 规范化 CIDR | Connection |
| `TrafficManager` | manager namespace + 固定资源名 | 共享 Cluster，无单一 Connection Owner |
| `TempKubeconfig` | 规范路径或内容摘要 | user-owned，可关联 alias/connection |
| `Daemon` | `user` 或 `root` | 本地进程资源 |
| `LogFile` | daemon role + 文件类别 | External，日志组件轮转 |
| `AliasProfile` | 配置来源 + alias name | External，用户维护 YAML |
| `ProcessSession` | 每次启动生成 UUID | CLI 前台进程 |
| `DockerContainerRef` | Docker container ID/name | ProcessSession 或 Docker |

Source workload 的规范身份优先使用 UID，并保存 canonical group/resource/name。同名但 UID 改变的对象
不能自动认作同一个 SyncSession。源对象已删除时仍可通过保存的 ObjectRef 清理 clone。

## 8. 资源图与顺序

```text
TrafficManager（共享，不被 Connection 拥有）
        ▲
        │ Requires
        │
Connection
├── DataPlaneRef
│     └── Route[]
├── ProxyAttachment[]
│     └── Requires: DataPlaneRef + TrafficManager
├── SyncSession[]
│     ├── SyncRoute
│     │     └── Requires: DataPlaneRef + TrafficManager + SyncClone
│     └── SyncClone
└── ManagedSOCKS（0..1）
```

### 8.1 创建顺序

```text
Ensure TrafficManager
→ Ensure Connection / DataPlane
→ Ensure SyncClone
→ Ensure SyncRoute
→ SyncSession Active
```

Managed SOCKS 保留现有预绑定能力：监听端口预检必须发生在集群/TUN 变更之前。SOCKS 可以在资源图中
处于 Creating 并保留 prepared handle，但只有数据面就绪且代理开始服务后才发布 Active。端口预检失败
不得留下集群或 TUN 副作用。

### 8.2 删除顺序

```text
ProxyAttachment / SyncRoute
→ SyncClone / Syncthing worker
→ ManagedSOCKS / Route
→ DataPlane
→ Connection
```

TrafficManager 不级联删除。

### 8.3 Sync 基数

```text
Connection 1 ─── N SyncSession
SyncSession 1 ─── 1 个 source workload
SyncSession 1 ─── 1 个当前 SyncClone
SyncSession 1 ─── 1 组 SyncRoute 和本地 worker
```

一次命令包含多个 workload 时创建多个 SyncSession。它们可共享一次 RPC 请求，但不共享一个可被覆盖的
`Sync` 指针。

## 9. 生命周期与健康状态

```go
type Phase string

const (
    PhaseCreating       Phase = "Creating"
    PhaseActive         Phase = "Active"
    PhaseDeleting       Phase = "Deleting"
    PhaseCleanupPending Phase = "CleanupPending"
    PhaseRemoved        Phase = "Removed"
)

type Health string

const (
    HealthUnknown   Health = "Unknown"
    HealthHealthy   Health = "Healthy"
    HealthUnhealthy Health = "Unhealthy"
)
```

生命周期与健康正交：

- VPN 已建立但心跳过期：`Active/Unhealthy`。
- clone 存在但 Syncthing 未运行：`Active/Unhealthy`。
- clone 删除失败：`CleanupPending/Unknown`。
- 日志只观察，不进入强制状态机。

### 9.1 状态转换

```text
Absent → Creating → Active → Deleting → Removed
           │                   │
           │                   └── 清理失败 → CleanupPending
           │                                      │
           └── 部分创建失败 → CleanupPending         └─ 重试 → Deleting
```

未产生实际对象的创建失败返回错误且不留资源记录。已产生部分对象的失败必须保存 CleanupPending 和
ObjectRef。

## 10. Adapter 契约与幂等

```go
type Adapter interface {
    Ensure(context.Context, *ResourceRecord) (Observation, error)
    Delete(context.Context, *ResourceRecord) error
    Observe(context.Context, *ResourceRecord) (Observation, error)
}
```

- `Ensure` 创建或恢复，按 ResourceKey 和 OperationID 幂等。
- `Delete` 删除实际对象；NotFound 视为成功。
- `Observe` 只读取真实状态，不创建、不修复、不删除。
- `Observation` 返回健康、实际 ObjectRef、版本和领域展示信息。

### 10.1 写前记录

创建：

```text
Creating + OperationID + 预定 ObjectRef
→ Adapter.Ensure
→ Active + 实际 ObjectRef
```

删除：

```text
Deleting
→ Adapter.Delete
→ Removed
```

如果进程在副作用完成和状态写盘之间崩溃，恢复会重复同一操作，因此 Adapter 必须满足：

- Kubernetes 创建使用预生成名称、稳定标签和 OwnerID。
- 已存在且所有权匹配：认领或继续等待 Ready。
- 已存在但所有权不匹配：返回冲突，不抢占。
- 删除重试遇 NotFound：成功。
- 本地 TUN、端口监听和 worker 按 ResourceKey 去重。

本设计使用持久化状态与幂等重试收敛，不伪装成本地数据库与 Kubernetes 的分布式事务。

## 11. 级联删除与部分失败

ResourceManager 按反向依赖图处理资源，并尽量完成无依赖的清理。每个资源独立保存结果。

示例：

```text
ProxyAttachment Removed
SyncRoute       Removed
SyncClone       CleanupPending
ManagedSOCKS    Removed
DataPlaneRef    Removed
Connection      CleanupPending
```

若 SyncRoute 删除失败且重试仍需要 DataPlane，则 DataPlane 必须保持 Active，Connection 返回
CleanupPending；不能为了表面完成 disconnect 而删除重试所需依赖。若 SyncRoute 已 Removed，只有
SyncClone 删除失败且其删除不需要 DataPlane，则 DataPlane 可以继续 Removed。

规则：

- 已 Removed 的子资源重试时跳过；父图完成提交后可清理 Removed 记录，避免 Store 无限增长。
- 失败资源及其删除所需依赖保留。
- 无依赖的其他资源可继续清理。
- Connection 只有在全部 owned 子资源 Removed 后才能 Removed。
- 多次错误使用聚合错误返回，同时保留每类资源的具体 LastError。
- Store 中保留 CleanupPending 时，同一 disconnect/unsync 表示继续清理，而不是“资源不存在”。

`quit` 需要停止 root 进程时，无法保留真实 DataPlane；Store 必须记录 CleanupPending，下次启动可按
RequestRaw 临时恢复清理依赖后重试。

## 12. Store 与 Schema 迁移

### 12.1 单写入者与存储格式

只有 user daemon 写全局生命周期 Store。root daemon 通过 RPC 暴露真实数据面状态，不直接修改该文件。

```text
StoreSnapshot
├── SchemaVersion = 2
├── CurrentConnectionID
├── Resources[]
│     └── ResourceRecord + versioned DomainPayload
└── StoreRevision
```

DomainPayload 包括：

- `ConnectionPayload`：RequestRaw、OwnerID、namespace、镜像等。
- `SyncPayload`：source、clone、目录、route 和恢复信息。
- `SocksPayload`：listen 与 egress。
- `TempFilePayload`：路径、Owner 和引用。

Store 提供批量 `Update(func(*State) error) error`：

```text
锁 Store
→ 克隆 State
→ 校验 Owner、Requires、唯一 ID 和 Revision
→ 写临时文件
→ chmod 0600 + fsync
→ 原子 rename
→ 更新内存快照
```

Store 锁内不得执行 RPC、Kubernetes、Docker 或 SSH 调用。

### 12.2 v1 迁移

```text
connectionRecord
→ Connection
→ DataPlaneRef
→ ManagedSOCKS（如存在）
→ SyncSession（如旧 Sync 存在）
```

要求：

- RequestRaw、OwnerID、SOCKS 和 Sync clone 映射完整保留。
- 旧文件没有 CurrentConnectionID 时，确定性选择第一条连接。
- 旧 Sync 迁移为可查询、可删除的 SyncSession，不再被忽略。
- 只有全部记录解析与图校验成功后才写 v2。
- 首次生产迁移前以 0600 保留原 v1 文件备份；备份不参与自动 orphan 判定，也不自动降级覆盖 v2。
- 空文档、null 记录、缺失 RequestRaw、未来版本或任一无效记录都保留原文件并禁止破坏性恢复。
- 迁移不自动重启 Syncthing worker。

## 13. 并发控制与操作准入

### 13.1 Connection Gate

普通 proxy/sync/leave/unsync 使用读取准入；disconnect/quit/Connection 替换使用独占准入。

开始 disconnect 时先提交：

```text
Connection Active → Deleting，并关闭新子资源准入
```

之后：

- 新 proxy/sync/route 返回 `ErrParentDeleting`。
- 已开始的操作由 Gate 等待结束。
- 不会出现清理过程中又创建 clone。

### 13.2 ResourceKey 锁

- 同一 Connection、SyncSession、SOCKS、TrafficManager 的操作串行。
- 不同 Connection 默认可并行。
- DNS、端口等共享资源继续使用现有领域锁。
- 状态写回检查 Revision，迟到结果不能覆盖新状态。
- Status 使用快照，资源锁内不调用 peer daemon。

## 14. 恢复、重试与 Orphan

### 14.1 RecoveryPolicy

```text
Recreate / ObserveOnly / Ephemeral
```

| 资源 | 策略 |
|---|---|
| Connection / DataPlane | 使用 RequestRaw Recreate，保留 replay 语义 |
| Managed SOCKS | Recreate；端口冲突时保留 VPN，SOCKS Unhealthy |
| ProxyAttachment | ObserveOnly，OwnerID、manager 和 lease 协同恢复 |
| SyncSession / Clone | 首阶段 ObserveOnly，必须保留查询与删除能力 |
| Syncthing worker | 首阶段可保持停止并标记 Unhealthy，不因未重启而删除 clone |
| Route | 随 DataPlane 重建 |
| TempKubeconfig | 按引用、有效性和年龄处理 |
| ProcessSession | Ephemeral |
| LogFile / AliasProfile | 只观察 |

### 14.2 启动恢复顺序

```text
1. Load + 完整校验 Store
2. 恢复资源图与 CurrentConnectionID
3. Health 初始化 Unknown
4. 登记 CleanupPending，禁止丢弃
5. 按 RecoveryPolicy Ensure / Observe
6. 恢复 CurrentConnectionID 选择
7. 启动 CleanupPending 重试
8. 完整恢复成功后才执行 orphan reconcile
```

Store 不完整时只能报告和保留，不得删除“看起来多余”的 root 或集群资源。

### 14.3 Orphan 发现

- Root DataSession：延续现有 user/root registry reconcile。
- 新 SyncClone：写入 connection/session/owner 标签，仅自动处理所有权明确的对象。
- 旧 clone：只通过持久化 ObjectRef 认领，不按名称猜测。
- TempKubeconfig：按引用和年龄清理，不在启动时全删。
- ProxyAttachment：OwnerID 与 manager lease reaper。
- LogFile：lumberjack 轮转，不进入 orphan reaper。

### 14.4 重试

- 支持用户显式重试与 daemon 自动重试。
- 自动重试使用有上限指数退避。
- NotFound 为删除成功。
- manager 不可达时保留 Route/Clone 关系，不先删 clone 留下悬空路由。
- 健康更新复用 heartbeat、informer、watcher 和进程事件，不建立高频通用轮询。
- 所有恢复与重试都有 context、超时和取消。

## 15. 现有 CLI 接入

### 15.1 开发与连接命令

| 命令 | 操作 |
|---|---|
| `connect` | Ensure TrafficManager、Connection/DataPlane、SOCKS/Route |
| `disconnect ID` | 删除指定图；CleanupPending 时重试 |
| `disconnect --all` | 尽量处理全部图并聚合错误 |
| `proxy` | Ensure Connection 与目标 ProxyAttachment |
| `leave` | 删除当前 OwnerID 的 ProxyAttachment |
| `reset` | 管理操作，删除所有用户规则，不伪造其他用户本地记录 |
| `sync` | Ensure Connection，为每个 source 创建独立 SyncSession |
| `unsync` | 只删除选中的 SyncSession |
| `run` | ProcessSession、DockerContainerRef 和可选 ProxyAttachment |
| `connection list` | 只读快照与健康 |
| `connection use` | 原子更新并持久化 CurrentConnectionID |
| `route add/delete` | Ensure/Delete 当前 Connection 的 Route |
| `route search` | 只读本机路由，不启动 daemon |

重复 sync 同一 source 返回 `AlreadyExists`；用户先 unsync 再重建。不同 source 可共存。

一次 `sync A B` 中 A 成功、B 失败：A 保留 Active，B 根据副作用 Removed 或 CleanupPending，命令整体
失败，不删除 A 的管理记录。

Connection 进入 Deleting 后，新子资源请求返回明确冲突。

### 15.2 Status

```text
读取 Store 快照
→ 合并 user/root/Kubernetes Observe
→ 在内存中生成响应
→ 不写 Store、不创建、不恢复、不删除
```

daemon 运行时，Observe 的实时健康只合并到当前响应；持久健康更新由后台监控任务负责，status 本身不写盘。

表格 `STATUS` 可显示：

```text
connecting / connected / unhealthy / disconnecting /
cleanup-pending / daemon-not-running
```

JSON/YAML 可增加：

```text
LifecyclePhase / Health / LastError / ResourceRefs
```

user daemon 未运行时：

- `status` 和 `connection list` 通过共享只读快照提供者读取本地原子快照。
- 只读提供者可以解析 v1/v2；读取 v1 时不执行迁移写盘。
- 显示 `daemon-not-running`，Health 为 Unknown。
- 不启动 user/root daemon，不触发 replay 或 orphan reconcile。
- 查询本身返回成功；具体连接状态如实反映 daemon 未运行。

`connection use` 是写操作，可以启动 user daemon 并完成持久化，不受只读限制。

### 15.3 Logs

- 提取共享 LogReader，CLI 和 RPC 复用 tail/filter/follow。
- CLI 默认直接读取已有日志，不启动 daemon。
- 保留 `[USER]/[ROOT]`、follow、lines、connection-id、tun。
- 一份日志缺失时尽量返回另一份，并明确提示缺失路径。
- 两份都不可读时返回错误，不启动 daemon 作为后备。
- 日志轮转继续由 lumberjack 负责。

### 15.4 Quit 与 Uninstall

`quit`：

```text
关闭新操作准入
→ 删除所有 daemon-owned 图
→ 清理无引用临时文件
→ 停止 user/root daemon
→ 聚合清理错误
```

即使清理失败也可退出进程，但 CleanupPending 必须保留。RPC 的 Unavailable 不得覆盖已经发生的清理错误。

`uninstall`：

```text
1. 尝试删除目标 Connection 图
2. 删除共享 TrafficManager
```

两步分别报告结果。Manager 删除成功但本地清理失败时返回部分失败，不输出全成功。Manager/ConfigMap
不存在可被 ClusterAdapter 观察为相应共享规则已移除，再继续处理可删除的 clone。最后一条 Connection
断开仍不自动 uninstall manager。

### 15.5 Alias 与 TempKubeconfig

整体方案吸收 `2026-12-03-alias-only-inline-kubeconfig-design.md`，后者不单独实施。

- `--kubeconfig-json` 只在 alias YAML Flags 中有效。
- 普通命令不注册该参数。
- alias 执行时材料化 0600 TempKubeconfig，子进程收到 `--kubeconfig=<path>`。
- `status --alias` 使用 in-memory bytes 和 `util.InitFactoryByBytes`，不创建临时文件。
- alias 与 status 共享解析、重复检测和冲突规则。
- 解析器接受 `--kubeconfig-json=<value>` 及 `--kubeconfig-json`, `<value>` 两个连续 Flags 元素。
- 同时指定路径与 inline、重复 inline、空值或 malformed 配置明确失败。
- 不读取 ambient kubeconfig 作为失败后备。
- 输出不包含 inline JSON 或凭据。
- 配置来源顺序为显式本地文件 → 显式 remote → 默认本地文件，修复默认值遮蔽 remote。
- user quit 清理无引用 user-owned 文件；root 不删除。
- status 查询需要 SSH jump 时建立进程级临时隧道并在返回前关闭，不留下 daemon-owned 资源。

### 15.6 前台与一次性命令

| 命令 | 生命周期边界 |
|---|---|
| `proxy-out` | ProcessSession + listener，无 daemon/TUN，取消后关闭 |
| `ssh` | ProcessSession + WebSocket/SSH/TUN 子资源，关闭后清理 registry |
| `mcp` | 前台 stdio ProcessSession |
| `image copy` | 一次性操作，无持久资源 |
| `upgrade` | 保留下载、原子替换和回滚事务 |
| `version/options/completion` | 只读，无副作用 |

`run` 未指定 `--rm` 的容器是 External 引用，后续 daemon 启动不得擅自删除。

## 16. 错误、退出码与日志

- 重复 sync 使用现有 `AlreadyExists=53`。
- 清理失败使用现有 `CleanupFailed=92` 并保留可重试记录。
- 父资源 Deleting 使用新增 `ResourceConflict=54`，与 ConnectionNotFound 和 CleanupFailed 区分。
- Ctrl-C 保持退出码 130；清理错误同时记录，不伪装成全部成功。
- VPN 已断但 clone 清理失败时可显示 VPN 结果，同时整体非零。
- DataPlane 因失败重试依赖而被保留时，不得显示已完全断网。
- 生命周期日志带 `kind/resourceID/operationID`，Connection 继续带 `connID`。
- LastError 和日志不得包含 kubeconfig、token、私钥或完整敏感 DomainPayload。

## 17. 代码结构

```text
pkg/lifecycle
├── ResourceKey / ResourceRecord / Phase / Health
├── ResourceGraph
├── Manager / LifecycleRunner
├── Store interface
├── Adapter interface
└── RecoveryPolicy / OperationError

pkg/daemon/lifecyclestore
├── Schema v2 snapshot
├── Schema v1 migration
├── 0600 原子文件实现
└── Store 完整性与图校验

pkg/daemon/resourceadapter
├── RootDataPlaneAdapter
├── SyncAdapter
├── ProxyAdapter
├── SocksAdapter
├── TrafficManagerAdapter
└── TempFileAdapter

pkg/daemon/action
├── ConnectionAdapter
├── daemon RPC → ResourceManager 接线
└── connectionRegistry 继续保存真实运行时对象

pkg/daemon/logfile
└── CLI/RPC 共用 LogReader
```

`pkg/lifecycle` 不 import `daemon/action`、`handler`、`network` 或 Kubernetes 领域实现。
Adapter 才了解 RPC、Kubernetes 和领域对象。ResourceManager 不替代真实运行时 registry。

## 18. 分阶段实施

### 阶段 A：模型、Store 与故障注入

- ResourceRecord、图、状态机和 Adapter。
- Schema v2 Store、原子更新和校验。
- v1 → v2 无副作用迁移。
- fake Adapter 的创建、删除、崩溃和重试测试。
- 不改变用户命令行为。

### 阶段 B：SyncSession 集合化

- Connection 1:N SyncSession。
- 多次 sync、多 workload、部分 unsync。
- 重复 source AlreadyExists。
- 旧 Sync 恢复为可查询、可删除的 session。
- status 展示多个 sync 与健康。

### 阶段 C：Connection 图删除与恢复

- Proxy/SOCKS/Route/RootDataPlane Adapter。
- disconnect/quit/uninstall 图删除。
- CleanupPending、错误传播和重试。
- CurrentConnectionID 持久化。
- 删除准入、并发控制与 daemon 重启恢复。

### 阶段 D：只读查询、日志与临时文件

- status 查询不触发恢复。
- logs/route search 不启动 daemon。
- LogReader 共用。
- alias-only inline、status 内存读取、临时文件引用与清理。
- alias remote 来源优先级修复。

### 阶段 E：前台资源与最终收敛

- run/ssh/proxy-out/mcp ProcessSession 接线。
- Docker 外部引用与 `--rm` 边界。
- 隐藏 server/tunnel/node-agent 职责不变。
- 删除完全被替代的旧清理路径，避免双套逻辑。
- 完整文档和端到端验收。

## 19. 测试设计

所有非 `integration` 测试使用临时 HOME、显式 dummy kubeconfig、`httptest`、fake clientset 和
`net.Pipe`，不得访问 ambient 集群。

### 19.1 图与 Store

- 循环依赖、重复 ID、悬空 Owner 被拒绝。
- 共享 Requires 不级联删除 TrafficManager。
- 每个写盘/rename 边界注入故障。
- Store 损坏只报告，不破坏性清理。
- v1 迁移保留 RequestRaw、OwnerID、SOCKS 和 Sync 映射。

### 19.2 崩溃一致性

分别模拟：

```text
Creating 写盘后、实际创建前
实际创建后、Active 写盘前
Deleting 写盘后、实际删除前
实际删除后、Removed 写盘前
```

恢复后不得出现重复 clone、重复 TUN、重复 listener 或丢失 CleanupPending。

### 19.3 Sync 完整故事

```text
connect
→ sync A
→ sync B
→ status 同时显示 A/B
→ unsync A
→ A route/clone 删除，B 不受影响
→ daemon restart
→ B 至少以 Active/Unhealthy 保留并可删除；若存在未完成清理则为 CleanupPending
→ disconnect
→ 剩余子资源按依赖顺序处理
```

### 19.4 并发与多用户

- disconnect 与 sync 并发不得产生孤儿。
- 不同 Connection 可并行。
- 用户 A leave 不影响 B。
- reset/uninstall 的共享影响范围明确。
- fake clientset 不断言其不模拟的 ResourceVersion 冲突次数。

### 19.5 只读与安全

- status/connection list/logs/route search 不创建、修复或删除资源，不写 Store。
- logs 一份缺失时另一份仍可读。
- alias 文件 0600，status 不创建临时文件。
- 输出不包含 inline kubeconfig、token 或私钥。
- Ctrl-C 保持 130，清理失败不被隐藏。

### 19.6 真实集群验收

在带 `integration` tag 的环境中覆盖多 connection、多 sync、daemon 重启、root 异常、断网和部分清理失败。
验证集群中无失去所有权的 clone/route，并确认共享 manager 不被普通 disconnect 删除。

## 20. 文档组织

实施时新增主架构文档：

```text
docs/57-resource-lifecycle.md
```

并同步更新：

- `docs/02-dual-daemon.md`
- `docs/04-connection-id.md`
- `docs/10-handler-architecture.md`
- `docs/12-session-lifecycle.md`
- `docs/13-logging-architecture.md`
- `docs/14-rpc-daemon-mapping.md`
- `docs/26-sync-mode.md`
- `docs/31-exit-codes.md`
- `docs/36-workload-restore.md`
- `docs/37-uninstall-cleanup.md`
- `docs/39-config-alias.md`
- `docs/README.md`

`2026-12-03-alias-only-inline-kubeconfig-design.md` 保留历史记录，但标记为已并入本设计，不单独实施。

## 21. 最终验收标准

最终架构契约见 [57-resource-lifecycle.md](../../57-resource-lifecycle.md)。无集群完整故事为
`TestResourceLifecycleFullStory`；真实集群入口为 integration 标签下的
`TestResourceLifecycleClusterAcceptance`。真实集群用例未实际运行时不得将本设计标为全部验收通过；
测试 skip 不构成验收证据。

- 所有目标资源都有身份、Owner、Requires、作用域和恢复策略。
- Connection 支持多个 SyncSession，无静默覆盖。
- 部分清理失败可查询、可重试，不假成功、不丢记录。
- user/root daemon 重启后不丢失集群资源清理所有权。
- CurrentConnectionID 跨重启稳定。
- status/connection list/logs/route search 不创建或修复资源。
- 现有主命令和参数保持不变，无通用 resource CLI。
- 不重写 gVisor、DHCP、Envoy、Syncthing，不侵入 manager/node-agent 内部 reconcile。
- 无集群测试、integration 编译、真实集群端到端测试、build 和 vet 全部通过。
