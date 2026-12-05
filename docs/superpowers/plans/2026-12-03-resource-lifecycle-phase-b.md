# Resource Lifecycle Phase B — SyncSession Collection Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 将单指针 Sync 改为 Connection 1:N SyncSession，使多次 sync、多 workload sync、部分 unsync、状态展示和重启后的删除所有权都符合主 spec。

**Architecture:** 每个 source workload 对应独立 ResourceRecord、handler.SyncOptions、SyncRoute 与 SyncClone。ResourceManager 负责身份、准入和重试，SyncAdapter 通过 Hooks 调用现有 syncworkload.Runtime；真实 runtime 不在本阶段重写。

**Tech Stack:** Go、ResourceManager、fake clientset、httptest、现有 handler.SyncOptions 与 daemon gRPC。

## Global Constraints

继承总览全部约束。必须先完成 Phase A。重复 source 返回 AlreadyExists=53；一次请求中已成功的其他 session 不回滚。非 integration 测试禁止真实集群。

---

### Task 5: Replace Single Sync Pointer with Session Collection

**Files:**
- Modify: `pkg/handler/connect.go:90-105,243-255`
- Modify: `pkg/handler/connection.go:30-41,61-75`
- Modify: `pkg/handler/data_session.go`
- Modify: `pkg/daemon/action/status.go:230-270`
- Modify: `pkg/daemon/action/connection_record.go`
- Modify: `pkg/daemon/action/connection_characterization_test.go`
- Create: `pkg/handler/sync_sessions_test.go`

**Interfaces:**
- Produces: `GetSyncSessions() map[string]*SyncOptions`、`SetSyncSession`、`RemoveSyncSession`、`SessionStatus.Syncs []SyncStatus`。

- [ ] **Step 1: Write failing collection/status test**

```go
package handler

import (
    "context"
    "testing"
)
func TestControlSessionTracksIndependentSyncSessions(t *testing.T){
    c:=&ConnectOptions{}
    a:=&SyncOptions{Workloads:[]string{"deployments/a"},TargetWorkloadNames:map[string]string{"deployments/a":"deployments/a-sync-a"}}
    b:=&SyncOptions{Workloads:[]string{"deployments/b"},TargetWorkloadNames:map[string]string{"deployments/b":"deployments/b-sync-b"}}
    c.SetSyncSession("session-a",a);c.SetSyncSession("session-b",b)
    c.RemoveSyncSession("session-a")
    sessions:=c.GetSyncSessions()
    if len(sessions)!=1||sessions["session-b"]!=b{t.Fatalf("sessions=%v",sessions)}
    snapshot,err:=c.StatusSnapshot(context.Background());if err!=nil{t.Fatal(err)}
    if len(snapshot.Syncs)!=1||snapshot.Syncs[0].Workloads[0]!="deployments/b"{t.Fatalf("syncs=%+v",snapshot.Syncs)}
}
```

- [ ] **Step 2: Confirm failure**

Run: `go test ./pkg/handler -run TestControlSessionTracksIndependentSyncSessions -v`
Expected: FAIL because collection methods and `SessionStatus.Syncs` 不存在。

- [ ] **Step 3: Implement collection with deterministic snapshots**

在 `ConnectOptions` 保留 `syncMu`，将 `Sync *SyncOptions` 改为 `SyncSessions map[string]*SyncOptions`。`DataSession` 返回空 map。

```go
func (c *ConnectOptions) GetSyncSessions() map[string]*SyncOptions {
    c.syncMu.RLock();defer c.syncMu.RUnlock()
    out:=make(map[string]*SyncOptions,len(c.SyncSessions))
    for id,opts:=range c.SyncSessions{out[id]=opts}
    return out
}
func (c *ConnectOptions) SetSyncSession(id string,opts *SyncOptions){
    c.syncMu.Lock();defer c.syncMu.Unlock()
    if c.SyncSessions==nil{c.SyncSessions=map[string]*SyncOptions{}}
    c.SyncSessions[id]=opts
}
func (c *ConnectOptions) RemoveSyncSession(id string){c.syncMu.Lock();defer c.syncMu.Unlock();delete(c.SyncSessions,id)}
```

`ProxyController` 使用 `SetSyncSession/RemoveSyncSession`；共享 `Connection` 使用 `GetSyncSessions`。`SessionStatus` 以 `Syncs []SyncStatus` 替代单 `Sync`。
`connectionRecord` 保留旧 `Sync *syncRecord` 供迁移，并新增 `SyncSessions []*syncRecord`；`recordConnection` 按 session ID 排序写入全部 session，避免旧 persistence 在 Phase C 接管前丢数据。旧 `LoadFromConfig` 不自行重启这些 session，统一由 Schema v2 恢复。
`StatusSnapshot` 按 session ID 排序，为每个 opts 构造独立 `SyncStatus`，深拷贝 `Workloads`、`Headers`、`TargetWorkloadNames`。
机械更新 mockConnection 和现有测试：单 session 测试调用 `SetSyncSession("test",opts)`；断言遍历 `GetSyncSessions()`，不得保留 GetSync/SetSync 包装层。

