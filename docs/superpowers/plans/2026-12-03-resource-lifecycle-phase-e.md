# Resource Lifecycle Phase E — Process Resources and Final Convergence Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 完成前台 ProcessSession、临时文件回收和旧清理路径收敛，更新架构文档并通过无集群与真实集群验收。

**Architecture:** ProcessSession 复用生命周期清理语义但不写用户 Store；TempFileAdapter 根据引用和年龄回收。最终每类实际对象只有一个生产清理所有者，文档与代码同步更新。

**Tech Stack:** Go、context、Docker CLI、SSH/WebSocket、Syncthing、integration/tun build tags。

## Global Constraints

继承总览约束，先完成 Phase A-D。proxy-out 保持无 daemon；run 未指定 --rm 的容器归 Docker。Ctrl-C 退出码保持 130。不得留下双套自动清理路径。

---

### Task 16: Process-scoped Lifecycle Runner

**Files:**
- Create: `pkg/lifecycle/process.go`
- Create: `pkg/lifecycle/process_test.go`
- Modify: `cmd/kubevpn/cmds/proxy_out.go`
- Modify: `cmd/kubevpn/cmds/ssh.go`
- Modify: `cmd/kubevpn/cmds/mcp.go`
- Modify: `cmd/kubevpn/cmds/run.go:101-127`

**Interfaces:**
- Produces: `StartProcess`、`ProcessSession.AddCleanup`、`ProcessSession.Close`；不写 daemon Store。

- [ ] **Step 1: Write failing process cleanup tests**

```go
package lifecycle
func TestProcessSessionCloseIsReverseJoinedAndIdempotent(t *testing.T){
    session:=StartProcess(ResourceKey{Kind:KindProcessSession,ID:"process-a"})
    var events []string
    session.AddCleanup(func(context.Context)error{events=append(events,"first");return nil})
    session.AddCleanup(func(context.Context)error{events=append(events,"second");return errors.New("close failed")})
    err:=session.Close(context.Background())
    if err==nil||strings.Join(events,",")!="second,first"{t.Fatalf("events=%v err=%v",events,err)}
    if err:=session.Close(context.Background());err!=nil{t.Fatalf("second close=%v",err)}
    if len(events)!=2{t.Fatalf("cleanup repeated: %v",events)}
}
func TestProcessCancellationClosesPipe(t *testing.T){
    left,right:=net.Pipe();defer right.Close()
    session:=StartProcess(ResourceKey{Kind:KindProcessSession,ID:"pipe"})
    session.AddCleanup(func(context.Context)error{return left.Close()})
    done:=make(chan struct{});go func(){left.Read(make([]byte,1));close(done)}()
    if err:=session.Close(context.Background());err!=nil{t.Fatal(err)}
    select{case<-done:case<-time.After(time.Second):t.Fatal("pipe remained blocked")}
}
```

- [ ] **Step 2: Confirm failure**

Run: `go test ./pkg/lifecycle -run TestProcess -v`
Expected: FAIL。

- [ ] **Step 3: Implement ProcessSession**

```go
type ProcessSession struct{key ResourceKey;mu sync.Mutex;closed bool;cleanups []func(context.Context)error}
func StartProcess(key ResourceKey)*ProcessSession{return &ProcessSession{key:key}}
func (p *ProcessSession)AddCleanup(fn func(context.Context)error)error{p.mu.Lock();if p.closed{p.mu.Unlock();return fn(context.Background())};p.cleanups=append(p.cleanups,fn);p.mu.Unlock();return nil}
func (p *ProcessSession)Close(ctx context.Context)error{
    p.mu.Lock();if p.closed{p.mu.Unlock();return nil};p.closed=true;cleanups:=append([]func(context.Context)error(nil),p.cleanups...);p.cleanups=nil;p.mu.Unlock()
    var errs []error
    for i:=len(cleanups)-1;i>=0;i--{if err:=cleanups[i](ctx);err!=nil{errs=append(errs,err)}}
    return errors.Join(errs...)
}
```

AddCleanup 在 Close 后发生时会立即在新 cleanup owner 上执行清理并返回其错误，避免资源泄漏；所有调用点显式处理 AddCleanup 的返回值。

- [ ] **Step 4: Wire existing foreground commands without changing their external behavior**

