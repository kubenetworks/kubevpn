# Resource Lifecycle Phase D — Read-only Queries, Logs and Alias Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让 status/connection list/logs/route search 成为真正只读操作，并将 inline kubeconfig 统一为 alias-only 语法，执行时材料化、status 时内存读取。

**Architecture:** ReadOnlySnapshotProvider 在 daemon 停止时读取本地 v1/v2 快照，运行时合并纯 Observe。LogReader 被 CLI 与 RPC 共用。Alias 解析器只消费 YAML Flags 中的 inline JSON，普通根命令不再包含转换逻辑。

**Tech Stack:** Go、Cobra、gRPC、lumberjack/tail、clientcmd、httptest、make gen。

## Global Constraints

继承总览约束，先完成 Phase A-C。Observe 不写 Store。普通命令不注册 `--kubeconfig-json`。日志和错误不得包含 inline JSON 或凭据。生成 protobuf 只能使用 make gen。

---

### Task 12: Additive Status Fields and Read-only Status/List

**Files:**
- Modify: `pkg/daemon/rpc/daemon.proto:233-248`
- Modify: `pkg/daemon/action/status.go`
- Modify: `cmd/kubevpn/cmds/status.go:69-103`
- Modify: `cmd/kubevpn/cmds/connection.go:29-64`
- Create: `pkg/daemon/lifecyclestore/readonly.go`
- Create: `pkg/daemon/action/status_readonly_test.go`
- Create: `cmd/kubevpn/cmds/readonly_test.go`

**Interfaces:**
- Produces: `ReadOnlySnapshotProvider`、`rpc.Status` 的 LifecyclePhase/Health/LastError/ResourceRefs。

- [ ] **Step 1: Write failing no-start and no-store-write tests**

```go
func TestStatusCommandHasNoDaemonStartupPreRun(t *testing.T){
    if cmd:=CmdStatus(nil);cmd.PreRunE!=nil{t.Fatal("status still starts daemons in PreRunE")}
    if cmd:=cmdConnectionList(nil);cmd.PreRunE!=nil{t.Fatal("connection list still starts daemons in PreRunE")}
}
func TestStatusObserveDoesNotWriteStore(t *testing.T){
    env:=newStatusLifecycleEnv(t)
    before:=env.Store.Snapshot().StoreRevision
    _,err:=env.Server.Status(context.Background(),&rpc.StatusRequest{})
    if err!=nil{t.Fatal(err)}
    if after:=env.Store.Snapshot().StoreRevision;after!=before{t.Fatalf("revision %d -> %d",before,after)}
}
```

另写 `TestOfflineStatusReadsLegacyWithoutMigration`：v1 临时文件、无 daemon socket，执行查询后断言 legacy bytes、backup 和 v2 路径均未改变/创建。

- [ ] **Step 2: Confirm tests fail without starting real daemons**

Run: `go test ./cmd/kubevpn/cmds ./pkg/daemon/action -run 'TestStatusCommandHasNo|TestStatusObserveDoesNot' -v`
Expected: FAIL 于 PreRunE 非 nil 和 Store 写入；测试不得调用现有 PreRunE。

- [ ] **Step 3: Add additive proto fields and regenerate**

在 `message Status` 增加：

```proto
string LifecyclePhase = 15;
string Health = 16;
string LastError = 17;
map<string,string> ResourceRefs = 18;
```

Run: `make gen`
Expected: 仅生成器维护的 pb 文件变化，不手工编辑。

`buildConnectionStatus(options,ips,record)` 从 ResourceRecord 填 Phase/Health/LastError；调用方按 ConnectionID 取 Store 快照记录，原有 StatusOk/Failed/Unhealthy 保留映射。CleanupPending 显示 `cleanup-pending`，Creating/Deleting 显示小写状态。

- [ ] **Step 4: Implement offline provider and remove startup hooks**

```go
type ReadOnlySnapshotProvider struct{PrimaryPath,LegacyPath string}
func (p ReadOnlySnapshotProvider)Snapshot()(lifecycle.State,error){return ReadEither(p.PrimaryPath,p.LegacyPath)}
```

Status/List RunE 先尝试现有 daemon client；成功则 RPC，纯 Observe 合并响应。daemon 不可用时读取 Provider，将 Connection 映射到 rpc.Status，设置 `Status="daemon-not-running"`、`Health="Unknown"`，不写 Store。无 Store 文件返回空列表成功。
删除 CmdStatus 和 cmdConnectionList 的 `daemon.StartupDaemon` PreRunE；logger 初始化如仍需保留则移到 RunE 且无副作用。

