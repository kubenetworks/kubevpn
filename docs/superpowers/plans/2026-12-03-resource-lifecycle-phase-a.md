# Resource Lifecycle Phase A — Model, Store and Fault Injection Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 建立统一资源类型、依赖图、Schema v2 Store、v1 迁移和 ResourceManager，并用故障注入证明创建/删除可恢复，本阶段不改变用户命令行为。

**Architecture:** `pkg/lifecycle` 仅包含通用模型与协调；`pkg/daemon/lifecyclestore` 负责持久化和旧格式迁移。真实领域 Adapter 在后续阶段注册，本阶段使用可脚本化 fake Adapter 验证每个崩溃边界。

**Tech Stack:** Go 1.26+、testing、encoding/json、sigs.k8s.io/yaml、google.golang.org/protobuf/proto。

## Global Constraints

继承 `2026-12-03-resource-lifecycle.md` 的全部约束。本阶段不接线生产 RPC，不删除现有 persistence，不调用真实集群。

---

### Task 1: Resource Types and Dependency Graph

**Files:**
- Create: `pkg/lifecycle/types.go`
- Create: `pkg/lifecycle/graph.go`
- Create: `pkg/lifecycle/errors.go`
- Create: `pkg/lifecycle/graph_test.go`

**Interfaces:**
- Produces: `ResourceKey`、`ResourceRecord`、`State.Clone`、`ValidateState`、`OwnedDeleteOrder` 和 `Adapter`，供全部后续任务使用。

- [ ] **Step 1: Write failing graph tests**

```go
package lifecycle

import "testing"

func TestOwnedDeleteOrderProtectsSharedDependency(t *testing.T) {
    manager := ResourceKey{Kind: KindTrafficManager, ID: "kubevpn/kubevpn-traffic-manager"}
    conn := ResourceKey{Kind: KindConnection, ID: "conn-a"}
    data := ResourceKey{Kind: KindDataPlane, ID: "conn-a"}
    clone := ResourceKey{Kind: KindSyncClone, ID: "sync-a"}
    route := ResourceKey{Kind: KindSyncRoute, ID: "sync-a"}
    session := ResourceKey{Kind: KindSyncSession, ID: "sync-a"}
    s := NewState()
    s.Resources[manager] = &ResourceRecord{Key: manager, Phase: PhaseActive}
    s.Resources[conn] = &ResourceRecord{Key: conn, Requires: []ResourceKey{manager}, Phase: PhaseActive}
    s.Resources[data] = &ResourceRecord{Key: data, Owner: &conn, Phase: PhaseActive}
    s.Resources[session] = &ResourceRecord{Key: session, Owner: &conn, Phase: PhaseActive}
    s.Resources[clone] = &ResourceRecord{Key: clone, Owner: &session, Phase: PhaseActive}
    s.Resources[route] = &ResourceRecord{Key: route, Owner: &session, Requires: []ResourceKey{data, manager, clone}, Phase: PhaseActive}
    if err := ValidateState(s); err != nil { t.Fatal(err) }
    order, err := s.OwnedDeleteOrder(conn)
    if err != nil { t.Fatal(err) }
    index := map[ResourceKey]int{}
    for i, key := range order { index[key] = i }
    if index[route] > index[clone] || index[route] > index[data] || index[clone] > index[session] || index[session] > index[conn] {
        t.Fatalf("wrong delete order: %v", order)
    }
    if _, ok := index[manager]; ok { t.Fatal("shared manager entered owned delete order") }
}

func TestValidateStateRejectsCycle(t *testing.T) {
    a := ResourceKey{Kind: KindConnection, ID: "a"}
    b := ResourceKey{Kind: KindDataPlane, ID: "b"}
    s := NewState()
    s.Resources[a] = &ResourceRecord{Key: a, Requires: []ResourceKey{b}, Phase: PhaseActive}
    s.Resources[b] = &ResourceRecord{Key: b, Requires: []ResourceKey{a}, Phase: PhaseActive}
    if err := ValidateState(s); err == nil { t.Fatal("cycle accepted") }
}
```

- [ ] **Step 2: Run tests and confirm compilation failure**

Run: `go test ./pkg/lifecycle -run 'TestOwnedDeleteOrder|TestValidateState' -v`
Expected: FAIL because the package files and symbols do not exist.

- [ ] **Step 3: Implement types, cloning and validation**

