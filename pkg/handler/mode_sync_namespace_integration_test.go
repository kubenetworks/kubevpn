//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
)

func prepareAuthorsNamespace(t *testing.T, u *ut, namespace string) func() {
	t.Helper()
	ctx := context.Background()
	_, err := u.clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create test namespace %s: %v", namespace, err)
	}
	var namespaceCleanupOnce sync.Once
	cleanupNamespace := func() {
		namespaceCleanupOnce.Do(func() {
			if err := u.clientset.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{}); err != nil {
				t.Errorf("delete test namespace %s: %v", namespace, err)
			}
		})
	}
	t.Cleanup(cleanupNamespace)

	deployment, err := u.clientset.AppsV1().Deployments(u.namespace).Get(ctx, "authors", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deployment = deployment.DeepCopy()
	deployment.ObjectMeta = metav1.ObjectMeta{
		Name: deployment.Name, Namespace: namespace,
		Labels: deployment.Labels, Annotations: deployment.Annotations,
	}
	deployment.Status = appsv1.DeploymentStatus{}
	if _, err = u.clientset.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create authors deployment in test namespace %s: %v", namespace, err)
	}

	service, err := u.clientset.CoreV1().Services(u.namespace).Get(ctx, "authors", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	service = service.DeepCopy()
	service.ObjectMeta = metav1.ObjectMeta{
		Name: service.Name, Namespace: namespace,
		Labels: service.Labels, Annotations: service.Annotations,
	}
	service.Spec.ClusterIP = ""
	service.Spec.ClusterIPs = nil
	service.Status = corev1.ServiceStatus{}
	if _, err = u.clientset.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create authors service in test namespace %s: %v", namespace, err)
	}

	rolloutCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(rolloutCtx, "kubectl", "-n", namespace, "rollout", "status", "deployment/authors", "--timeout=4m")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("authors rollout in %s: %v\n%s", namespace, err, output)
	}
	return cleanupNamespace
}

func registerSyncNamespaceCleanup(t *testing.T, namespace string) func() {
	t.Helper()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			// UnsyncRequest has no namespace. The shared source alias is ambiguous
			// once the same workload is synced in two namespaces, so clean up through
			// this namespace's unique clone path instead.
			selector := syncNamespaceCloneSelector(t, namespace)
			if selector == "" {
				return
			}
			cmd := exec.Command("kubevpn", "unsync", selector)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("unsync %s in %s: %v\n%s", selector, namespace, err, output)
			}
		})
	}
	t.Cleanup(cleanup)
	return cleanup
}

func syncNamespaceCloneSelector(t *testing.T, namespace string) string {
	t.Helper()
	_, current := readCurrentSyncNamespaceConnection(t)
	var selectors []string
	for _, syncStatus := range current.SyncList {
		if syncStatus == nil || syncStatus.Workload != "deploy/authors" || syncStatus.Namespace != namespace {
			continue
		}
		if len(syncStatus.RuleList) != 1 || syncStatus.RuleList[0] == nil || syncStatus.RuleList[0].DstWorkload == "" {
			t.Errorf("sync status for %s in %s has no unique clone path: %+v", syncStatus.Workload, namespace, syncStatus.RuleList)
			return ""
		}
		selectors = append(selectors, syncStatus.RuleList[0].DstWorkload)
	}
	if len(selectors) == 0 {
		return ""
	}
	if len(selectors) > 1 {
		t.Errorf("sync status for %s in %s has multiple clone paths: %v", "deploy/authors", namespace, selectors)
		return ""
	}
	return selectors[0]
}

type syncNamespaceStatus struct {
	CurrentConnectionID string
	List                []*syncNamespaceConnection
}

type syncNamespaceConnection struct {
	ConnectionID string
	SyncList     []*syncNamespaceSync
}

type syncNamespaceSync struct {
	Namespace string
	Workload  string
	RuleList  []*syncRule
}