- [ ] **Step 5: Run tests and commit**

Run: `go test ./pkg/daemon/action ./pkg/daemon/lifecyclestore ./cmd/kubevpn/cmds -run 'Status|Readonly|Offline' -v && go build ./...`

```bash
git add pkg/daemon/rpc pkg/daemon/action pkg/daemon/lifecyclestore cmd/kubevpn/cmds
git commit -m "feat: make connection status queries read-only"
```

---

### Task 13: Shared LogReader and Local-only Route Search

**Files:**
- Create: `pkg/daemon/logfile/reader.go`
- Create: `pkg/daemon/logfile/reader_test.go`
- Modify: `pkg/daemon/action/logs.go`
- Modify: `cmd/kubevpn/cmds/logs.go`
- Modify: `cmd/kubevpn/cmds/route.go:107-145`
- Modify: `cmd/kubevpn/cmds/readonly_test.go`

**Interfaces:**
- Produces: `logfile.Options`、`logfile.Stream(ctx,opts,send)`；RPC/CLI 一致过滤。

- [ ] **Step 1: Write failing reader tests**

```go
func TestStreamReturnsAvailableLogWhenPeerMissing(t *testing.T){
    dir:=t.TempDir();user:=filepath.Join(dir,"user.log")
    if err:=os.WriteFile(user,[]byte("first\nsecond\n"),0600);err!=nil{t.Fatal(err)}
    var out strings.Builder
    err:=logfile.Stream(context.Background(),logfile.Options{Lines:10,UserPath:user,RootPath:filepath.Join(dir,"missing.log")},func(s string)error{out.WriteString(s);return nil})
    if err!=nil{t.Fatal(err)}
    if !strings.Contains(out.String(),"[USER] first")||!strings.Contains(out.String(),"missing.log"){t.Fatalf("output=%q",out.String())}
}
func TestLogsAndRouteSearchHaveNoStartupPreRun(t *testing.T){
    if CmdLogs(nil).PreRunE!=nil{t.Fatal("logs has startup pre-run")}
    if CmdRouteSearch(nil).PreRunE!=nil{t.Fatal("route search has startup pre-run")}
}
```

- [ ] **Step 2: Confirm failure**

Run: `go test ./pkg/daemon/logfile ./cmd/kubevpn/cmds -run 'TestStream|TestLogsAndRoute' -v`
Expected: FAIL。

- [ ] **Step 3: Extract existing tail/filter logic without changing semantics**

```go
package logfile
type Options struct{Follow bool;Lines int32;ConnectionID,Tun,UserPath,RootPath string}
func Stream(ctx context.Context,opts Options,send func(string)error)error{
    userLine,userSize,userErr:=seekToLastLine(opts.UserPath,int64(max(opts.Lines,-opts.Lines)))
    rootLine,rootSize,rootErr:=seekToLastLine(opts.RootPath,int64(max(opts.Lines,-opts.Lines)))
    if userErr!=nil&&rootErr!=nil{return errors.Join(userErr,rootErr)}
    if userErr!=nil{userLine,userSize=0,0;if err:=send("warning: "+userErr.Error()+"\n");err!=nil{return err};opts.UserPath=""}
    if rootErr!=nil{rootLine,rootSize=0,0;if err:=send("warning: "+rootErr.Error()+"\n");err!=nil{return err};opts.RootPath=""}
    keep:=makeLogFilter(opts.ConnectionID,opts.Tun)
    if err:=recent(ctx,opts.UserPath,opts.RootPath,userLine,rootLine,keep,send);err!=nil{return err}
    if opts.Follow{return tee(ctx,opts.UserPath,opts.RootPath,userSize,rootSize,keep,send)}
    return nil
}
```

将现有 `seekToLastLine/makeLogFilter/hasField/newTailConfig/sendLines/recent/tee` 移入 reader.go，RPC server stream 用 adapter 实现 send；增加 ctx 检查替代直接依赖 resp.Context。CLI 使用 `rpc.LogRequest` 构造 Options，send 写 os.Stdout。保持负 Lines 取绝对值、untagged/shared 日志保留和两个过滤条件 AND。

- [ ] **Step 4: Remove startup hooks and run**

