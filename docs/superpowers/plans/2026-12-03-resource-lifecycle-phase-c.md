# Resource Lifecycle Phase C — Connection Graph and Recovery Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 将 connect/disconnect/quit/uninstall 接入统一资源图，确保子资源先于数据面清理、失败保留 CleanupPending、CurrentConnectionID 持久化，并在 daemon 重启后恢复。

**Architecture:** ConnectionAdapter 复用现有 control-plane connect/cleanup，RootDataPlaneAdapter 通过 RPC 管理 DataSession。ResourceManager 按 Owner/Requires 图决定顺序，运行时 registry 只保存真实 session，不再是清理完成与否的唯一记录。

**Tech Stack:** Go、gRPC、client-go、现有 handler cleanup、ResourceManager、fake clientset、net.Pipe。

## Global Constraints

继承总览约束，先完成 Phase A/B。普通 disconnect 不删除共享 TrafficManager。DataPlane 是失败子资源重试依赖时必须保留。Store 不完整时禁止 orphan 删除。

---

### Task 8: Propagate Cleanup Errors and Add Domain Adapters

**Files:**
- Modify: `pkg/handler/session_base.go:57-85`
- Modify: `pkg/handler/cleaner.go`
- Modify: `pkg/handler/data_session.go:130-150`
- Modify: `pkg/handler/connection.go`
- Modify: `pkg/daemon/action/connection.go`
- Create: `pkg/daemon/resourceadapter/connection_children.go`
- Create: `pkg/daemon/resourceadapter/connection_children_test.go`

**Interfaces:**
- Produces: `Connection.Cleanup(context.Context) error`、Proxy/SOCKS/Route/RootDataPlane Adapter。

- [ ] **Step 1: Write failing cleanup-error and adapter-order tests**

```go
func TestCleanupConnectionReturnsSyncAndControlErrors(t *testing.T){
    syncErr:=errors.New("sync cleanup")
    controlErr:=errors.New("control cleanup")
    conn:=newFakeProxyController(syncErr,controlErr)
    err:=cleanupConnection(context.Background(),conn)
    if !errors.Is(err,syncErr)||!errors.Is(err,controlErr){t.Fatalf("joined error=%v",err)}
}
func TestDataPlaneAdapterDeletesByConnectionID(t *testing.T){
    client:=&recordingDaemonClient{}
    adapter:=resourceadapter.RootDataPlane{Client:client}
    record:=lifecycle.ResourceRecord{Key:lifecycle.ResourceKey{Kind:lifecycle.KindDataPlane,ID:"conn-a"}}
    if err:=adapter.Delete(context.Background(),&record);err!=nil{t.Fatal(err)}
    if client.disconnectID!="conn-a"{t.Fatalf("id=%q",client.disconnectID)}
}
```

- [ ] **Step 2: Confirm failure**

Run: `go test ./pkg/daemon/action ./pkg/daemon/resourceadapter -run 'TestCleanupConnection|TestDataPlaneAdapter' -v`
Expected: FAIL，因为 Cleanup 无返回值且 RootDataPlane 未定义。

- [ ] **Step 3: Return cleanup errors without changing retry gate**

```go
func (sb *SessionBase) cleanup(logCtx context.Context, cleanupFn func(context.Context) error) error {
    sb.cleanupMu.Lock();defer sb.cleanupMu.Unlock()
    if sb.cleanedUp{return nil}
    sb.configMapStoreMu.Lock();store:=sb.configMapStore;sb.configMapStoreMu.Unlock()
    if store!=nil{store.Stop()}
    ctx,cancel:=context.WithTimeout(context.Background(),10*time.Second);defer cancel()
    if err:=cleanupFn(ctx);err!=nil{plog.G(logCtx).Warnf("Cleanup incomplete, will retry on next call: %v",err);return err}
    sb.cleanedUp=true
    return nil
}
func (c *ConnectOptions) Cleanup(ctx context.Context) error {
    if c==nil{return nil}
    return c.SessionBase.cleanup(ctx,func(cleanupCtx context.Context)error{return c.cleanupControlPlane(ctx,cleanupCtx)})
}
```

DataSession.Cleanup 同样返回 `SessionBase.cleanup` 的错误。`cleanupConnection` 使用 `errors.Join(syncCleanupErr,conn.Cleanup(ctx))`，不再 `_ =`。更新所有 compile-time mock 和 characterization test。

- [ ] **Step 4: Implement child Adapters**

`connection_children.go` 定义：