- [ ] **Step 4: Update daemon status rendering and run**

`buildProxyAndSyncStatus` 遍历 `SessionStatus.Syncs`，每个 SyncStatus 生成一个 `rpc.Sync`，保留既有 workload→clone 映射和 GUI 地址。
Run: `go test ./pkg/handler ./pkg/daemon/action -run 'Sync|Status' -v`
Expected: PASS；DataSession 始终返回空集合。

- [ ] **Step 5: Build and commit**

Run: `go build ./...`

```bash
git add pkg/handler pkg/daemon/action
git commit -m "refactor: track independent sync sessions per connection"
```

---

### Task 6: SyncAdapter and Multi-resource Sync/Unsync RPC

**Files:**
- Create: `pkg/daemon/resourceadapter/sync.go`
- Create: `pkg/daemon/resourceadapter/sync_integration_test.go`
- Modify: `pkg/daemon/action/sync.go:28-153`
- Modify: `pkg/daemon/action/unsync.go`
- Modify: `pkg/daemon/action/server.go:15-45`

**Interfaces:**
- Consumes: Phase A Manager、Task 5 collection。
- Produces: `SyncHooks`、`SyncAdapter`、daemon action 的 session key 解析与逐资源错误聚合。

- [ ] **Step 1: Write failing multi-phase integration test**

测试使用真实 Manager、真实 ConnectOptions session collection、fake clientset ConfigMap 和可记录 route/clone/worker 事件的 SyncHooks。不得只测一个 map helper。

```go
func TestSyncLifecycleMultipleSourcesAndPartialUnsync(t *testing.T){
    env:=newSyncLifecycleTestEnv(t)
    env.sync(t,"deployments/a");env.sync(t,"deployments/b")
    if got:=env.sessionCount();got!=2{t.Fatalf("sessions=%d",got)}
    if err:=env.syncAgain("deployments/a");!errors.Is(err,lifecycle.ErrAlreadyExists){t.Fatalf("duplicate sync must conflict: %v",err)}
    env.unsync(t,"deployments/a")
    if got:=env.sessionCount();got!=1{t.Fatalf("remaining=%d",got)}
    events:=env.Events()
    assertEventOrder(t,events,"leave:deployments/a","delete:deployments/a-sync-a","stop:session-a")
    assertNoEventForSource(t,events,"deployments/b")
    if err:=env.syncAgain("deployments/a");err!=nil{t.Fatalf("sync after successful unsync: %v",err)}
}
```

`TestSyncPartialFailureKeepsEarlierSession`：A Ensure 成功、B 返回含 clone ObjectRef 的错误，断言 A Active、B CleanupPending、RPC 返回错误。

- [ ] **Step 2: Confirm integration test fails**

Run: `go test ./pkg/daemon/resourceadapter -run 'TestSyncLifecycle|TestSyncPartialFailure' -v`
Expected: FAIL because SyncHooks/SyncAdapter 未定义。

- [ ] **Step 3: Implement SyncAdapter with explicit Hooks**

```go
package resourceadapter

type SyncHooks struct {
    ResolveSource func(context.Context,string)(canonical,uid string,err error)
    EnsureClone func(context.Context,*lifecycle.ResourceRecord)(lifecycle.Observation,error)
    EnsureRoute func(context.Context,*lifecycle.ResourceRecord)error
    DeleteRoute func(context.Context,*lifecycle.ResourceRecord)error
    DeleteClone func(context.Context,*lifecycle.ResourceRecord)error
    StopWorkers func(context.Context,*lifecycle.ResourceRecord)error
    Observe func(context.Context,*lifecycle.ResourceRecord)(lifecycle.Observation,error)
}
type SyncAdapter struct{Hooks SyncHooks}
func (a SyncAdapter)Ensure(ctx context.Context,r *lifecycle.ResourceRecord)(lifecycle.Observation,error){
    payload:=lifecyclestore.SyncPayload{};if err:=json.Unmarshal(r.DomainRef.Payload,&payload);err!=nil{return lifecycle.Observation{},err}
    if payload.SourceUID==""{return lifecycle.Observation{},errors.New("sync source UID is required")}
    return lifecycle.Observation{Health:lifecycle.HealthUnknown},nil
}
func (a SyncAdapter)Delete(ctx context.Context,r *lifecycle.ResourceRecord)error{return a.Hooks.StopWorkers(ctx,r)}
func (a SyncAdapter)Observe(ctx context.Context,r *lifecycle.ResourceRecord)(lifecycle.Observation,error){return a.Hooks.Observe(ctx,r)}
```