```go
// types.go
package lifecycle

import (
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "sort"
    "strings"
)

type Kind string
type Scope string
type Phase string
type Health string
type RecoveryPolicy string

const (
    KindConnection Kind = "Connection"
    KindDataPlane Kind = "DataPlaneRef"
    KindProxyAttachment Kind = "ProxyAttachment"
    KindSyncSession Kind = "SyncSession"
    KindSyncRoute Kind = "SyncRoute"
    KindSyncClone Kind = "SyncClone"
    KindManagedSOCKS Kind = "ManagedSOCKS"
    KindRoute Kind = "Route"
    KindTrafficManager Kind = "TrafficManager"
    KindTempKubeconfig Kind = "TempKubeconfig"
    KindProcessSession Kind = "ProcessSession"
)
const (
    ScopeDaemon Scope = "Daemon"
    ScopeCluster Scope = "Cluster"
    ScopeProcess Scope = "Process"
    ScopeExternal Scope = "External"
)
const (
    PhaseCreating Phase = "Creating"
    PhaseActive Phase = "Active"
    PhaseDeleting Phase = "Deleting"
    PhaseCleanupPending Phase = "CleanupPending"
    PhaseRemoved Phase = "Removed"
)
const (
    HealthUnknown Health = "Unknown"
    HealthHealthy Health = "Healthy"
    HealthUnhealthy Health = "Unhealthy"
)
const (
    Recreate RecoveryPolicy = "Recreate"
    ObserveOnly RecoveryPolicy = "ObserveOnly"
    Ephemeral RecoveryPolicy = "Ephemeral"
)

type ResourceKey struct { Kind Kind; ID string }
func (k ResourceKey) String() string { return string(k.Kind) + "/" + k.ID }
type ObjectRef struct { Namespace, Name, UID, Path string }
func (o ObjectRef) IsZero() bool { return o == (ObjectRef{}) }
type DomainRef struct { Type string; Version int; Payload json.RawMessage }
type ResourceRecord struct {
    Key ResourceKey
    Scope Scope
    Owner *ResourceKey
    Requires []ResourceKey
    ObjectRef ObjectRef
    Phase Phase
    Health Health
    RecoveryPolicy RecoveryPolicy
    Revision uint64
    OperationID string
    LastError string
    DomainRef DomainRef
}
type Observation struct { ObjectRef ObjectRef; Health Health; Revision uint64; Attributes map[string]string }
type State struct {
    SchemaVersion int
    CurrentConnectionID string
    Resources map[ResourceKey]*ResourceRecord
    StoreRevision uint64
}
func NewState() State { return State{SchemaVersion: 2, Resources: map[ResourceKey]*ResourceRecord{}} }
func StableID(parts ...string) string {
    sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
    return hex.EncodeToString(sum[:])[:16]
}
func cloneKey(k ResourceKey) *ResourceKey { return &k }
func (s State) Clone() State {
    out := NewState()
    out.SchemaVersion, out.CurrentConnectionID, out.StoreRevision = s.SchemaVersion, s.CurrentConnectionID, s.StoreRevision
    for key, r := range s.Resources {
        c := *r
        if r.Owner != nil { c.Owner = cloneKey(*r.Owner) }
        c.Requires = append([]ResourceKey(nil), r.Requires...)
        c.DomainRef.Payload = append(json.RawMessage(nil), r.DomainRef.Payload...)
        out.Resources[key] = &c
    }
    return out
}
func (s State) SortedKeys() []ResourceKey {
    keys := make([]ResourceKey, 0, len(s.Resources))
    for key := range s.Resources { keys = append(keys, key) }
    sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
    return keys
}
```

`Adapter` 和 `Store` 放入 `types.go`：

```go
type Adapter interface {
    Ensure(context.Context,*ResourceRecord)(Observation,error)
    Delete(context.Context,*ResourceRecord)error
    Observe(context.Context,*ResourceRecord)(Observation,error)
}
type Store interface {
    Snapshot()State
    Update(func(*State)error)error
}
```

`errors.go` 定义：

```go
var (
    ErrParentDeleting = errors.New("parent resource is deleting")
    ErrResourceConflict = errors.New("resource lifecycle conflict")
    ErrAlreadyExists = errors.New("resource already exists")
    ErrDependencyCleanupPending = errors.New("resource dependency cleanup is pending")
)
```

- [ ] **Step 4: Implement deterministic owner/dependency delete order**

