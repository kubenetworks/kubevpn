# Unified Resource Lifecycle Management Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在不新增通用 resource CLI、不重写底层网络和集群控制器的前提下，为 KubeVPN 本地与集群资源建立统一身份、依赖、状态、持久化、级联删除、失败重试和恢复体系。

**Architecture:** user daemon 中的 ResourceManager 通过 ResourceGraph 和 Adapter 协调现有 handler、root RPC 与 Kubernetes API。Schema v2 Store 只保存生命周期元数据与版本化 DomainPayload；root daemon 和 Kubernetes 继续分别拥有真实数据面与集群对象。

**Tech Stack:** Go 1.26+、Cobra、gRPC、client-go/fake clientset、httptest、errgroup、Syncthing、lumberjack、既有 protobuf/make gen。

## Global Constraints

- 主 spec：`docs/superpowers/specs/2026-12-03-resource-lifecycle-design.md`，所有阶段引用同一类型与状态语义。
- 保留现有主命令名称和参数，不新增 `resource list/get/delete`。
- 不改变 user/root daemon 权限分工，不让 root 写用户 Store。
- 不重写 gVisor、DHCP、Envoy、Syncthing、TUN 或 SSH 协议实现。
- 不侵入 manager/node-agent 内部 attachment、DHCP lease、Envoy 子进程 reconcile。
- Connection 1:N SyncSession；重复 source sync 返回 AlreadyExists=53。
- 清理失败使用 CleanupFailed=92 并保留 CleanupPending；父资源删除冲突使用 ResourceConflict=54。
- Store 仅 user daemon 单写，0600、fsync、原子 rename；不完整数据禁止破坏性 orphan reconcile。
- `Observe` 与 status/connection list/logs/route search 不创建、修复或删除资源，不写 Store。
- 非 `integration` 测试使用临时 HOME、显式 dummy kubeconfig、httptest、fake clientset 或 net.Pipe，禁止 ambient 集群。
- 真实集群测试只放 `//go:build integration` 文件；real-TUN 测试使用 `tun` tag。
- 错误小写、无尾随标点，使用 `%w`、`errors.Is/As`；日志使用 `plog` alias。
- 不手工编辑 `*.pb.go`；additive proto 字段通过 `make gen` 生成。
- 文件重命名使用 `git mv`；每任务独立提交，不混入其他阶段文件；提交信息末尾添加 `Co-Authored-By: Kimi <noreply@anthropic.com>`。
- 每任务先写失败测试，再做最小实现；提交前运行该任务指定验证命令。
- CGO_ENABLED=0，不能依赖 race detector；并发测试验证状态、退出和无死锁。

## File Structure

| 路径 | 责任 |
|---|---|
| `pkg/lifecycle/types.go` | ResourceKey、ResourceRecord、Phase、Health、RecoveryPolicy、Observation |
| `pkg/lifecycle/graph.go` | Owner/Requires 校验、反向依赖删除顺序、共享依赖保护 |
| `pkg/lifecycle/manager.go` | Ensure/Delete/Observe/Recover、准入、ResourceKey 锁、CleanupPending |
| `pkg/lifecycle/errors.go` | OperationError、ErrParentDeleting、ErrResourceConflict、ErrAlreadyExists |
| `pkg/daemon/lifecyclestore/file.go` | Schema v2 单写 Store、快照、0600 原子替换 |
| `pkg/daemon/lifecyclestore/legacy.go` | v1 DTO、备份、无损迁移、只读 v1/v2 加载 |
| `pkg/daemon/resourceadapter/` | Sync、Proxy、SOCKS、Route、RootDataPlane、TrafficManager、TempFile Adapter |
| `pkg/daemon/action/` | ConnectionAdapter、RPC 接线、真实运行时 registry 与恢复 |
| `pkg/daemon/logfile/` | CLI/RPC 共用只读 LogReader |
| `cmd/kubevpn/cmds/` | 现有命令接线；不增加通用资源命令 |
| `docs/57-resource-lifecycle.md` | 最终架构文档 |