```go
type ProxyAttachment struct{Leave func(context.Context,*lifecycle.ResourceRecord)error;ObserveFunc func(context.Context,*lifecycle.ResourceRecord)(lifecycle.Observation,error)}
type ManagedSOCKS struct{Stop func(context.Context,*lifecycle.ResourceRecord)error;ObserveFunc func(context.Context,*lifecycle.ResourceRecord)(lifecycle.Observation,error)}
type Route struct{Apply func(context.Context,*lifecycle.ResourceRecord)error;Remove func(context.Context,*lifecycle.ResourceRecord)error}
type RootDataPlane struct{Client rpc.DaemonClient}
```

RootDataPlane.Delete 打开 `Client.Disconnect(ctx)`，发送 `DisconnectRequest{ConnectionID:ptr.To(record.Key.ID),All:ptr.To(false)}`，消费到 EOF；ConnectionNotFound/NotFound 返回 nil，其他错误 `%w` 保留。每个 Adapter 的 Observe 不调用 Ensure/Delete。

- [ ] **Step 5: Run tests and commit**

Run: `go test ./pkg/handler ./pkg/daemon/action ./pkg/daemon/resourceadapter -run 'Cleanup|Adapter' -v && go build ./...`

```bash
git add pkg/handler pkg/daemon/action pkg/daemon/resourceadapter
git commit -m "feat: expose cleanup failures through lifecycle adapters"
```

---

### Task 9: ConnectionAdapter and Dependency-aware Disconnect

**Files:**
- Create: `pkg/daemon/action/connection_adapter.go`
- Modify: `pkg/daemon/action/connect_elevate.go`
- Modify: `pkg/daemon/action/disconnect.go`
- Modify: `pkg/daemon/action/server.go`
- Create: `pkg/daemon/action/disconnect_graph_integration_test.go`

**Interfaces:**
- Produces: ConnectionAdapter、生产 Manager 注册表、DeleteGraph disconnect。

- [ ] **Step 1: Write failing full-order integration test**

```go
func TestDisconnectGraphUsesDependencyOrderAndRetries(t *testing.T){
    env:=newConnectedSyncEnv(t,"conn-a")
    env.Adapters.SetDeleteError(lifecycle.KindSyncClone,errors.New("injected clone delete"))
    err:=env.Disconnect("conn-a")
    if err==nil{t.Fatal("missing partial cleanup error")}
    env.AssertEvents("leave-proxy","leave-sync-route","delete-sync-clone","stop-socks","disconnect-data-plane")
    if env.ResourcePhase(lifecycle.KindConnection,"conn-a")!=lifecycle.PhaseCleanupPending{t.Fatal("connection record lost")}
    env.Adapters.SetDeleteError(lifecycle.KindSyncClone,nil)
    if err:=env.Disconnect("conn-a");err!=nil{t.Fatal(err)}
    if env.ConnectionExists("conn-a"){t.Fatal("retry did not finish")}
}
func TestDisconnectKeepsDataPlaneWhenRouteCleanupFails(t *testing.T){
    env:=newConnectedSyncEnv(t,"conn-b")
    env.Adapters.SetDeleteError(lifecycle.KindSyncRoute,errors.New("manager unavailable"))
    if err:=env.Disconnect("conn-b");err==nil{t.Fatal("missing error")}
    env.AssertNotEvent("disconnect-data-plane")
    if env.ResourcePhase(lifecycle.KindDataPlane,"conn-b")!=lifecycle.PhaseActive{t.Fatal("required data plane removed")}
}
```

测试环境使用真实 Manager、Store、ConnectOptions registry、fake root RPC 和 fake Kubernetes 对象，不只调用排序 helper。

- [ ] **Step 2: Confirm tests fail**

Run: `go test ./pkg/daemon/action -run TestDisconnectGraph -v`
Expected: FAIL，因为生产 disconnect 尚未通过 Manager。

- [ ] **Step 3: Wrap existing Connect as ConnectionAdapter.Ensure**

ConnectionAdapter.Ensure 调用现有 `redirectConnectToSudoDaemon` 的 control/root 建立流程，返回 ConnectionID、TUN/SSH 观察信息。将现有函数拆成可复用的 `ensureControlSession` 与 `publishControlSession`，保持 OwnerID/ConnectionID 生成、ManagerNamespace lock-step 和 root idempotency 不变。
在 Server 初始化时注册全部 Adapter，Store 使用 `lifecyclestore.OpenWithMigration(config.GetLifecycleStorePath(),config.GetDBPath())`。Root Server (`IsSudo=true`) 不打开或迁移用户 Store。