```go
// graph.go
package lifecycle

import (
    "fmt"
    "sort"
)

func ValidateState(s State) error {
    if s.SchemaVersion != 2 { return fmt.Errorf("unsupported lifecycle schema %d", s.SchemaVersion) }
    for key, r := range s.Resources {
        if r == nil || key != r.Key || key.ID == "" { return fmt.Errorf("invalid resource %q", key.String()) }
        if r.Owner != nil {
            if _, ok := s.Resources[*r.Owner]; !ok { return fmt.Errorf("dangling owner for %s", key.String()) }
        }
        for _, dep := range r.Requires {
            if _, ok := s.Resources[dep]; !ok { return fmt.Errorf("dangling requirement for %s", key.String()) }
        }
    }
    _, err := s.OwnedDeleteOrder(ResourceKey{})
    return err
}
func (s State) OwnedDeleteOrder(root ResourceKey) ([]ResourceKey, error) {
    owned := map[ResourceKey]bool{}
    for key := range s.Resources {
        if root.ID == "" { owned[key] = true; continue }
        for current, ok := key, true; ok; {
            if current == root { owned[key] = true; break }
            r := s.Resources[current]
            if r == nil || r.Owner == nil { break }
            current, ok = *r.Owner, s.Resources[*r.Owner] != nil
        }
    }
    dependents := map[ResourceKey][]ResourceKey{}
    for key := range owned {
        r := s.Resources[key]
        if r.Owner != nil && owned[*r.Owner] { dependents[*r.Owner] = append(dependents[*r.Owner], key) }
        for _, dep := range r.Requires { if owned[dep] { dependents[dep] = append(dependents[dep], key) } }
    }
    for key := range dependents { sort.Slice(dependents[key], func(i,j int) bool { return dependents[key][i].String() < dependents[key][j].String() }) }
    marks := map[ResourceKey]uint8{}
    order := []ResourceKey{}
    var visit func(ResourceKey) error
    visit = func(key ResourceKey) error {
        if marks[key] == 2 { return nil }
        if marks[key] == 1 { return fmt.Errorf("resource dependency cycle at %s", key.String()) }
        marks[key] = 1
        for _, child := range dependents[key] { if err := visit(child); err != nil { return err } }
        marks[key] = 2
        order = append(order, key)
        return nil
    }
    for _, key := range s.SortedKeys() { if owned[key] { if err := visit(key); err != nil { return nil, err } } }
    return order, nil
}
```

- [ ] **Step 5: Run tests, build and commit**

Run: `go test ./pkg/lifecycle -v && go build ./...`
Expected: PASS.

```bash
git add pkg/lifecycle
git commit -m "feat: add lifecycle resource model and dependency graph"
```

---

### Task 2: Atomic Schema v2 FileStore

**Files:**
- Create: `pkg/daemon/lifecyclestore/file.go`
- Create: `pkg/daemon/lifecyclestore/file_test.go`
- Modify: `pkg/config/const.go`

**Interfaces:**
- Consumes: `lifecycle.State`、`ValidateState`。
- Produces: `Open(path string)`、`Read(path string)`、`FileStore.Snapshot/Update`；磁盘数组格式和内存 map 格式分离。

- [ ] **Step 1: Write failing Store tests**

```go
package lifecyclestore

import (
    "errors"
    "os"
    "path/filepath"
    "testing"
    "github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestFileStoreAtomicUpdateAndSnapshotIsolation(t *testing.T) {
    path := filepath.Join(t.TempDir(), "resources.yaml")
    store, err := Open(path)
    if err != nil { t.Fatal(err) }
    key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
    err = store.Update(func(s *lifecycle.State) error {
        s.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
        s.CurrentConnectionID = "conn-a"
        return nil
    })
    if err != nil { t.Fatal(err) }
    info, err := os.Stat(path)
    if err != nil { t.Fatal(err) }
    if info.Mode().Perm() != 0600 { t.Fatalf("mode=%o", info.Mode().Perm()) }
    snapshot := store.Snapshot()
    delete(snapshot.Resources, key)
    if store.Snapshot().Resources[key] == nil { t.Fatal("snapshot aliases store state") }
}

func TestFileStoreRenameFailureKeepsPreviousState(t *testing.T) {
    path := filepath.Join(t.TempDir(), "resources.yaml")
    store, err := Open(path)
    if err != nil { t.Fatal(err) }
    key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
    if err := store.Update(func(s *lifecycle.State) error { s.Resources[key] = &lifecycle.ResourceRecord{Key:key, Phase:lifecycle.PhaseActive}; return nil }); err != nil { t.Fatal(err) }
    oldRename := renameFile
    renameFile = func(string,string) error { return errors.New("injected rename") }
    defer func(){ renameFile = oldRename }()
    err = store.Update(func(s *lifecycle.State) error { s.CurrentConnectionID = "changed"; return nil })
    if err == nil || store.Snapshot().CurrentConnectionID != "" { t.Fatalf("partial update: %v %q", err, store.Snapshot().CurrentConnectionID) }
}
```