## Phase Plans

按计划顺序执行，不得跳过依赖：

1. [Phase A — Model, Store and Fault Injection](2026-12-03-resource-lifecycle-phase-a.md)
   - 交付统一类型、图、Schema v2 Store、v1 迁移、Manager 与崩溃测试；不改变用户命令行为。
2. [Phase B — SyncSession Collection](2026-12-03-resource-lifecycle-phase-b.md)
   - 交付 Connection 1:N SyncSession、多次/多 workload sync、部分 unsync 和恢复元数据。
3. [Phase C — Connection Graph and Recovery](2026-12-03-resource-lifecycle-phase-c.md)
   - 交付完整图删除、CleanupPending、CurrentConnectionID、quit/uninstall 与重启恢复。
4. [Phase D — Read-only Queries, Logs and Alias](2026-12-03-resource-lifecycle-phase-d.md)
   - 交付只读 status/list/logs/route search、共享 LogReader、alias-only inline 和临时文件边界。
5. [Phase E — Process Resources and Final Convergence](2026-12-03-resource-lifecycle-phase-e.md)
   - 交付前台 ProcessSession、临时文件回收、旧路径移除、文档和真实集群验收。

## Spec Coverage Map

| 主 spec 章节 | 实施任务 |
|---|---|
| 资源模型、图、状态机、Adapter（§5-10） | Phase A Task 1、Task 3 |
| 级联删除与 CleanupPending（§11） | Phase A Task 3、Phase C Task 9 |
| Store、迁移、并发、恢复（§12-14） | Phase A Task 2/4、Phase C Task 10/11 |
| Sync 集合与恢复（§8、§15） | Phase B Task 5-7 |
| 现有 CLI、Status、Logs、Quit、Uninstall（§15-16） | Phase C Task 9/10、Phase D Task 12/13 |
| Alias 与临时文件（§15） | Phase D Task 14/15、Phase E Task 17 |
| ProcessSession 与最终收敛（§15、§17-18） | Phase E Task 16-18 |
| 测试和文档（§19-21） | 各任务测试、Phase E Task 18 |

## Cross-Phase Interfaces

以下签名由 Phase A 定义，后续阶段不得改名；需要扩展时新增方法或字段，不替换语义：

```go
type Adapter interface {
    Ensure(context.Context, *ResourceRecord) (Observation, error)
    Delete(context.Context, *ResourceRecord) error
    Observe(context.Context, *ResourceRecord) (Observation, error)
}

type Store interface {
    Snapshot() State
    Update(func(*State) error) error
}

type ManagerAPI interface {
    Ensure(context.Context, ResourceRecord) (Observation, error)
    EnsureGraph(context.Context, []ResourceRecord) error
    Delete(context.Context, ResourceKey) error
    Observe(context.Context, ResourceKey) (Observation, error)
    Recover(context.Context) error
    SetCurrentConnection(string) error
    Snapshot() State
}
```

`ResourceRecord.DomainRef` 使用 `Type`、`Version`、`Payload json.RawMessage`；领域 JSON 必须版本化。
`Observation` 是只读结果；调用 Observe 不得触发 Store.Update。

## Verification Loop

每个提交至少运行：

```bash
go build ./...
go test ./pkg/lifecycle ./pkg/daemon/lifecyclestore ./pkg/daemon/resourceadapter ./pkg/daemon/action ./cmd/kubevpn/cmds
go vet ./pkg/...
```

每个阶段结束运行：

```bash
go test ./pkg/... ./cmd/kubevpn/cmds
make ut-compile
```

Phase E 最终运行：

```bash
make ut
# 仅在有 CAP_NET_ADMIN 的环境按需执行：
sudo -E env PATH="$PATH" make ut-tun
```

## Completion Gate

只有五个阶段全部完成，才将生命周期框架视为启用完成。中间阶段不得同时保留两条会自动清理同一对象的生产路径；临时兼容代码必须有对应删除任务和测试。