CmdLogs.RunE 直接调用 logfile.Stream，不 GetClient/StartupDaemon。RouteSearch 删除 PreRunE，保留 IP 校验和 netroute。
Run: `go test ./pkg/daemon/logfile ./pkg/daemon/action ./cmd/kubevpn/cmds -run 'Log|RouteSearch|Readonly' -v`
Expected: PASS，现有 Logs RPC 过滤测试全部通过。

- [ ] **Step 5: Commit**

```bash
git add pkg/daemon/logfile pkg/daemon/action/logs.go cmd/kubevpn/cmds/logs.go cmd/kubevpn/cmds/route.go cmd/kubevpn/cmds/readonly_test.go
git commit -m "refactor: read logs and routes without daemon startup"
```

---

### Task 14: Alias-only Inline Parser, Materialization and Remote Precedence

**Files:**
- Modify: `cmd/kubevpn/cmds/alias.go`
- Modify: `cmd/kubevpn/cmds/root.go:3-21,35-51,105-125`
- Modify: `cmd/kubevpn/cmds/status.go:286-389`
- Create: `cmd/kubevpn/cmds/alias_kubeconfig.go`
- Create: `cmd/kubevpn/cmds/alias_kubeconfig_test.go`

**Interfaces:**
- Produces: `parseAliasKubeconfig(Config)([]byte,[]string,error)`、`materializeAliasKubeconfig(Config)(Config,error)`；删除 ParseArgs/parseKubeconfigJson 和根 warp JSON 逻辑。

- [ ] **Step 1: Write failing parser/security/precedence tests**

```go
func TestAliasInlineSupportsBothFormsAndRejectsConflict(t *testing.T){
    raw:=validTestKubeconfigJSON(t)
    for _,flags:=range [][]string{{"connect","--kubeconfig-json="+string(raw)},{"connect","--kubeconfig-json",string(raw)}}{
        got,remaining,err:=parseAliasKubeconfig(Config{Name:"dev",Flags:flags})
        if err!=nil||len(got)==0||slices.Contains(remaining,"--kubeconfig-json"){t.Fatalf("got=%v flags=%v err=%v",len(got),remaining,err)}
    }
    _,_,err:=parseAliasKubeconfig(Config{Name:"dev",Flags:[]string{"connect","--kubeconfig=/tmp/a","--kubeconfig-json="+string(raw)}})
    if err==nil||strings.Contains(err.Error(),string(raw)){t.Fatalf("unsafe conflict error=%v",err)}
}
func TestMaterializeAliasKubeconfigPrivateAndRedacted(t *testing.T){
    conf:=Config{Name:"dev",Flags:[]string{"connect","--kubeconfig-json="+validTestKubeconfigJSON(t)}}
    got,err:=materializeAliasKubeconfig(conf);if err!=nil{t.Fatal(err)}
    path:=strings.TrimPrefix(got.Flags[len(got.Flags)-1],"--kubeconfig=")
    info,err:=os.Stat(path);if err!=nil{t.Fatal(err)}
    if info.Mode().Perm()!=0600{t.Fatalf("mode=%o",info.Mode().Perm())}
    if strings.Contains(strings.Join(got.Flags," "),"certificate-authority-data"){t.Fatal("raw kubeconfig leaked")}
}
```

另测重复 inline、missing value、空 JSON、非法 JSON、`Name="../escape"`，以及 `--remote` 在默认 localFile 下使用 httptest URL。

- [ ] **Step 2: Confirm tests fail**

Run: `go test ./cmd/kubevpn/cmds -run 'TestAliasInline|TestMaterialize|TestRemote' -v`
Expected: FAIL。

- [ ] **Step 3: Implement strict scanner and materialization**

Scanner 顺序遍历 Flags，识别 `--kubeconfig-json=value` 与两个元素形式，同时识别 `--kubeconfig` 两种形式。只接受一个 inline；inline 与路径冲突返回 `fmt.Errorf("alias %q: kubeconfig path and inline kubeconfig are mutually exclusive",conf.Name)`。
使用 `clientcmd.Load(bytes)` 校验；错误只带 alias 名，不带 value。Name 必须非空且 `Name==filepath.Base(Name)`，拒绝路径分隔符。
Materialize 沿用 `filepath.Join(config.GetTempPath(),conf.Name)`，调用 `util.ConvertToTempKubeconfigFile(bytes,path)`，将清理后的 Flags 追加 `--kubeconfig=path`。