- [ ] **Step 2: Verify tests fail**

Run: `go test ./pkg/daemon/lifecyclestore -run TestFileStore -v`
Expected: FAIL because `Open` and `renameFile` are undefined.

- [ ] **Step 3: Implement disk DTO, deep-copy snapshots and atomic writes**

```go
package lifecyclestore

import (
    "encoding/json"
    "errors"
    "fmt"
    "os"
    "path/filepath"
    "sync"
    "github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
    "sigs.k8s.io/yaml"
)

type diskState struct {
    SchemaVersion int
    CurrentConnectionID string
    Resources []lifecycle.ResourceRecord
    StoreRevision uint64
}
type FileStore struct { mu sync.RWMutex; path string; state lifecycle.State }
var renameFile = os.Rename
func Open(path string) (*FileStore, error) {
    state, err := Read(path)
    if errors.Is(err, os.ErrNotExist) { state = lifecycle.NewState() } else if err != nil { return nil, err }
    return &FileStore{path:path, state:state}, nil
}
func Read(path string) (lifecycle.State, error) {
    data, err := os.ReadFile(path)
    if err != nil { return lifecycle.State{}, err }
    if len(data) == 0 { return lifecycle.State{}, errors.New("lifecycle store is empty") }
    jsonData, err := yaml.YAMLToJSON(data)
    if err != nil { return lifecycle.State{}, err }
    var disk diskState
    if err := json.Unmarshal(jsonData, &disk); err != nil { return lifecycle.State{}, err }
    state := lifecycle.NewState()
    state.SchemaVersion, state.CurrentConnectionID, state.StoreRevision = disk.SchemaVersion, disk.CurrentConnectionID, disk.StoreRevision
    for i := range disk.Resources {
        r := disk.Resources[i]
        if _, exists := state.Resources[r.Key]; exists { return lifecycle.State{}, fmt.Errorf("duplicate resource %s", r.Key.String()) }
        state.Resources[r.Key] = &r
    }
    if err := lifecycle.ValidateState(state); err != nil { return lifecycle.State{}, err }
    return state, nil
}
func (f *FileStore) Snapshot() lifecycle.State { f.mu.RLock(); defer f.mu.RUnlock(); return f.state.Clone() }
func (f *FileStore) Update(fn func(*lifecycle.State) error) error {
    f.mu.Lock(); defer f.mu.Unlock()
    next := f.state.Clone()
    if err := fn(&next); err != nil { return err }
    next.StoreRevision = f.state.StoreRevision + 1
    if err := lifecycle.ValidateState(next); err != nil { return err }
    disk := diskState{SchemaVersion:next.SchemaVersion, CurrentConnectionID:next.CurrentConnectionID, StoreRevision:next.StoreRevision}
    for _, key := range next.SortedKeys() { disk.Resources = append(disk.Resources, *next.Resources[key]) }
    data, err := json.Marshal(disk)
    if err != nil { return err }
    if err := atomicWrite(f.path, data); err != nil { return err }
    f.state = next
    return nil
}
func atomicWrite(path string, data []byte) error {
    if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil { return err }
    file, err := os.CreateTemp(filepath.Dir(path), ".resources-*")
    if err != nil { return err }
    temp := file.Name()
    defer os.Remove(temp)
    if err := file.Chmod(0600); err != nil { file.Close(); return err }
    if _, err := file.Write(data); err != nil { file.Close(); return err }
    if err := file.Sync(); err != nil { file.Close(); return err }
    if err := file.Close(); err != nil { return err }
    return renameFile(temp, path)
}
```

在 `pkg/config/const.go` 增加 `GetLifecycleStorePath() string`，返回 `filepath.Join(daemonPath, "resources.yaml")`；现有 `GetDBPath` 不变。

- [ ] **Step 4: Run tests and commit**

Run: `go test ./pkg/daemon/lifecyclestore ./pkg/lifecycle -v && go build ./...`
Expected: PASS，rename 注入后旧状态仍在。

```bash
git add pkg/daemon/lifecyclestore pkg/config/const.go pkg/lifecycle
git commit -m "feat: add atomic lifecycle state store"
```

---

### Task 3: ResourceManager Ensure, DeleteGraph and Recovery

**Files:**
- Create: `pkg/lifecycle/manager.go`
- Create: `pkg/lifecycle/manager_test.go`

**Interfaces:**
- Consumes: Task 1/2 全部接口。
- Produces: `Manager.Ensure/EnsureGraph/Delete/Observe/Recover/SetCurrentConnection/Snapshot`；fake Adapter 故障点供后续领域测试复用。