- [ ] **Step 4: Replace disconnect orchestration with graph deletion**

User daemon Disconnect：

```go
targets,err:=svr.disconnectTargets(req)
if err!=nil{return err}
var errs []error
for _,id:=range targets{
    key:=lifecycle.ResourceKey{Kind:lifecycle.KindConnection,ID:id}
    if err:=svr.resources.Delete(ctx,key);err!=nil{errs=append(errs,fmt.Errorf("disconnect %s: %w",id,err));continue}
    svr.registry.removeByID(id)
    if err:=svr.selectCurrentAfterDelete(id);err!=nil{errs=append(errs,err)}
}
return errors.Join(errs...)
```

`RootDataPlaneAdapter.Delete` 是图中拆除 root 的唯一生产路径；ConnectionAdapter.Delete 负责调用一次真实 control session.Cleanup 并返回错误。删除旧的先 `leaveProxiesBeforeTeardown`、再转发 root、再 `cleanupConnection` 的三段顺序。成功图删除后只从 registry 移除运行时引用，不再调用第二次 Cleanup。
Root daemon 收到 Disconnect RPC 时仍直接清理 DataSession，不读取用户 Store。

- [ ] **Step 5: Run tests and commit**

Run: `go test ./pkg/daemon/action -run 'Disconnect|Connect' -count=1 -v && go build ./...`

```bash
git add pkg/daemon/action pkg/daemon/resourceadapter
git commit -m "feat: disconnect connections through dependency graph"
```

---

### Task 10: Current Selection, Quit and Uninstall Partial Results

**Files:**
- Modify: `pkg/daemon/action/connection.go:57-61`
- Modify: `pkg/daemon/action/quit.go`
- Modify: `cmd/kubevpn/cmds/quit.go`
- Modify: `cmd/kubevpn/cmds/uninstall.go`
- Modify: `pkg/daemon/action/uninstall.go`
- Modify: `pkg/util/exitcode/exitcode.go`
- Modify: `pkg/config/errors.go`
- Create: `pkg/daemon/action/quit_lifecycle_integration_test.go`

**Interfaces:**
- Produces: 持久 CurrentConnectionID、ResourceConflict=54、quit/uninstall 聚合结果。

- [ ] **Step 1: Write failing selection and partial-result tests**

```go
func TestCurrentConnectionSurvivesRestart(t *testing.T){
    env:=newConnectedSyncEnv(t,"conn-a");env.AddConnection("conn-b")
    if err:=env.UseConnection("conn-a");err!=nil{t.Fatal(err)}
    env.RestartUserDaemonWithoutRunningSyncthing()
    if got:=env.CurrentConnection();got!="conn-a"{t.Fatalf("current=%q",got)}
}
func TestUninstallReportsManagerSuccessAndCloneFailure(t *testing.T){
    env:=newConnectedSyncEnv(t,"conn-a")
    env.Adapters.SetDeleteError(lifecycle.KindSyncClone,errors.New("clone delete failed"))
    err:=env.Uninstall("conn-a")
    if !errors.Is(err,config.ErrCleanupFailed){t.Fatalf("error=%v",err)}
    if !env.TrafficManagerDeleted(){t.Fatal("manager deletion was not attempted")}
    if !env.ConnectionCleanupPending("conn-a"){t.Fatal("retry metadata missing")}
}
```

- [ ] **Step 2: Confirm failure**

Run: `go test ./pkg/daemon/action -run 'TestCurrentConnection|TestUninstallReports' -v`
Expected: FAIL。

- [ ] **Step 3: Persist selection and add ResourceConflict**

`ConnectionUse` 调用 `resources.SetCurrentConnection(req.ConnectionID)`，成功后 `registry.use`。`selectCurrentAfterDelete` 从 Store 选择 PhaseActive 且非 Removed 的第一条 Connection；没有则空字符串。
在 exitcode 增加 `ResourceConflict=54`，`ErrResourceConflict` 映射 gRPC `FailedPrecondition`，同步 `docs/31-exit-codes.md`。

- [ ] **Step 4: Rewire quit/uninstall**

Quit 先 `Delete` 所有 Connection，记录错误，再调用现有 Cancel；只有无清理错误时输出 `Exited`。daemon 退出造成的 Unavailable 只有未收到其他清理错误时才归一化为 nil。
Uninstall 对 Connection Delete 和 TrafficManagerAdapter.Delete 分别执行并 `errors.Join`，不得因第一步失败跳过第二步，也不得把第二步成功打印成全部成功。部分清理错误以 `errors.Join(config.ErrCleanupFailed,err)` 保留分类和原始错误链。
User quit 在全部 Connection 处理完后只清理无引用临时文件；root quit 保持不写 Store、不删用户文件。

