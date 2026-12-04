package action

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"
	"gopkg.in/natefinch/lumberjack.v2"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestCurrentConnectionSurvivesRestart(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	env.AddConnection("conn-b")
	if err := env.UseConnection("conn-a"); err != nil {
		t.Fatal(err)
	}

	env.RestartUserDaemonWithoutRunningSyncthing()

	if got := env.CurrentConnection(); got != "conn-a" {
		t.Fatalf("current=%q, want persisted conn-a", got)
	}
	reopened, err := lifecyclestore.Open(env.storePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Snapshot().CurrentConnectionID; got != "conn-a" {
		t.Fatalf("stored current=%q, want conn-a", got)
	}
}

func TestConnectionReplayPreservesPreviouslySelectedConnection(t *testing.T) {
	store := &actionSyncStore{state: lifecycle.NewState()}
	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: "manager/" + config.ConfigMapPodTrafficManager}
	connectionA := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	connectionB := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-b"}
	if err := store.Update(func(state *lifecycle.State) error {
		state.CurrentConnectionID = connectionA.ID
		state.Resources[managerKey] = &lifecycle.ResourceRecord{Key: managerKey, Scope: lifecycle.ScopeCluster, Phase: lifecycle.PhaseActive}
		for _, key := range []lifecycle.ResourceKey{connectionA, connectionB} {
			state.Resources[key] = &lifecycle.ResourceRecord{
				Key: key, Scope: lifecycle.ScopeDaemon, Requires: []lifecycle.ResourceKey{managerKey},
				Phase: lifecycle.PhaseActive, RecoveryPolicy: lifecycle.Recreate,
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	controlA := &handler.ConnectOptions{ConnectionID: connectionA.ID, ManagerNamespace: "manager"}
	controlB := &handler.ConnectOptions{ConnectionID: connectionB.ID, ManagerNamespace: "manager"}
	svr := &Server{
		resourceStore: store,
		registry:      connectionRegistry{list: []handler.Connection{controlA}, currentID: connectionA.ID},
		sudoHealth:    map[string]tunIP{},
	}
	adapter := ConnectionAdapter{server: svr, publish: func(context.Context, *controlSessionOperation) error {
		svr.registry.add(controlB, false)
		return nil
	}}
	svr.resources = lifecycle.NewManager(store, map[lifecycle.Kind]lifecycle.Adapter{lifecycle.KindConnection: adapter})
	resp := &fakeConnectServer{ctx: metadata.NewIncomingContext(context.Background(), metadata.Pairs(connectionRestoreMetadataKey, "true"))}
	operation := &controlSessionOperation{connect: controlB, resp: resp}
	if _, err := svr.resources.Ensure(withControlSessionOperation(context.Background(), operation), *store.Snapshot().Resources[connectionB]); err != nil {
		t.Fatal(err)
	}
	if got := store.Snapshot().CurrentConnectionID; got != connectionA.ID {
		t.Fatalf("replay changed stored current to %q, want conn-a", got)
	}
	if err := svr.restoreCurrentConnection(); err != nil {
		t.Fatal(err)
	}
	if _, current := svr.registry.snapshot(); current != connectionA.ID {
		t.Fatalf("runtime current=%q, want persisted conn-a", current)
	}
	if got := store.Snapshot().CurrentConnectionID; got != connectionA.ID {
		t.Fatalf("stored current=%q, want conn-a", got)
	}
}

func TestConnectionUseStoreFailureKeepsRuntimeSelection(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	env.AddConnection("conn-b")
	if err := env.UseConnection("conn-b"); err != nil {
		t.Fatal(err)
	}
	storeErr := errors.New("store is read-only")
	failedStore := &selectionFailStore{Store: env.store, err: storeErr}
	env.svr.resourceStore = failedStore
	env.svr.resources = lifecycle.NewManager(failedStore, nil)

	err := env.UseConnection("conn-a")
	if !errors.Is(err, storeErr) {
		t.Fatalf("ConnectionUse error=%v, want store failure", err)
	}
	if got := env.CurrentConnection(); got != "conn-b" {
		t.Fatalf("runtime selection changed to %q after failed persistence", got)
	}
	if got := env.store.Snapshot().CurrentConnectionID; got != "conn-b" {
		t.Fatalf("stored selection changed to %q after failed persistence", got)
	}
}

func TestCurrentConnectionAfterDeleteUsesFirstActiveStoreRecord(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	env.AddConnection("conn-b")
	env.addConnectionForPartialDisconnect("conn-c")
	pendingKey := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-c"}
	if err := env.store.Update(func(state *lifecycle.State) error {
		state.Resources[pendingKey].Phase = lifecycle.PhaseCleanupPending
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.UseConnection("conn-a"); err != nil {
		t.Fatal(err)
	}

	if err := env.Disconnect("conn-a"); err != nil {
		t.Fatal(err)
	}
	if got := env.CurrentConnection(); got != "conn-b" {
		t.Fatalf("runtime current=%q, want first active conn-b", got)
	}
	if got := env.store.Snapshot().CurrentConnectionID; got != "conn-b" {
		t.Fatalf("stored current=%q, want first active conn-b", got)
	}
}

func TestCurrentConnectionAfterLastDeleteIsEmptyAndManagerSurvives(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	if err := env.UseConnection("conn-a"); err != nil {
		t.Fatal(err)
	}
	if err := env.Disconnect("conn-a"); err != nil {
		t.Fatal(err)
	}
	if got := env.CurrentConnection(); got != "" {
		t.Fatalf("runtime current=%q, want empty", got)
	}
	if got := env.store.Snapshot().CurrentConnectionID; got != "" {
		t.Fatalf("stored current=%q, want empty", got)
	}
	if got := env.ResourcePhase(lifecycle.KindTrafficManager, env.managerKey.ID); got != lifecycle.PhaseActive {
		t.Fatalf("last disconnect changed shared manager phase to %s", got)
	}
	env.AssertNotEvent("delete-traffic-manager")
}

func TestUninstallReportsManagerSuccessAndCloneFailure(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	cloneErr := errors.New("clone delete failed")
	env.Adapters.SetDeleteError(lifecycle.KindSyncClone, cloneErr)

	err := env.Uninstall("conn-a")
	if !errors.Is(err, config.ErrCleanupFailed) || !errors.Is(err, cloneErr) {
		t.Fatalf("error=%v, want cleanup classification and clone cause", err)
	}
	if !env.TrafficManagerDeleted() {
		t.Fatal("manager deletion was not attempted")
	}
	if !env.ConnectionCleanupPending("conn-a") {
		t.Fatal("retry metadata missing")
	}
}

func TestUninstallJoinsConnectionAndManagerFailures(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	cloneErr := errors.New("clone delete failed")
	managerErr := errors.New("manager delete failed")
	env.Adapters.SetDeleteError(lifecycle.KindSyncClone, cloneErr)
	env.Adapters.SetDeleteError(lifecycle.KindTrafficManager, managerErr)

	err := env.Uninstall("conn-a")
	for _, want := range []error{config.ErrCleanupFailed, cloneErr, managerErr} {
		if !errors.Is(err, want) {
			t.Fatalf("error=%v, want joined cause %v", err, want)
		}
	}
	if !env.TrafficManagerDeleted() {
		t.Fatal("manager deletion was not attempted after connection failure")
	}
}

func TestUninstallStoreFailureStillDeletesTrafficManager(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	storeErr := errors.New("store unavailable")
	env.svr.resourceStore = nil
	env.svr.resources = nil
	env.svr.openResourceStore = func() (lifecycle.Store, error) { return nil, storeErr }
	clientset := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "manager", Name: config.ConfigMapPodTrafficManager,
	}})

	err := env.svr.uninstall(context.Background(), "conn-a", clientset, "manager", nil)
	if !errors.Is(err, config.ErrCleanupFailed) || !errors.Is(err, storeErr) {
		t.Fatalf("error=%v, want cleanup classification and Store cause", err)
	}
	if got := env.controlCleanupCalls.Load(); got != 0 {
		t.Fatalf("connection-only cleanup ran %d times with live sync state", got)
	}
	if !env.ConnectionExists("conn-a") || env.control.GetSyncSessions()[env.sessionID] == nil || env.svr.getSyncRuntime(env.sessionID) == nil {
		t.Fatal("Store-open failure discarded graph-owned retry state")
	}
	env.AssertNotEvent("leave-sync-route")
	env.AssertNotEvent("delete-sync-clone")
	_, getErr := clientset.AppsV1().Deployments("manager").Get(context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{})
	if !apierrors.IsNotFound(getErr) {
		t.Fatalf("traffic manager deletion was not attempted after Store failure: %v", getErr)
	}
}

func TestUninstallReturnsKubernetesDeletionFailure(t *testing.T) {
	deleteErr := errors.New("deployment delete failed")
	clientset := fake.NewSimpleClientset()
	clientset.PrependReactor("delete", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, deleteErr
	})

	err := Uninstall(context.Background(), clientset, "manager")
	if !errors.Is(err, deleteErr) {
		t.Fatalf("Uninstall error=%v, want Kubernetes deletion cause", err)
	}
}

func TestQuitAttemptsEveryGraphAndPreservesRetryState(t *testing.T) {
	env := newConnectedSyncEnv(t, "conn-a")
	legacy := []byte("legacy migration source")
	if err := os.WriteFile(config.GetDBPath(), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	env.AddConnection("conn-b")
	cloneErr := errors.New("clone delete failed")
	env.Adapters.SetDeleteError(lifecycle.KindSyncClone, cloneErr)
	var canceled atomic.Bool
	env.svr.SetCancel(func() { canceled.Store(true) })

	referenced, err := os.CreateTemp(config.GetTempPath(), "referenced-kubeconfig-*")
	if err != nil {
		t.Fatal(err)
	}
	referencedPath := referenced.Name()
	_ = referenced.Close()
	unreferenced, err := os.CreateTemp(config.GetTempPath(), "unreferenced-kubeconfig-*")
	if err != nil {
		t.Fatal(err)
	}
	unreferencedPath := unreferenced.Name()
	_ = unreferenced.Close()
	t.Cleanup(func() {
		_ = os.Remove(referencedPath)
		_ = os.Remove(unreferencedPath)
	})
	tempKey := lifecycle.ResourceKey{Kind: lifecycle.KindTempKubeconfig, ID: referencedPath}
	if err = env.store.Update(func(state *lifecycle.State) error {
		state.Resources[tempKey] = &lifecycle.ResourceRecord{
			Key: tempKey, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseActive,
			ObjectRef: lifecycle.ObjectRef{Path: referencedPath},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	resp := &fakeQuitServer{ctx: context.Background()}
	err = env.svr.Quit(resp)
	if !errors.Is(err, cloneErr) {
		t.Fatalf("Quit error=%v, want clone cleanup failure", err)
	}
	if !canceled.Load() {
		t.Fatal("Quit did not cancel the daemon after cleanup")
	}
	if got := env.ResourcePhase(lifecycle.KindConnection, "conn-a"); got != lifecycle.PhaseCleanupPending {
		t.Fatalf("failed connection phase=%s, want CleanupPending", got)
	}
	if got := env.ResourcePhase(lifecycle.KindConnection, "conn-b"); got != lifecycle.PhaseRemoved {
		t.Fatalf("independent connection phase=%s, want Removed", got)
	}
	if env.ConnectionExists("conn-b") || !env.ConnectionExists("conn-a") {
		t.Fatal("Quit did not retain only the failed runtime retry handle")
	}
	if !env.ConnectionCleanupPending("conn-a") {
		t.Fatal("Quit did not preserve cleanup-pending Store metadata")
	}
	content, readErr := os.ReadFile(config.GetDBPath())
	if readErr != nil || !bytes.Equal(content, legacy) {
		t.Fatalf("quit rewrote the legacy database: %q, %v", content, readErr)
	}
	if _, err = os.Stat(referencedPath); err != nil {
		t.Fatalf("referenced temporary file was removed: %v", err)
	}
	if _, err = os.Stat(unreferencedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced temporary file still exists: %v", err)
	}
	if strings.Contains(strings.Join(resp.sent, "\n"), "Cleaned up") {
		t.Fatalf("partial Quit emitted blanket cleanup success: %q", resp.sent)
	}
}

func TestQuitDoesNotRepeatCleanup(t *testing.T) {
	preserveDBFile(t)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "quit-once.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{
		LogFile:       logFile,
		resourceStore: &actionSyncStore{state: lifecycle.NewState()},
	}
	var cancelCalls atomic.Int32
	svr.SetCancel(func() { cancelCalls.Add(1) })
	dbPath := config.GetDBPath()
	if err := os.WriteFile(dbPath, []byte("first cleanup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svr.Quit(nil); err != nil {
		t.Fatalf("first Quit: %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first Quit did not clean persisted state: %v", err)
	}

	if err := os.WriteFile(dbPath, []byte("must survive a repeated quit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svr.Quit(nil); err != nil {
		t.Fatalf("second Quit: %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("second Quit repeated resource cleanup: %v", err)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("Cancel calls=%d, want exactly one", got)
	}
}

func TestQuitConcurrentCallersWaitForSingleCleanupResult(t *testing.T) {
	preserveDBFile(t)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "quit-concurrent.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	cleanupErr := errors.New("cleanup pending")
	var openCalls, cancelCalls atomic.Int32
	svr := &Server{LogFile: logFile}
	svr.openResourceStore = func() (lifecycle.Store, error) {
		openCalls.Add(1)
		return nil, cleanupErr
	}
	cancelStarted := make(chan struct{})
	releaseCancel := make(chan struct{})
	var cancelStartedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCancel) }) }
	defer release()
	svr.SetCancel(func() {
		cancelCalls.Add(1)
		cancelStartedOnce.Do(func() { close(cancelStarted) })
		<-releaseCancel
	})

	firstDone := make(chan error, 1)
	go func() { firstDone <- svr.Quit(nil) }()
	select {
	case <-cancelStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first Quit did not reach daemon cancellation")
	}
	secondDone := make(chan error, 1)
	go func() { secondDone <- svr.Quit(nil) }()
	select {
	case err := <-secondDone:
		t.Fatalf("concurrent Quit returned before the first cleanup completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()

	for name, done := range map[string]<-chan error{"first": firstDone, "second": secondDone} {
		select {
		case err := <-done:
			if !errors.Is(err, cleanupErr) || !errors.Is(err, config.ErrCleanupFailed) {
				t.Fatalf("%s Quit error=%v, want shared cleanup failure", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s Quit did not return after cleanup completed", name)
		}
	}
	if got := openCalls.Load(); got != 1 {
		t.Fatalf("lifecycle cleanup opened Store %d times, want exactly one", got)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("Cancel calls=%d, want exactly one", got)
	}
}

func quitResult(svr *Server) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("quit escaped with panic: %v", recovered)
		}
	}()
	return svr.Quit(nil)
}

func TestQuitCleanupPanicIsSharedAndCancelsDaemon(t *testing.T) {
	preserveDBFile(t)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "quit-cleanup-panic.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{LogFile: logFile}
	var openCalls, cancelCalls atomic.Int32
	svr.openResourceStore = func() (lifecycle.Store, error) {
		openCalls.Add(1)
		panic("cleanup exploded")
	}
	canceled := make(chan struct{})
	svr.SetCancel(func() {
		cancelCalls.Add(1)
		close(canceled)
	})

	firstErr := quitResult(svr)
	if firstErr == nil {
		t.Fatal("cleanup panic returned a successful first Quit")
	}
	secondErr := quitResult(svr)
	if secondErr == nil {
		t.Fatal("cleanup panic was forgotten by the second Quit")
	}
	if firstErr.Error() != secondErr.Error() {
		t.Fatalf("Quit panic results differ: first=%q second=%q", firstErr, secondErr)
	}
	if got := openCalls.Load(); got != 1 {
		t.Fatalf("panicking cleanup ran %d times, want exactly one", got)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("Cancel calls after cleanup panic=%d, want exactly one", got)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("cleanup panic did not invoke daemon cancellation")
	}
}

func TestQuitCancelPanicIsSharedAndNotRepeated(t *testing.T) {
	preserveDBFile(t)
	logFile := &lumberjack.Logger{Filename: filepath.Join(t.TempDir(), "quit-cancel-panic.log")}
	t.Cleanup(func() { _ = logFile.Close() })
	svr := &Server{
		LogFile:       logFile,
		resourceStore: &actionSyncStore{state: lifecycle.NewState()},
	}
	var cancelCalls atomic.Int32
	svr.SetCancel(func() {
		cancelCalls.Add(1)
		panic("cancel exploded")
	})

	firstErr := quitResult(svr)
	if firstErr == nil {
		t.Fatal("Cancel panic returned a successful first Quit")
	}
	secondErr := quitResult(svr)
	if secondErr == nil {
		t.Fatal("Cancel panic was forgotten by the second Quit")
	}
	if firstErr.Error() != secondErr.Error() {
		t.Fatalf("Cancel panic results differ: first=%q second=%q", firstErr, secondErr)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("panicking Cancel ran %d times, want exactly one", got)
	}
}

type trafficManagerTestAdapter struct {
	env *disconnectGraphEnv
}

func (a trafficManagerTestAdapter) Ensure(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{}, nil
}

func (a trafficManagerTestAdapter) Delete(context.Context, *lifecycle.ResourceRecord) error {
	a.env.record("delete-traffic-manager")
	return nil
}

func (a trafficManagerTestAdapter) Observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{ObjectRef: record.ObjectRef, Health: record.Health, Revision: record.Revision}, nil
}

func selectionTestStore(connections ...handler.Connection) *actionSyncStore {
	store := &actionSyncStore{state: lifecycle.NewState()}
	for _, connection := range connections {
		key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connection.GetConnectionID()}
		store.state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Scope: lifecycle.ScopeDaemon, Phase: lifecycle.PhaseActive}
	}
	return store
}

type selectionFailStore struct {
	lifecycle.Store
	err error
}

func (s *selectionFailStore) Update(func(*lifecycle.State) error) error { return s.err }

func (e *disconnectGraphEnv) AddConnection(connectionID string) {
	e.t.Helper()
	e.addConnectionForPartialDisconnect(connectionID)
}

func (e *disconnectGraphEnv) UseConnection(connectionID string) error {
	_, err := e.svr.ConnectionUse(context.Background(), &rpc.ConnectionUseRequest{ConnectionID: connectionID})
	return err
}

func (e *disconnectGraphEnv) CurrentConnection() string {
	_, current := e.svr.registry.snapshot()
	return current
}

func (e *disconnectGraphEnv) RestartUserDaemonWithoutRunningSyncthing() {
	e.t.Helper()
	connections, _ := e.svr.registry.snapshot()
	reopened, err := lifecyclestore.Open(e.storePath)
	if err != nil {
		e.t.Fatal(err)
	}
	next := &Server{
		LogFile:       e.svr.LogFile,
		resourceStore: reopened,
		registry:      connectionRegistry{list: slices.Clone(connections)},
	}
	e.svr = next
	if _, err = next.lifecycleResources(); err != nil {
		e.t.Fatal(err)
	}
	if err = next.restoreCurrentConnection(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *disconnectGraphEnv) Uninstall(connectionID string) error {
	return e.svr.uninstall(context.Background(), connectionID, nil, "manager", nil)
}

func (e *disconnectGraphEnv) TrafficManagerDeleted() bool {
	return slices.Contains(e.Events(), "delete-traffic-manager")
}

func (e *disconnectGraphEnv) ConnectionCleanupPending(connectionID string) bool {
	return e.ResourcePhase(lifecycle.KindConnection, connectionID) == lifecycle.PhaseCleanupPending
}