- [ ] **Step 1: Write crash-boundary and CleanupPending tests**

```go
package lifecycle

import (
    "context"
    "errors"
    "testing"
)

type fakeAdapter struct {
    ensure Observation
    ensureErr error
    deleteErr error
    observed Observation
    ensureCalls int
    deleteCalls int
}
func (f *fakeAdapter) Ensure(context.Context,*ResourceRecord)(Observation,error){ f.ensureCalls++; return f.ensure,f.ensureErr }
func (f *fakeAdapter) Delete(context.Context,*ResourceRecord) error { f.deleteCalls++; return f.deleteErr }
func (f *fakeAdapter) Observe(context.Context,*ResourceRecord)(Observation,error){ return f.observed,nil }

type memoryStore struct{ state State }
func (m *memoryStore) Snapshot() State { return m.state.Clone() }
func (m *memoryStore) Update(fn func(*State) error) error {
    next:=m.state.Clone()
    if err:=fn(&next);err!=nil{return err}
    next.StoreRevision++
    if err:=ValidateState(next);err!=nil{return err}
    m.state=next
    return nil
}

func TestEnsureFailureRetainsPartialObject(t *testing.T) {
    store := &memoryStore{state:NewState()}
    key := ResourceKey{Kind:KindSyncClone,ID:"sync-a"}
    adapter := &fakeAdapter{ensure:Observation{ObjectRef:ObjectRef{Namespace:"default",Name:"web-sync-a"}},ensureErr:errors.New("wait failed")}
    manager := NewManager(store, map[Kind]Adapter{KindSyncClone:adapter})
    _, err := manager.Ensure(context.Background(), ResourceRecord{Key:key,Phase:PhaseCreating})
    if err == nil { t.Fatal("missing ensure error") }
    got := store.state.Resources[key]
    if got == nil || got.Phase != PhaseCleanupPending || got.ObjectRef.Name != "web-sync-a" { t.Fatalf("state=%+v",got) }
}

func TestDeleteKeepsRequiredDataPlaneForFailedRoute(t *testing.T) {
    store := &memoryStore{state:NewState()}
    conn:=ResourceKey{Kind:KindConnection,ID:"c"}; data:=ResourceKey{Kind:KindDataPlane,ID:"c"}; session:=ResourceKey{Kind:KindSyncSession,ID:"s"}; route:=ResourceKey{Kind:KindSyncRoute,ID:"s"}
    store.state.Resources[conn]=&ResourceRecord{Key:conn,Phase:PhaseActive};store.state.Resources[data]=&ResourceRecord{Key:data,Owner:&conn,Phase:PhaseActive};store.state.Resources[session]=&ResourceRecord{Key:session,Owner:&conn,Phase:PhaseActive};store.state.Resources[route]=&ResourceRecord{Key:route,Owner:&session,Requires:[]ResourceKey{data},Phase:PhaseActive}
    manager:=NewManager(store,map[Kind]Adapter{KindConnection:&fakeAdapter{},KindDataPlane:&fakeAdapter{},KindSyncSession:&fakeAdapter{},KindSyncRoute:&fakeAdapter{deleteErr:errors.New("manager unavailable")}})
    if err:=manager.Delete(context.Background(),conn);err==nil{t.Fatal("missing delete error")}
    if store.state.Resources[data].Phase!=PhaseActive{t.Fatalf("data plane phase=%s",store.state.Resources[data].Phase)}
    if store.state.Resources[conn].Phase!=PhaseCleanupPending{t.Fatalf("connection phase=%s",store.state.Resources[conn].Phase)}
}
```


- [ ] **Step 2: Run tests and confirm failure**

Run: `go test ./pkg/lifecycle -run 'TestEnsureFailure|TestDeleteKeeps' -v`
Expected: FAIL because `NewManager` 未定义。

- [ ] **Step 3: Implement Manager with write-ahead phases and pure Observe**