- [ ] **Step 5: Run tests and commit**

Run: `go test ./pkg/daemon/action ./cmd/kubevpn/cmds ./pkg/util/exitcode -run 'Quit|Uninstall|Current|Exit' -v && go build ./...`

```bash
git add pkg/daemon/action cmd/kubevpn/cmds pkg/util/exitcode pkg/config/errors.go docs/31-exit-codes.md
git commit -m "feat: persist connection selection and report partial teardown"
```

---

### Task 11: Concurrent Admission, Startup Recovery and Orphan Safety

**Files:**
- Modify: `pkg/lifecycle/manager.go`
- Create: `pkg/lifecycle/concurrency_test.go`
- Modify: `pkg/daemon/action/persistence.go`
- Modify: `pkg/daemon/action/persistence_replay_integration_test.go`
- Modify: `pkg/handler/internal/syncworkload/runtime.go:123-132`
- Create: `pkg/daemon/action/lifecycle_recovery_integration_test.go`

**Interfaces:**
- Produces: Connection Gate、ResourceKey 锁、完整恢复后才 reconcile、SyncClone 所有权标签。

- [ ] **Step 1: Write failing concurrency and incomplete-store tests**

```go
func TestDisconnectRejectsConcurrentSync(t *testing.T){
    manager,conn:=newActiveConnectionManager(t)
    started:=make(chan struct{});release:=make(chan struct{})
    manager.adapters[KindSyncSession].(*fakeAdapter).block=started
    go func(){_,_ = manager.Ensure(context.Background(),syncRecord(conn));close(release)}()
    <-started
    go func(){_ = manager.Delete(context.Background(),conn)}()
    waitPhase(t,manager,conn,PhaseDeleting)
    err:=managerEnsureSync(manager,conn)
    if !errors.Is(err,ErrParentDeleting){t.Fatalf("error=%v",err)}
    close(release)
}
func TestIncompleteStoreSkipsAllOrphanDeletion(t *testing.T){
    env:=newRecoveryEnv(t);env.WriteCorruptStore()
    if err:=env.RestoreAndReconcile();err==nil{t.Fatal("missing load error")}
    if env.RootDeleteCalls()!=0||env.ClusterDeleteCalls()!=0{t.Fatal("destructive reconcile on incomplete store")}
}
```

测试可调整 fakeAdapter 添加阻塞字段，但不得依赖 race detector 或固定睡眠；使用 channel 和带超时 select。

- [ ] **Step 2: Confirm tests fail**

Run: `go test ./pkg/lifecycle ./pkg/daemon/action -run 'Concurrent|IncompleteStore' -v`
Expected: FAIL。

- [ ] **Step 3: Replace global operation lock with gates and keyed locks**

实现 `keyedMutex`，每个 ResourceKey 一个 `sync.Mutex`；Connection 额外维护 `sync.RWMutex`。Ensure 子资源先 RLock connection，再锁 child；Delete Connection 先 Lock connection，再锁 graph root。锁顺序固定为 Connection Gate → ResourceKey → Store，Store 更新后释放，不在 Store 锁内调用 Adapter。
Manager.Ensure 在准入后再次读取 Owner Phase，防止等待锁期间父资源进入 Deleting。写回检查 Revision；不匹配返回 `ErrResourceConflict`。

- [ ] **Step 4: Gate startup recovery and label new clones**

`RestoreAndReconcile` 只有 Store Load、图校验和全部 migration 成功才执行 Recover 与 orphan reconcile。ObserveOnly 失败只标 Unhealthy，不触发删除。新 SyncClone labels 增加：

```go
labels["kubevpn.io/connection-id"]=connectionID
labels["kubevpn.io/sync-session-id"]=sessionID
labels["kubevpn.io/owner-id"]=ownerID
```

旧 clone 无这些标签时，只能由 Store ObjectRef 精确认领。Root orphan 保留现有 connected/establishing 保护。

- [ ] **Step 5: Run phase gate and commit**

Run: `go test ./pkg/lifecycle ./pkg/daemon/action -run 'Concurrent|Recovery|Restore|Orphan' -count=1 -v && go build ./... && go vet ./pkg/... && make ut-compile`

```bash
git add pkg/lifecycle pkg/daemon/action pkg/handler/internal/syncworkload
git commit -m "feat: recover lifecycle graphs with concurrent admission control"
```
