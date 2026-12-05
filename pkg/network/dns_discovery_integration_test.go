//go:build !windows

package network

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestIntegrationDNSDiscoveryFallsBackToNamespacedServiceLists(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	clientset.Fake.PrependReactor("list", "services", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		if action.(k8stesting.ListAction).GetNamespace() == corev1.NamespaceAll {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "", errors.New("cluster-wide service discovery denied"))
		}
		return false, nil, nil
	})
	nm := newNMWithFakeClient(clientset, "kubevpn")

	_, services := nm.discoverDNSMetadata(context.Background())
	if len(services) != 1 || services[0].Namespace != "default" || services[0].Name != "details" {
		t.Fatalf("namespaced Service List fallback did not preserve DNS hosts discovery: %+v", services)
	}
}

func TestIntegrationDNSDiscoverySurvivesNamespaceListFailure(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "kubevpn-traffic-manager", Namespace: "kubevpn"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.50"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "details", Namespace: "default"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.100"}},
	)
	clientset.Fake.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "", errors.New("namespace discovery denied"))
	})
	nm := newNMWithFakeClient(clientset, "kubevpn")

	namespaces, services := nm.discoverDNSMetadata(context.Background())

	if len(namespaces) == 0 || namespaces[0] != "kubevpn" {
		t.Fatalf("workload namespace must remain first, got %v", namespaces)
	}
	if !slices.Contains(namespaces, "default") {
		t.Fatalf("service discovery must recover a namespace omitted by namespace listing: %v", namespaces)
	}
	foundDetails := false
	for _, service := range services {
		if service.Namespace == "default" && service.Name == "details" && service.Spec.ClusterIP == "10.96.0.100" {
			foundDetails = true
			break
		}
	}
	if !foundDetails {
		t.Fatalf("initial hosts discovery did not return default/details: %+v", services)
	}
	search := ExtendSearchDomains([]string{"kubevpn.svc.cluster.local", "svc.cluster.local", "cluster.local"}, namespaces)
	if !slices.Contains(search, "default.svc.cluster.local") {
		t.Fatalf("recovered service namespace was not added to DNS search domains: %v", search)
	}
}