```go
package lifecycle

import (
    "context"
    "errors"
    "fmt"
    "sync"
    "github.com/google/uuid"
)

type Manager struct { mu sync.Mutex; graphMu sync.Mutex; store Store; adapters map[Kind]Adapter }
func NewManager(store Store, adapters map[Kind]Adapter)*Manager{return &Manager{store:store,adapters:adapters}}
func (m *Manager) Snapshot() State{return m.store.Snapshot()}
func (m *Manager) Observe(ctx context.Context,key ResourceKey)(Observation,error){
    record:=m.store.Snapshot().Resources[key];if record==nil{return Observation{},fmt.Errorf("resource %s not found",key.String())}
    return m.adapters[key.Kind].Observe(ctx,record)
}
func (m *Manager) Ensure(ctx context.Context,record ResourceRecord)(Observation,error){
    m.mu.Lock();defer m.mu.Unlock()
    if record.Owner!=nil{parent:=m.store.Snapshot().Resources[*record.Owner];if parent!=nil&&(parent.Phase==PhaseDeleting||parent.Phase==PhaseCleanupPending){return Observation{},ErrParentDeleting}}
    if record.OperationID==""{record.OperationID=uuid.NewString()}
    adapter:=m.adapters[record.Key.Kind];if adapter==nil{return Observation{},fmt.Errorf("adapter for %s not registered",record.Key.Kind)}
    record.Phase=PhaseCreating;record.Health=HealthUnknown;record.Revision++
    if err:=m.store.Update(func(s *State)error{s.Resources[record.Key]=&record;return nil});err!=nil{return Observation{},err}
    observation,err:=adapter.Ensure(ctx,&record)
    updateErr:=m.store.Update(func(s *State)error{
        current:=s.Resources[record.Key]
        if observation.ObjectRef.IsZero()&&err!=nil{delete(s.Resources,record.Key);return nil}
        if current==nil{current=&record;s.Resources[record.Key]=current}
        current.ObjectRef=observation.ObjectRef;current.Revision++
        if err!=nil{current.Phase=PhaseCleanupPending;current.Health=HealthUnknown;current.LastError=err.Error();return nil}
        current.Phase=PhaseActive;current.Health=observation.Health;current.LastError="";return nil
    })
    return observation,errors.Join(err,updateErr)
}
func (m *Manager) EnsureGraph(ctx context.Context,records []ResourceRecord)error{
    if len(records)==0{return nil}
    m.graphMu.Lock();defer m.graphMu.Unlock()
    combined:=m.store.Snapshot()
    for i:=range records{r:=records[i];combined.Resources[r.Key]=&r}
    order,err:=combined.OwnedDeleteOrder(records[0].Key);if err!=nil{return err}
    for left,right:=0,len(order)-1;left<right;left,right=left+1,right-1{order[left],order[right]=order[right],order[left]}
    byKey:=map[ResourceKey]ResourceRecord{};for _,r:=range records{byKey[r.Key]=r}
    for _,key:=range order{
        record,ok:=byKey[key];if !ok{continue}
        if _,err:=m.Ensure(ctx,record);err!=nil{
            _ = m.mark(records[0].Key,PhaseCleanupPending,err)
            return err
        }
    }
    return nil
}
func (m *Manager) Delete(ctx context.Context,key ResourceKey)error{
    m.mu.Lock();defer m.mu.Unlock()
    order,err:=m.store.Snapshot().OwnedDeleteOrder(key);if err!=nil{return err}
    failed:=map[ResourceKey]bool{};var errs []error
    for _,current:=range order{
        record:=m.store.Snapshot().Resources[current];if record==nil||record.Phase==PhaseRemoved{continue}
        blocked:=false
        for failedKey:=range failed{
            failedRecord:=m.store.Snapshot().Resources[failedKey]
            if failedRecord==nil{continue}
            for _,dep:=range failedRecord.Requires{if dep==current{blocked=true;break}}
        }
        if blocked{failed[current]=true;continue}
        if current==key&&len(failed)>0{m.mark(current,PhaseCleanupPending,ErrDependencyCleanupPending);failed[current]=true;continue}
        if err:=m.deleteOne(ctx,current);err!=nil{failed[current]=true;errs=append(errs,err)}
    }
    return errors.Join(errs...)
}
func (m *Manager) deleteOne(ctx context.Context,key ResourceKey)error{
    record:=m.store.Snapshot().Resources[key];if record==nil{return nil}
    if err:=m.mark(key,PhaseDeleting,nil);err!=nil{return err}
    err:=m.adapters[key.Kind].Delete(ctx,record)
    phase:=PhaseRemoved;if err!=nil{phase=PhaseCleanupPending}
    return errors.Join(err,m.mark(key,phase,err))
}
func (m *Manager) mark(key ResourceKey,phase Phase,cause error)error{return m.store.Update(func(s *State)error{r:=s.Resources[key];if r==nil{return nil};r.Phase=phase;r.Revision++;if cause!=nil{r.LastError=cause.Error()}else if phase!=PhaseCleanupPending{r.LastError=""};return nil})}
func (m *Manager) SetCurrentConnection(id string)error{return m.store.Update(func(s *State)error{if id!=""{key:=ResourceKey{Kind:KindConnection,ID:id};r:=s.Resources[key];if r==nil||r.Phase==PhaseRemoved{return fmt.Errorf("connection %s not found",id)};};s.CurrentConnectionID=id;return nil})}
func (m *Manager) Recover(ctx context.Context)error{
    snapshot:=m.store.Snapshot();var errs []error
    for _,key:=range snapshot.SortedKeys(){r:=snapshot.Resources[key];switch{case r.Phase==PhaseCleanupPending:errs=append(errs,m.Delete(ctx,key));case r.RecoveryPolicy==Recreate&&r.Phase==PhaseActive:_,err:=m.Ensure(ctx,*r);errs=append(errs,err);case r.RecoveryPolicy==ObserveOnly&&r.Phase==PhaseActive:_,err:=m.Observe(ctx,key);errs=append(errs,err)}}
    return errors.Join(errs...)
}
```