`SyncAdapter` 的 Delete 仅服务 SyncSession 记录；SyncRoute/SyncClone 使用以下独立 Adapter：

```go
type SyncCloneAdapter struct{Hooks SyncHooks}
func (a SyncCloneAdapter)Ensure(ctx context.Context,r *lifecycle.ResourceRecord)(lifecycle.Observation,error){return a.Hooks.EnsureClone(ctx,r)}
func (a SyncCloneAdapter)Delete(ctx context.Context,r *lifecycle.ResourceRecord)error{return a.Hooks.DeleteClone(ctx,r)}
func (a SyncCloneAdapter)Observe(ctx context.Context,r *lifecycle.ResourceRecord)(lifecycle.Observation,error){return a.Hooks.Observe(ctx,r)}
type SyncRouteAdapter struct{Hooks SyncHooks}
func (a SyncRouteAdapter)Ensure(ctx context.Context,r *lifecycle.ResourceRecord)(lifecycle.Observation,error){return lifecycle.Observation{Health:lifecycle.HealthHealthy},a.Hooks.EnsureRoute(ctx,r)}
func (a SyncRouteAdapter)Delete(ctx context.Context,r *lifecycle.ResourceRecord)error{return a.Hooks.DeleteRoute(ctx,r)}
func (a SyncRouteAdapter)Observe(ctx context.Context,r *lifecycle.ResourceRecord)(lifecycle.Observation,error){return a.Hooks.Observe(ctx,r)}
```

所有 NotFound 由实现转为 nil。Action 在 Manager.EnsureGraph 前检查已有 Active session：OperationID 不同则返回 `ErrAlreadyExists`；同一 OperationID 重试继续 EnsureGraph。

- [ ] **Step 4: Rewire Sync RPC one source at a time**

在 `Server` 增加 `resources *lifecycle.Manager`。`Sync` 仍先复用现有 Connect stream，随后：

```go
for _,workload:=range req.Workloads{
    canonical,uid,err:=hooks.ResolveSource(session.Ctx,workload)
    if err!=nil{errs=append(errs,err);continue}
    sessionID:=lifecycle.StableID(connectionID,canonical)
    if uid==""{errs=append(errs,fmt.Errorf("resolve uid for %s",workload));continue}
    payload:=lifecyclestore.SyncPayload{SessionID:sessionID,Source:canonical,SourceUID:uid,WorkloadNamespace:req.Namespace,LocalDir:req.LocalDir,RemoteDir:req.RemoteDir}
    sessionKey:=lifecycle.ResourceKey{Kind:lifecycle.KindSyncSession,ID:sessionID}
    if existing:=svr.resources.Snapshot().Resources[sessionKey];existing!=nil{
        var previous lifecyclestore.SyncPayload
        if err:=json.Unmarshal(existing.DomainRef.Payload,&previous);err!=nil{errs=append(errs,err);continue}
        if previous.SourceUID!=uid{errs=append(errs,lifecycle.ErrResourceConflict);continue}
        if existing.Phase==lifecycle.PhaseActive{errs=append(errs,lifecycle.ErrAlreadyExists);continue}
    }
    raw,_:=json.Marshal(payload)
    domain:=lifecycle.DomainRef{Type:"sync",Version:1,Payload:raw}
    sessionRecord:=lifecycle.ResourceRecord{Key:sessionKey,Scope:lifecycle.ScopeDaemon,Owner:&connectionKey,Phase:lifecycle.PhaseCreating,RecoveryPolicy:lifecycle.ObserveOnly,DomainRef:domain}
    cloneKey:=lifecycle.ResourceKey{Kind:lifecycle.KindSyncClone,ID:sessionID}
    routeKey:=lifecycle.ResourceKey{Kind:lifecycle.KindSyncRoute,ID:sessionID}
    cloneRecord:=lifecycle.ResourceRecord{Key:cloneKey,Scope:lifecycle.ScopeCluster,Owner:&sessionKey,Phase:lifecycle.PhaseCreating,RecoveryPolicy:lifecycle.ObserveOnly,DomainRef:domain}
    routeRecord:=lifecycle.ResourceRecord{Key:routeKey,Scope:lifecycle.ScopeCluster,Owner:&sessionKey,Requires:[]lifecycle.ResourceKey{dataPlaneKey,trafficManagerKey,cloneKey},Phase:lifecycle.PhaseCreating,RecoveryPolicy:lifecycle.ObserveOnly,DomainRef:domain}
    err=svr.resources.EnsureGraph(session.Ctx,[]lifecycle.ResourceRecord{sessionRecord,cloneRecord,routeRecord})
    if err!=nil{errs=append(errs,err)}
}
return errors.Join(errs...)
```