`proxy-out` 在 RunE 创建 session，`defer session.Close(detachedCleanupContext)`，将 server/listener 的现有 Close 注册进去；不调用 StartupDaemon。
`ssh` 将 websocket、resize connection 和 terminal restore 按依赖逆序注册；保留 sessionRegistry 的 daemon 清理。
`mcp` 注册 stdio server 的现有 Close/cancel。
`run` 将现有 rollbackList 包装成一个 ProcessSession cleanup；保留 `--rm` 判定、leave→disconnect 和退出码 130。清理错误记录并参与非中断错误返回。

- [ ] **Step 5: Run tests and commit**

Run: `go test ./pkg/lifecycle ./cmd/kubevpn/cmds ./pkg/run -run 'Process|Run|ProxyOut|SSH' -v && go build ./...`

```bash
git add pkg/lifecycle/process.go pkg/lifecycle/process_test.go cmd/kubevpn/cmds pkg/run
git commit -m "feat: unify foreground process cleanup lifecycles"
```

---

### Task 17: Temp-file Reaper and Removal of Superseded Cleanup Paths

**Files:**
- Create: `pkg/daemon/resourceadapter/tempfile.go`
- Create: `pkg/daemon/resourceadapter/tempfile_test.go`
- Modify: `pkg/daemon/action/quit.go`
- Modify: `pkg/daemon/action/persistence.go`
- Modify: `pkg/daemon/action/connection.go`
- Modify: `pkg/daemon/action/disconnect.go`

**Interfaces:**
- Produces: `TempFileReaper.Sweep(ctx,now,forceUnreferenced)`；启动只清过期无引用，quit 清理全部无引用。

- [ ] **Step 1: Write failing ownership/reaper tests**

```go
func TestTempFileReaperHonorsReferencesAgeAndRootBoundary(t *testing.T){
    dir:=t.TempDir();now:=time.Now()
    referenced:=writeTempFile(t,dir,"referenced",now.Add(-48*time.Hour))
    fresh:=writeTempFile(t,dir,"fresh",now.Add(-time.Hour))
    stale:=writeTempFile(t,dir,"stale",now.Add(-48*time.Hour))
    reaper:=resourceadapter.TempFileReaper{Dir:dir,References:map[string]struct{}{referenced:{}},MaxAge:24*time.Hour}
    if err:=reaper.Sweep(context.Background(),now,false);err!=nil{t.Fatal(err)}
    assertExists(t,referenced);assertExists(t,fresh);assertMissing(t,stale)
    if err:=reaper.Sweep(context.Background(),now,true);err!=nil{t.Fatal(err)}
    assertExists(t,referenced);assertMissing(t,fresh)
}
```

Root daemon 测试构造 IsSudo=true 的 quit，断言三个文件全部保留且 StoreRevision 不变。

- [ ] **Step 2: Confirm failure**

Run: `go test ./pkg/daemon/resourceadapter -run TestTempFileReaper -v`
Expected: FAIL。

- [ ] **Step 3: Implement reference-aware reaper**

`References` 来自 ConnectionPayload.OriginKubeconfigPath、TempKubeconfig DomainPayload 和当前 ProcessSession 文件引用。Sweep 只遍历指定 Dir 的 regular file，不跟随 symlink，不进入子目录删除；通过 `os.Lstat` 判断。`forceUnreferenced=false` 要求 `now.Sub(ModTime)>=MaxAge`，true 只要求无引用。NotFound 忽略，其他错误聚合。

- [ ] **Step 4: Remove dead production paths and prove single ownership**

全局搜索并删除已无调用者的旧实现：
- `ParseArgs`、`parseKubeconfigJson`、GetSync/SetSync 单指针 API 必须无命中。
- `leaveProxiesBeforeTeardown` 不得再被 disconnect 调用。
- 旧 `OffloadToConfig/LoadFromConfig` 只保留 migration 所需读取代码；生产写 Store 不得双写旧 DB。
- `cleanupConnection` 不再遍历 SyncSessions；ConnectionAdapter.Delete 由 Manager 调用一次。
- 普通 disconnect 不得调用 TrafficManagerAdapter.Delete。

Run:

```bash
rg -n 'ParseArgs|parseKubeconfigJson|GetSync\(|SetSync\(|leaveProxiesBeforeTeardown' cmd pkg --glob '*.go'
rg -n 'OffloadToConfig\(' pkg --glob '*.go' --glob '!**/*_test.go'
```

Expected: 第一组无生产命中；第二组只剩明确的兼容包装或完全无命中。若保留兼容包装，其内部只能调用 Store，不得另写旧格式。

- [ ] **Step 5: Run tests and commit**

Run: `go test ./pkg/daemon/resourceadapter ./pkg/daemon/action ./cmd/kubevpn/cmds -v && go build ./...`

```bash
git add pkg/daemon/resourceadapter pkg/daemon/action cmd/kubevpn/cmds
git commit -m "refactor: converge resource cleanup on lifecycle ownership"
```

---

### Task 18: Architecture Documentation and End-to-end Acceptance

**Files:**
- Create: `docs/57-resource-lifecycle.md`
- Modify: `docs/README.md`
- Modify: `docs/02-dual-daemon.md`
- Modify: `docs/04-connection-id.md`
- Modify: `docs/10-handler-architecture.md`
- Modify: `docs/12-session-lifecycle.md`
- Modify: `docs/13-logging-architecture.md`
- Modify: `docs/14-rpc-daemon-mapping.md`
- Modify: `docs/26-sync-mode.md`
- Modify: `docs/31-exit-codes.md`
- Modify: `docs/36-workload-restore.md`
- Modify: `docs/37-uninstall-cleanup.md`
- Modify: `docs/39-config-alias.md`
- Create: `pkg/daemon/action/resource_lifecycle_integration_test.go`
- Create: `pkg/daemon/action/resource_lifecycle_cluster_integration_test.go`（文件首行 `//go:build integration`）

**Interfaces:**
- Produces: 最终架构契约和真实组件多阶段验收。

- [ ] **Step 1: Add final no-cluster lifecycle story**

`resource_lifecycle_integration_test.go` 使用真实 Manager、FileStore、user/root RPC fake transport、ConfigMap fake clientset、SyncAdapter 和 LogReader，执行：

```text
connect A/B → proxy → sync A/B → status → unsync A → user restart
→ B Active/Unhealthy → clone delete failure → disconnect CleanupPending
→ retry success → current selection stable → quit → logs 可读
```

每个阶段断言 Store、K8s 对象、事件顺序和错误码；测试运行前后不得访问默认 kubeconfig。

- [ ] **Step 2: Run no-cluster story and static contract checks**

Run: `go test ./pkg/daemon/action -run TestResourceLifecycleFullStory -count=1 -v`
Expected: PASS。

Run:

```bash
rg -n 'resource (list|get|delete)|CmdResource' cmd/kubevpn/cmds --glob '*.go'
rg -n 'StartupDaemon' cmd/kubevpn/cmds/status.go cmd/kubevpn/cmds/logs.go cmd/kubevpn/cmds/route.go cmd/kubevpn/cmds/connection.go
```

Expected: 两条搜索均无命中。

- [ ] **Step 3: Write final architecture docs**

`docs/57-resource-lifecycle.md` 必须包含资源目录、作用域、Owner/Requires 图、状态机、Adapter、Store v2、迁移、恢复、CLI 映射、错误码和测试入口。其余文档删除与单 Sync 指针、假成功清理、status 自动恢复、普通命令 kubeconfig-json 相关的旧描述。
将主 spec 状态更新为“已实施并通过验收”；alias-only spec 继续指向主 spec，不恢复为独立实施入口。

- [ ] **Step 4: Run complete verification**

```bash
go build ./...
go vet ./pkg/...
go test ./pkg/... ./cmd/kubevpn/cmds
make ut-compile
make ut
```

Expected: 全部 PASS。`resource_lifecycle_cluster_integration_test.go` 的真实集群用例必须覆盖两个 connections、两个 SyncSessions、部分 unsync、user/root 重启、注入 clone 删除失败和重试；最后检查无孤儿 clone/route，共享 manager 仍存在，直到显式 uninstall。
如环境需要 raw socket，记录已知 TestPing 限制，不把它伪装为通过。

- [ ] **Step 5: Commit final documentation and acceptance tests**

```bash
git add docs pkg/daemon/action/resource_lifecycle_integration_test.go
git commit -m "docs: record unified resource lifecycle architecture"
```