此阶段 Manager 的全局操作锁是有意的最小实现；Task 11 会替换为 Connection Gate 与 ResourceKey 锁。

- [ ] **Step 4: Add the remaining crash-boundary cases and run**

在 `manager_test.go` 用相同 fakeAdapter 表驱动覆盖：

```go
tests := []struct{name string; observation Observation; ensureErr error; wantPhase Phase; wantStored bool}{
    {name:"before side effect",ensureErr:errors.New("dial"),wantStored:false},
    {name:"after side effect",observation:Observation{ObjectRef:ObjectRef{Name:"clone"}},ensureErr:errors.New("wait"),wantPhase:PhaseCleanupPending,wantStored:true},
    {name:"created",observation:Observation{ObjectRef:ObjectRef{Name:"clone"},Health:HealthHealthy},wantPhase:PhaseActive,wantStored:true},
}
```

删除表驱动覆盖 NotFound 成功、Delete 返回错误、Removed 后重试跳过，以及 Recover 对 CleanupPending 的重试。
Run: `go test ./pkg/lifecycle -v`
Expected: PASS，Observe 测试中 StoreRevision 不变。

- [ ] **Step 5: Build and commit**

Run: `go build ./... && go vet ./pkg/lifecycle`

```bash
git add pkg/lifecycle/manager.go pkg/lifecycle/manager_test.go
git commit -m "feat: coordinate recoverable lifecycle operations"
```

---

### Task 4: Lossless v1 Migration and Read-only v1/v2 Loading

**Files:**
- Create: `pkg/daemon/lifecyclestore/legacy.go`
- Create: `pkg/daemon/lifecyclestore/legacy_test.go`
- Create: `pkg/daemon/lifecyclestore/payloads.go`

**Interfaces:**
- Produces: `MigrateLegacy(legacyPath,newPath string) error`、`OpenWithMigration(newPath,legacyPath string)(*FileStore,error)`、`ReadEither(primary,legacy string)(lifecycle.State,error)`、`ConnectionPayload`、`SyncPayload`、`SocksPayload`。

- [ ] **Step 1: Write migration tests with real protobuf RequestRaw**

```go
package lifecyclestore

import (
    "os"
    "path/filepath"
    "testing"
    "github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
    "github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
    "google.golang.org/protobuf/proto"
    "sigs.k8s.io/yaml"
)
func TestMigrateLegacyPreservesConnectionAndSync(t *testing.T){
    raw,err:=proto.Marshal(&rpc.ConnectRequest{ConnectionID:"conn-a",ManagerNamespace:"kubevpn",Namespace:"default",EnableSocks:true,SocksListen:"127.0.0.1:1080"});if err!=nil{t.Fatal(err)}
    legacy:=legacyConfig{SchemaVersion:1,SecondaryConnect:[]*legacyRecord{{RequestRaw:raw,ConnectionID:"conn-a",OwnerID:"owner-a",ManagerNamespace:"kubevpn",WorkloadNamespace:"default",Sync:&legacySync{WorkloadNamespace:"default",Workloads:[]string{"deployments/web"},TargetWorkloadNames:map[string]string{"deployments/web":"deployments/web-sync-a"}}}}}
    data,err:=yaml.Marshal(legacy);if err!=nil{t.Fatal(err)}
    dir:=t.TempDir();oldPath:=filepath.Join(dir,"config.yaml");newPath:=filepath.Join(dir,"resources.yaml")
    if err:=os.WriteFile(oldPath,data,0600);err!=nil{t.Fatal(err)}
    if err:=MigrateLegacy(oldPath,newPath);err!=nil{t.Fatal(err)}
    state,err:=Read(newPath);if err!=nil{t.Fatal(err)}
    if state.CurrentConnectionID!="conn-a"{t.Fatalf("current=%q",state.CurrentConnectionID)}
    counts:=map[lifecycle.Kind]int{};for _,r:=range state.Resources{counts[r.Key.Kind]++}
    if counts[lifecycle.KindConnection]!=1||counts[lifecycle.KindSyncSession]!=1||counts[lifecycle.KindSyncClone]!=1||counts[lifecycle.KindManagedSOCKS]!=1{t.Fatalf("counts=%v",counts)}
    backup,err:=os.Stat(oldPath+".v1.backup");if err!=nil||backup.Mode().Perm()!=0600{t.Fatalf("backup=%v %v",backup,err)}
}
```