- [ ] **Step 4: Rewire alias and fix source precedence**

`CmdAlias.RunE` 用 `conf,err=materializeAliasKubeconfig(conf)` 替代 `ParseArgs`。`--kubevpnconfig` 默认仅为显式 `KUBEVPNCONFIG`；未设置时为空，使 `ParseAndGet` 的 remote 分支可达，最终 else 使用 `config.GetConfigFile()`。
从 root.go 删除 pflag/util JSON 相关 import、`warp.KubeconfigJson` 和转换分支；删除 `AddKubeconfigJsonFlag`。从 status.go 删除旧 ParseArgs/parseKubeconfigJson，下一任务复用新 parser。

- [ ] **Step 5: Run and commit**

Run: `go test ./cmd/kubevpn/cmds -run 'Alias|Remote|Kubeconfig' -v && go build ./...`

```bash
git add cmd/kubevpn/cmds
git commit -m "feat: scope inline kubeconfig to alias execution"
```

---

### Task 15: In-memory Status Alias and Temp-file Ownership

**Files:**
- Modify: `cmd/kubevpn/cmds/status.go:73-87,286-389`
- Create: `cmd/kubevpn/cmds/status_alias_integration_test.go`
- Modify: `pkg/daemon/action/quit_test.go`
- Modify: `docs/39-config-alias.md`

**Interfaces:**
- Produces: alias/status 共用 parser；inline Factory 使用 InitFactoryByBytes；显式/检测 manager namespace 与 Connect 键一致。

- [ ] **Step 1: Write failing httptest integration tests**

```go
func TestStatusAliasInlineUsesMemoryAndManagerNamespace(t *testing.T){
    server:=newNamespaceAPIServer(t,"kubevpn","12345678-1234-1234-1234-abcdefabcdef")
    raw:=kubeconfigJSONForServer(server.URL)
    aliasFile:=writeAliasConfig(t,"dev",[]string{"connect","--namespace=default","--manager-namespace=kubevpn","--kubeconfig-json="+raw})
    tempBefore:=snapshotRegularFiles(t,config.GetTempPath())
    id,err:=getConnectionIDForAliasTest(t,aliasFile,"dev")
    if err!=nil{t.Fatal(err)}
    if id!="abcdefabcdef"{t.Fatalf("id=%q",id)}
    assertFileSetEqual(t,tempBefore,snapshotRegularFiles(t,config.GetTempPath()))
}
```

增加自动 DetectManagerNamespace、SSH 临时隧道关闭、malformed 无 ambient fallback、普通命令无 `--kubeconfig-json` flag 的测试。

- [ ] **Step 2: Confirm tests fail**

Run: `go test ./cmd/kubevpn/cmds -run TestStatusAliasInline -v`
Expected: FAIL 或错误使用默认 kubeconfig/临时文件。

- [ ] **Step 3: Rewire GetConnectionIDByConfig**

先 `parseAliasKubeconfig`，再构建现有 SSH/ConfigFlags FlagSet。inline 存在时：

```go
factory=util.InitFactoryByBytes(inline,ptr.Deref(configFlags.Namespace,""))
```

否则沿用现有 ConfigFlags Factory。统一 `ConvertToKubeConfigBytes` 获取 flatten bytes 和 workload ns，SSH 使用 SshJumpBytes，随后 `util.InitFactoryByBytes`。
显式 `managerNamespace` 优先；否则 `manager.DetectManagerNamespace`，空结果回退 workload ns。ConnectionID 必须查询 manager namespace UID。

- [ ] **Step 4: Extend ownership tests and docs**

保留现有 user/root quit 测试，新增“仍有引用的 TempKubeconfig 不删、无引用 user 文件删除、root 永不删”。
`docs/39-config-alias.md` 改为 alias-only、两种解析形式、执行材料化/status 内存、remote 优先级、冲突和安全语义；根命令不再描述 persistent flag。

- [ ] **Step 5: Run phase gate and commit**

Run: `go test ./cmd/kubevpn/cmds ./pkg/daemon/action ./pkg/daemon/logfile -v && go build ./... && go vet ./pkg/... && make ut-compile`

```bash
git add cmd/kubevpn/cmds pkg/daemon/action/quit_test.go docs/39-config-alias.md
git commit -m "feat: query alias kubeconfigs without temporary files"
```
