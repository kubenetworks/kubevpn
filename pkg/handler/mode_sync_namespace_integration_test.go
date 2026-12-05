//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func prepareAuthorsNamespace(t *testing.T, u *ut, namespace string) {
	t.Helper()
	ctx := context.Background()
	_, err := u.clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = u.clientset.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{})
	})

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
	if _, err = u.clientset.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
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
	if _, err = u.clientset.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}

	rolloutCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(rolloutCtx, "kubectl", "-n", namespace, "rollout", "status", "deployment/authors", "--timeout=4m")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("authors rollout in %s: %v\n%s", namespace, err, output)
	}
}

func (u *ut) checkCrossNamespaceSyncStatus(t *testing.T) {
	const otherNamespace = "sync-status-e2e"
	if u.clientset == nil {
		u.init(t)
		u.kubevpnConnect(t)
		t.Cleanup(func() {
			_ = exec.Command("kubevpn", "quit").Run()
		})
	}
	u.kubevpnSyncWithFullProxy(t)
	prepareAuthorsNamespace(t, u, otherNamespace)

	path := u.writeTempFile(t)
	args := []string{
		"sync", "deploy/authors", "--namespace", otherNamespace,
		"--sync", fmt.Sprintf("%s:/app/test", filepath.Dir(path)),
		"-c", "authors", "--target-image", "ghcr.io/kubenetworks/authors:latest",
	}
	runSyncCommand(t, context.Background(), u.clientset, args)

	output, err := exec.Command("kubevpn", "status", "-o", "json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, connection := range statuses.List {
		for _, sync := range connection.SyncList {
			if sync.Workload == "deploy/authors" {
				found[sync.Namespace] = true
			}
		}
	}
	if !found[u.namespace] || !found[otherNamespace] {
		t.Fatalf("cross-namespace sync status namespaces = %v, want %s and %s; output=%s", found, u.namespace, otherNamespace, output)
	}

	for _, namespace := range []string{u.namespace, otherNamespace} {
		cmd := exec.Command("kubevpn", "unsync", "deploy/authors", "--namespace", namespace)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("unsync in %s: %v\n%s", namespace, err, output)
		}
	}
}