- [ ] **Step 2: Verify migration test fails**

Run: `go test ./pkg/daemon/lifecyclestore -run TestMigrateLegacy -v`
Expected: FAIL because legacy DTO 和 MigrateLegacy 未定义。

- [ ] **Step 3: Implement versioned payloads and strict migration**

`payloads.go` 定义 JSON 字段与现有 connection_record 相同的 `ConnectionPayload`、`SyncPayload`、`SocksPayload`，并增加 `SourceUID`、`SessionID`、`CloneRef`。`legacy.go` 使用本地 legacy DTO，避免 import `daemon/action`。

```go
func MigrateLegacy(oldPath,newPath string)error{
    data,err:=os.ReadFile(oldPath);if err!=nil{return err}
    jsonData,err:=yaml.YAMLToJSON(data);if err!=nil{return err}
    var legacy legacyConfig
    if err:=json.Unmarshal(jsonData,&legacy);err!=nil{return err}
    if legacy.SchemaVersion<0||legacy.SchemaVersion>1{return fmt.Errorf("unsupported legacy schema %d",legacy.SchemaVersion)}
    state:=lifecycle.NewState()
    for i,record:=range legacy.SecondaryConnect{
        if record==nil||len(record.RequestRaw)==0||record.ConnectionID==""{return fmt.Errorf("invalid legacy record %d",i)}
        var req rpc.ConnectRequest
        if err:=proto.Unmarshal(record.RequestRaw,&req);err!=nil{return fmt.Errorf("decode legacy record %d: %w",i,err)}
        if err:=addLegacyRecord(&state,record,&req);err!=nil{return err}
    }
    if len(legacy.SecondaryConnect)>0{state.CurrentConnectionID=legacy.SecondaryConnect[0].ConnectionID}
    if err:=lifecycle.ValidateState(state);err!=nil{return err}
    if err:=copyPrivateFile(oldPath,oldPath+".v1.backup");err!=nil{return err}
    return writeStateFile(newPath,state)
}
```

`addLegacyRecord` 必须为每条 Connection 创建 TrafficManager、DataPlaneRef、Connection、可选 SOCKS；为旧 Sync 的每个 source 创建 SyncSession、SyncClone 和 SyncRoute，Owner/Requires 按主 spec。`copyPrivateFile` 使用 `os.Open`/`os.OpenFile(O_EXCL,0600)` 和 `io.Copy`，已存在备份时比较内容，不一致则报错而不是覆盖。
将 Task 2 的磁盘编码提取为 `writeStateFile(path,state)`，FileStore.Update 与迁移共用，禁止复制第二套编码。

`ReadEither(primary,legacy)`：primary 存在则 `Read(primary)`；primary 不存在则读取 legacy 并仅在内存转换，不写备份、不写 v2。

```go
func OpenWithMigration(newPath,legacyPath string)(*FileStore,error){
    if _,err:=os.Stat(newPath);err==nil{return Open(newPath)}else if !errors.Is(err,os.ErrNotExist){return nil,err}
    if _,err:=os.Stat(legacyPath);err==nil{if err:=MigrateLegacy(legacyPath,newPath);err!=nil{return nil,err}}else if !errors.Is(err,os.ErrNotExist){return nil,err}
    return Open(newPath)
}
```

- [ ] **Step 4: Add invalid-input tests and run**

表驱动输入必须包含空文档、null record、空 RequestRaw、未来 schema、非法 RequestRaw、重复 ConnectionID。每个用例断言：原文件内容不变、不生成 newPath、不生成备份。
Run: `go test ./pkg/daemon/lifecyclestore -v && go test ./pkg/lifecycle -v`
Expected: PASS。

- [ ] **Step 5: Run phase verification and commit**

Run: `go build ./... && go vet ./pkg/lifecycle ./pkg/daemon/lifecyclestore && go test ./pkg/... && make ut-compile`
Expected: PASS，现有命令测试不受影响。

```bash
git add pkg/daemon/lifecyclestore pkg/config/const.go
git commit -m "feat: migrate legacy connection state into lifecycle graph"
```