Connection、DataPlaneRef、TrafficManager 的 key 使用建立连接时返回的 ConnectionID 和已解析 manager namespace；它们在 EnsureGraph 前必须已存在。每次成功将对应 `handler.SyncOptions` 注册到 `ConnectOptions`，失败只保留该 source 的 CleanupPending。

`Unsync` 遍历请求 workload，同时支持 source 和 clone 名，定位 session 后调用 `resources.Delete(sessionKey)`；仅成功删除后 `RemoveSyncSession`。多个错误使用 `errors.Join`，未选中的 session 不调用 Cleanup。

- [ ] **Step 5: Run integration tests and commit**

Run: `go test ./pkg/daemon/resourceadapter ./pkg/daemon/action ./pkg/handler -run 'Sync|Unsync' -v && go build ./...`
Expected: PASS；A/B 互不覆盖，B 失败不撤销 A。

```bash
git add pkg/daemon/resourceadapter pkg/daemon/action pkg/handler
git commit -m "feat: manage sync workloads as independent resources"
```

---

### Task 7: Sync Recovery, Crash Retry and Real Runtime Integration

**Files:**
- Create: `pkg/daemon/action/sync_recovery_integration_test.go`
- Modify: `pkg/daemon/action/persistence.go`
- Modify: `pkg/daemon/action/connection.go:45-55`
- Modify: `pkg/handler/internal/syncworkload/runtime.go:185-230`
- Modify: `pkg/handler/sync_cleanup_test.go`

**Interfaces:**
- Produces: SyncSession 恢复 ObserveOnly、所有 session 的临时全量清理路径，直到 Phase C 被图删除替换。

- [ ] **Step 1: Write failing restart and cleanup-order stories**

```go
func TestSyncRecoveryRetainsCloneDeletionOwnership(t *testing.T){
    env:=newSyncLifecycleTestEnv(t)
    env.sync(t,"deployments/a");env.sync(t,"deployments/b")
    env.RestartUserDaemonWithoutRunningSyncthing()
    if got:=env.sessionCount();got!=2{t.Fatalf("restored sessions=%d",got)}
    status:=env.SyncResourceStates()
    for _,state:=range status{if state.Health!=lifecycle.HealthUnhealthy||state.Phase!=lifecycle.PhaseActive{t.Fatalf("state=%+v",state)}}
    env.unsync(t,"deployments/a")
    if env.sessionCount()!=1{t.Fatal("partial recovery cleanup removed wrong session")}
}
```

另写 `TestRuntimeCleanupSelectedSessionStopsOnlyItsWorkers`，使用两个独立 Runtime，每个 Runtime 一个 source；断言旧的全局 Stop 不再被其他 session 共享调用。

- [ ] **Step 2: Confirm tests fail**

Run: `go test ./pkg/daemon/action -run TestSyncRecovery -v`
Expected: FAIL，因为当前 replay 只恢复 Connection。

- [ ] **Step 3: Restore metadata before runtime and preserve cleanup order**

`RestoreAndReconcile` 完整加载 Schema v2 后先重建 SyncOptions 元数据和 source→clone 映射，再 Observe clone/route；首阶段不启动 Syncthing。Clone 存在、worker 未运行时 HealthUnhealthy，PhaseActive。
`cleanupConnection` 临时遍历全部 session ID 并逐个 Cleanup，按 source 聚合错误；Phase C 会删除这段临时遍历并改调 DeleteGraph。

```go
for id,sync:=range pc.GetSyncSessions(){
    if err:=sync.Cleanup(ctx);err!=nil{errs=append(errs,fmt.Errorf("cleanup sync %s: %w",id,err));continue}
    pc.RemoveSyncSession(id)
}
```

`Runtime.Cleanup` 保留 route→clone→Stop 的顺序，但只处理所属 session 的 workload；不得清除其他 session 的 TargetWorkloadNames 或 rollback。

- [ ] **Step 4: Run crash matrix and no-cluster suite**

在恢复测试中注入 EnsureClone 后崩溃、EnsureRoute 后崩溃、DeleteRoute 后崩溃、DeleteClone 后崩溃。重启后分别断言：无重复 clone、route 可重试、NotFound 收敛、其他 session 不变。
Run: `go test ./pkg/daemon/action ./pkg/daemon/resourceadapter ./pkg/handler -run 'Sync|Recovery|Cleanup' -count=1 -v`
Expected: PASS。

- [ ] **Step 5: Run phase gate and commit**

Run: `go build ./... && go vet ./pkg/... && go test ./pkg/... && make ut-compile`

```bash
git add pkg/daemon/action pkg/daemon/resourceadapter pkg/handler
git commit -m "feat: restore sync cleanup ownership across daemon restarts"
```