func readSyncNamespaceStatus(t *testing.T) syncNamespaceStatus {
	t.Helper()
	output, err := exec.Command("kubevpn", "status", "-o", "json").CombinedOutput()
	if err != nil {
		t.Fatalf("read sync status: %v\n%s", err, output)
	}
	var statuses syncNamespaceStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatalf("decode sync status: %v\n%s", err, output)
	}
	return statuses
}

func readCurrentSyncNamespaceConnection(t *testing.T) (string, *syncNamespaceConnection) {
	t.Helper()
	statuses := readSyncNamespaceStatus(t)
	if statuses.CurrentConnectionID == "" {
		t.Fatal("sync status has no current connection ID")
	}
	var current *syncNamespaceConnection
	for _, connection := range statuses.List {
		if connection == nil || connection.ConnectionID != statuses.CurrentConnectionID {
			continue
		}
		if current != nil {
			t.Fatalf("duplicate current connection %s in sync status", statuses.CurrentConnectionID)
		}
		current = connection
	}
	if current == nil {
		t.Fatalf("current connection %s is absent from sync status", statuses.CurrentConnectionID)
	}
	return statuses.CurrentConnectionID, current
}

func (u *ut) checkCrossNamespaceSyncStatus(t *testing.T) {
	otherNamespace := fmt.Sprintf("sync-status-e2e-%s", uuid.NewUUID())
	if u.clientset == nil {
		if existing := readSyncNamespaceStatus(t); len(existing.List) != 0 {
			t.Fatalf("standalone sync status test requires no existing connections; refusing to replace or quit %d connection(s)", len(existing.List))
		}
		u.init(t)
		var quitOnce sync.Once
		t.Cleanup(func() {
			quitOnce.Do(func() {
				if output, err := exec.Command("kubevpn", "quit").CombinedOutput(); err != nil {
					t.Errorf("quit standalone sync status connection: %v\n%s", err, output)
				}
			})
		})
		u.kubevpnConnect(t)
	}

	connectionID, current := readCurrentSyncNamespaceConnection(t)
	for _, syncStatus := range current.SyncList {
		if syncStatus != nil && syncStatus.Workload == "deploy/authors" {
			t.Fatalf("current connection %s already has a deploy/authors sync session; refusing to reuse or remove it", connectionID)
		}
	}

	unsyncDefault := registerSyncNamespaceCleanup(t, u.namespace)
	u.kubevpnSyncWithFullProxy(t)
	cleanupNamespace := prepareAuthorsNamespace(t, u, otherNamespace)

	path := u.writeTempFile(t)
	args := []string{
		"sync", "deploy/authors", "--namespace", otherNamespace,
		"--sync", fmt.Sprintf("%s:/app/test", filepath.Dir(path)),
		"-c", "authors", "--target-image", "ghcr.io/kubenetworks/authors:latest",
	}
	unsyncOther := registerSyncNamespaceCleanup(t, otherNamespace)
	runSyncCommand(t, context.Background(), u.clientset, args)

	statusConnectionID, current := readCurrentSyncNamespaceConnection(t)
	if statusConnectionID != connectionID {
		t.Fatalf("current connection changed during sync status test: before=%s after=%s", connectionID, statusConnectionID)
	}
	found := map[string]int{}
	targetEntries := 0
	for _, syncStatus := range current.SyncList {
		if syncStatus == nil || syncStatus.Workload != "deploy/authors" {
			continue
		}
		targetEntries++
		found[syncStatus.Namespace]++
	}
	if targetEntries != 2 || len(found) != 2 || found[u.namespace] != 1 || found[otherNamespace] != 1 {
		t.Fatalf("current connection %s deploy/authors sync entries = %+v (count %d), want exactly one each in %s and %s; all syncs=%+v",
			connectionID, found, targetEntries, u.namespace, otherNamespace, current.SyncList)
	}

	unsyncOther()
	unsyncDefault()
	cleanupNamespace()
}
