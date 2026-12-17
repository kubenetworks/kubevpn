package manager

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/workload"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestGenServiceAccount(t *testing.T) {
	namespace := "test-ns"
	sa := genServiceAccount(namespace)

	if sa.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected name %q, got %q", config.ConfigMapPodTrafficManager, sa.Name)
	}
	if sa.Namespace != namespace {
		t.Fatalf("expected namespace %q, got %q", namespace, sa.Namespace)
	}
	if sa.AutomountServiceAccountToken == nil || !*sa.AutomountServiceAccountToken {
		t.Fatal("expected AutomountServiceAccountToken to be true")
	}
}

func TestGenRole(t *testing.T) {
	namespace := "test-ns"
	role := genRole(namespace)

	if role.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected name %q, got %q", config.ConfigMapPodTrafficManager, role.Name)
	}
	if role.Namespace != namespace {
		t.Fatalf("expected namespace %q, got %q", namespace, role.Namespace)
	}
	// Rule 0: configmaps/secrets; Rules 1-2: CIDR detection.
	if len(role.Rules) != 3 {
		t.Fatalf("expected 3 rules, got %d", len(role.Rules))
	}

	rule := role.Rules[0]
	expectedVerbs := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	if len(rule.Verbs) != len(expectedVerbs) {
		t.Fatalf("expected %d verbs, got %d", len(expectedVerbs), len(rule.Verbs))
	}
	for i, v := range expectedVerbs {
		if rule.Verbs[i] != v {
			t.Fatalf("expected verb %q at index %d, got %q", v, i, rule.Verbs[i])
		}
	}

	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "" {
		t.Fatalf("expected APIGroups [\"\"], got %v", rule.APIGroups)
	}

	expectedResources := []string{"configmaps", "secrets"}
	if len(rule.Resources) != len(expectedResources) {
		t.Fatalf("expected %d resources, got %d", len(expectedResources), len(rule.Resources))
	}
	for i, r := range expectedResources {
		if rule.Resources[i] != r {
			t.Fatalf("expected resource %q at index %d, got %q", r, i, rule.Resources[i])
		}
	}

	if len(rule.ResourceNames) != 1 || rule.ResourceNames[0] != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected ResourceNames [%q], got %v", config.ConfigMapPodTrafficManager, rule.ResourceNames)
	}
}

func TestGenRoleBinding(t *testing.T) {
	namespace := "test-ns"
	rb := genRoleBinding(namespace)

	if rb.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected name %q, got %q", config.ConfigMapPodTrafficManager, rb.Name)
	}
	if rb.Namespace != namespace {
		t.Fatalf("expected namespace %q, got %q", namespace, rb.Namespace)
	}

	// Subjects
	if len(rb.Subjects) != 1 {
		t.Fatalf("expected 1 subject, got %d", len(rb.Subjects))
	}
	subj := rb.Subjects[0]
	if subj.Kind != "ServiceAccount" {
		t.Fatalf("expected subject kind %q, got %q", "ServiceAccount", subj.Kind)
	}
	if subj.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected subject name %q, got %q", config.ConfigMapPodTrafficManager, subj.Name)
	}
	if subj.Namespace != namespace {
		t.Fatalf("expected subject namespace %q, got %q", namespace, subj.Namespace)
	}

	// RoleRef
	if rb.RoleRef.APIGroup != "rbac.authorization.k8s.io" {
		t.Fatalf("expected roleRef APIGroup %q, got %q", "rbac.authorization.k8s.io", rb.RoleRef.APIGroup)
	}
	if rb.RoleRef.Kind != "Role" {
		t.Fatalf("expected roleRef kind %q, got %q", "Role", rb.RoleRef.Kind)
	}
	if rb.RoleRef.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected roleRef name %q, got %q", config.ConfigMapPodTrafficManager, rb.RoleRef.Name)
	}
}

func TestGenService(t *testing.T) {
	namespace := "test-ns"
	svc := genService(namespace)

	if svc.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected name %q, got %q", config.ConfigMapPodTrafficManager, svc.Name)
	}
	if svc.Namespace != namespace {
		t.Fatalf("expected namespace %q, got %q", namespace, svc.Namespace)
	}
	if svc.Spec.Type != v1.ServiceTypeClusterIP {
		t.Fatalf("expected service type %q, got %q", v1.ServiceTypeClusterIP, svc.Spec.Type)
	}

	// Selector
	if svc.Spec.Selector["app"] != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected selector app=%q, got %q", config.ConfigMapPodTrafficManager, svc.Spec.Selector["app"])
	}

	// 4 ports: TCP 10801, TCP 10802, TCP 9002, UDP 53
	if len(svc.Spec.Ports) != 4 {
		t.Fatalf("expected 4 ports, got %d", len(svc.Spec.Ports))
	}

	type portCase struct {
		name     string
		port     int32
		protocol v1.Protocol
	}
	expected := []portCase{
		{config.PortNameTCP, 10801, v1.ProtocolTCP},
		{config.PortNameUDP, 10802, v1.ProtocolTCP},
		{config.PortNameEnvoy, 9002, v1.ProtocolTCP},
		{config.PortNameDNS, 53, v1.ProtocolUDP},
	}
	for i, e := range expected {
		p := svc.Spec.Ports[i]
		if p.Name != e.name {
			t.Errorf("port[%d]: expected name %q, got %q", i, e.name, p.Name)
		}
		if p.Port != e.port {
			t.Errorf("port[%d]: expected port %d, got %d", i, e.port, p.Port)
		}
		if p.Protocol != e.protocol {
			t.Errorf("port[%d]: expected protocol %q, got %q", i, e.protocol, p.Protocol)
		}
		if p.TargetPort.IntValue() != int(e.port) {
			t.Errorf("port[%d]: expected targetPort %d, got %d", i, e.port, p.TargetPort.IntValue())
		}
	}
}

func TestGenSecret(t *testing.T) {
	namespace := "test-ns"
	crt := []byte("fake-cert-data")
	key := []byte("fake-key-data")
	host := []byte("example.com")

	secret := genSecret(namespace, crt, key, host)

	if secret.Name != config.ConfigMapPodTrafficManager {
		t.Fatalf("expected name %q, got %q", config.ConfigMapPodTrafficManager, secret.Name)
	}
	if secret.Namespace != namespace {
		t.Fatalf("expected namespace %q, got %q", namespace, secret.Namespace)
	}
	if secret.Type != v1.SecretTypeOpaque {
		t.Fatalf("expected secret type %q, got %q", v1.SecretTypeOpaque, secret.Type)
	}

	// Check TLS data keys
	if string(secret.Data[config.TLSCertKey]) != string(crt) {
		t.Fatalf("expected TLSCertKey data %q, got %q", crt, secret.Data[config.TLSCertKey])
	}
	if string(secret.Data[config.TLSPrivateKeyKey]) != string(key) {
		t.Fatalf("expected TLSPrivateKeyKey data %q, got %q", key, secret.Data[config.TLSPrivateKeyKey])
	}
	if string(secret.Data[config.TLSServerName]) != string(host) {
		t.Fatalf("expected TLSServerName data %q, got %q", host, secret.Data[config.TLSServerName])
	}
}

func TestGenDeploySpec(t *testing.T) {
	deploy := genDeploySpec("test-ns", "docker.io/naison/kubevpn:test", "my-pull-secret", false)
	if deploy.Name != config.ConfigMapPodTrafficManager || deploy.Namespace != "test-ns" {
		t.Fatalf("unexpected manager identity: %s/%s", deploy.Namespace, deploy.Name)
	}
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 1 {
		t.Fatal("expected replicas = 1")
	}
	if deploy.Spec.Template.Spec.ServiceAccountName != config.ConfigMapPodTrafficManager {
		t.Fatalf("unexpected service account %q", deploy.Spec.Template.Spec.ServiceAccountName)
	}
	containers := deploy.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("expected one manager container, got %d", len(containers))
	}
	manager := containers[0]
	if manager.Name != config.ContainerTrafficManager || manager.Image != "docker.io/naison/kubevpn:test" {
		t.Fatalf("unexpected manager container: %+v", manager)
	}
	if !slices.Equal(manager.Args, []string{"server"}) {
		t.Fatalf("unexpected manager args: %v", manager.Args)
	}
	if len(manager.Ports) != 4 {
		t.Fatalf("expected four manager ports, got %d", len(manager.Ports))
	}
	if manager.Resources.Requests.Cpu().String() != "500m" || manager.Resources.Requests.Memory().String() != "512Mi" {
		t.Fatalf("unexpected requests: %v", manager.Resources.Requests)
	}
	if manager.Resources.Limits.Cpu().String() != "2" || manager.Resources.Limits.Memory().String() != "2Gi" {
		t.Fatalf("unexpected limits: %v", manager.Resources.Limits)
	}
	for name, probe := range map[string]*v1.Probe{"liveness": manager.LivenessProbe, "readiness": manager.ReadinessProbe, "startup": manager.StartupProbe} {
		if probe == nil || probe.GRPC == nil || probe.GRPC.Port != 9002 || probe.TCPSocket != nil {
			t.Fatalf("%s probe must use aggregate gRPC 9002: %+v", name, probe)
		}
	}
	secrets := deploy.Spec.Template.Spec.ImagePullSecrets
	if len(secrets) != 1 || secrets[0].Name != "my-pull-secret" {
		t.Fatalf("unexpected image pull secrets: %v", secrets)
	}
	if deploy.Spec.Template.Spec.RestartPolicy != v1.RestartPolicyAlways {
		t.Fatalf("unexpected restart policy %q", deploy.Spec.Template.Spec.RestartPolicy)
	}
}

func TestGenDeploySpecNoImagePullSecret(t *testing.T) {
	deploy := genDeploySpec("ns", "img:latest", "", false)
	if len(deploy.Spec.Template.Spec.ImagePullSecrets) != 0 {
		t.Fatalf("expected no imagePullSecrets, got %v", deploy.Spec.Template.Spec.ImagePullSecrets)
	}
}

func TestGenDeploySpec_ContainerPorts(t *testing.T) {
	deploy := genDeploySpec("test-ns", "img:latest", "", false)
	ports := deploy.Spec.Template.Spec.Containers[0].Ports
	expected := []struct {
		name     string
		port     int32
		protocol v1.Protocol
	}{
		{"tunnel-tcp", 10801, v1.ProtocolTCP},
		{"tunnel-gudp", 10802, v1.ProtocolTCP},
		{"xds", 9002, v1.ProtocolTCP},
		{"dns", 53, v1.ProtocolUDP},
	}
	for i, want := range expected {
		if ports[i].Name != want.name || ports[i].ContainerPort != want.port || ports[i].Protocol != want.protocol {
			t.Errorf("port[%d] = %+v, want %+v", i, ports[i], want)
		}
	}
}

func TestGenDeploySpec_SecurityContext(t *testing.T) {
	deploy := genDeploySpec("test-ns", "img:latest", "", false)
	manager := deploy.Spec.Template.Spec.Containers[0]
	if manager.SecurityContext == nil || manager.SecurityContext.Privileged == nil || *manager.SecurityContext.Privileged {
		t.Fatalf("manager must be explicitly unprivileged: %+v", manager.SecurityContext)
	}
	if manager.SecurityContext.Capabilities == nil || len(manager.SecurityContext.Capabilities.Add) != 0 {
		t.Fatalf("manager must not add capabilities: %+v", manager.SecurityContext.Capabilities)
	}
}

// Ensure the returned types satisfy their respective interfaces for type safety.
var _ *v1.ServiceAccount = genServiceAccount("x")
var _ *v1.Service = genService("x")
var _ *v1.Secret = genSecret("x", nil, nil, nil)
var _ *appsv1.Deployment = genDeploySpec("x", "", "", false)

func TestWaitPodReady_Timeout(t *testing.T) {
	namespace := "test-ns"
	labelSelector := "app=test-timeout"

	clientset := fake.NewSimpleClientset()

	// Create a pod that is Pending (not ready) — it will never transition.
	pendingPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pending-pod",
			Namespace: namespace,
			Labels:    map[string]string{"app": "test-timeout"},
		},
		Status: v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodReady,
					Status: v1.ConditionFalse,
				},
			},
		},
	}
	_, err := clientset.CoreV1().Pods(namespace).Create(context.Background(), pendingPod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create pending pod: %v", err)
	}

	// Use an already-cancelled context so WaitPodReady returns immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = workload.WaitPodReady(ctx, clientset.CoreV1(), namespace, labelSelector, "")
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !errors.Is(err, config.ErrTrafficManagerTimeout) {
		t.Fatalf("expected error to wrap ErrTrafficManagerTimeout, got %q", err.Error())
	}
}

func TestWaitPodReady_TransitionsToReady(t *testing.T) {
	namespace := "test-ns"
	labelSelector := "app=test-transition"

	clientset := fake.NewSimpleClientset()

	// Create a pod that starts as Pending (not ready).
	pendingPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "transitioning-pod",
			Namespace: namespace,
			Labels:    map[string]string{"app": "test-transition"},
		},
		Status: v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:   v1.PodReady,
					Status: v1.ConditionFalse,
				},
			},
		},
	}
	_, err := clientset.CoreV1().Pods(namespace).Create(context.Background(), pendingPod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create pending pod: %v", err)
	}

	// After a short delay, update the pod to be Ready.
	go func() {
		time.Sleep(500 * time.Millisecond)
		readyPod := pendingPod.DeepCopy()
		readyPod.Status.Phase = v1.PodRunning
		readyPod.Status.Conditions = []v1.PodCondition{
			{
				Type:   v1.PodReady,
				Status: v1.ConditionTrue,
			},
		}
		_, updateErr := clientset.CoreV1().Pods(namespace).UpdateStatus(context.Background(), readyPod, metav1.UpdateOptions{})
		if updateErr != nil {
			// Cannot t.Fatal from goroutine; the test will fail on timeout instead.
			t.Errorf("failed to update pod status: %v", updateErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	err = workload.WaitPodReady(ctx, clientset.CoreV1(), namespace, labelSelector, "")
	if err != nil {
		t.Fatalf("expected pod to become ready, got error: %v", err)
	}
}

// TestCreateOutboundPod_RecreatesWhenDeploymentMissing reproduces the fargate
// proxy-after-uninstall race seen in CI (TestFunctions/04-proxy-mesh-fargate):
// `kubevpn uninstall` deletes the traffic-manager Deployment with
// GracePeriodSeconds=0, but its pod can briefly linger via cascade-GC lag,
// still reporting Running with no deletionTimestamp. DetectPodExists then
// returns true, so the old createOutboundPod skipped creation entirely —
// leaving the next connect step (UpgradeDeploy → Deployment Get) to fail with
// `deployments.apps "kubevpn-traffic-manager" not found` (exit 50), which tore
// down the connection and cascaded into the phase's pingPodIP/health timeouts.
//
// The fix requires the Deployment (UpgradeDeploy's real dependency) to exist
// before treating the manager as installed, so a lingering pod no longer masks
// a missing Deployment.
func TestCreateOutboundPod_RecreatesWhenDeploymentMissing(t *testing.T) {
	const ns = "default"

	// A ready traffic-manager pod that outlived its (already deleted) Deployment.
	lingeringPod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.ConfigMapPodTrafficManager + "-lingering",
			Namespace: ns,
			Labels:    map[string]string{"app": config.ConfigMapPodTrafficManager},
		},
		Status: v1.PodStatus{
			Phase:      v1.PodRunning,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			ContainerStatuses: []v1.ContainerStatus{
				{Name: "vpn", Ready: true, State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}},
			},
		},
	}
	clientset := fake.NewSimpleClientset(
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		lingeringPod,
	)

	// Precondition: the lingering pod makes the manager look present...
	exists, err := DetectPodExists(context.Background(), clientset, ns)
	if err != nil {
		t.Fatalf("DetectPodExists: %v", err)
	}
	if !exists {
		t.Fatal("precondition failed: lingering pod should make DetectPodExists report the manager present")
	}
	// ...while its Deployment is gone.
	if _, err := clientset.AppsV1().Deployments(ns).Get(context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{}); err == nil {
		t.Fatal("precondition failed: traffic-manager Deployment should not exist yet")
	}

	// Bound the call: with the fix WaitPodReady finds the ready pod and returns
	// immediately; the timeout only guards against a regression hanging CI.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if created, err := createOutboundPod(ctx, clientset, ns, "ghcr.io/test/kubevpn:latest", "", false); err != nil {
		t.Fatalf("createOutboundPod returned error: %v", err)
	} else if !created {
		t.Fatal("expected manager to be recreated")
	}

	// The fix must have re-created the Deployment despite the lingering pod.
	if _, err := clientset.AppsV1().Deployments(ns).Get(context.Background(), config.ConfigMapPodTrafficManager, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected traffic-manager Deployment to be re-created, got: %v", err)
	}
}

// TestCreateOutboundPod_CleansUpStaleNodeAgentJobs verifies that when creating a fresh traffic manager,
// all stale node-agent jobs across all namespaces are cleaned up before the new manager starts.
// This prevents stale agents from reconnecting and competing for DHCP leases, which caused 3-6 minutes
// of mesh traffic disruption in CI (TestFunctions 03/05).
func TestWaitForManagerPod_ReturnsOnceRunning(t *testing.T) {
	ctx := context.Background()
	deploy := genDeploySpec("kubevpn", "img:1", "", false)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "kubevpn-traffic-manager-x", Namespace: "kubevpn",
		Labels: map[string]string{"app": config.ConfigMapPodTrafficManager},
	}}
	running := pod.DeepCopy()
	running.Status.Phase = corev1.PodRunning
	running.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	running.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vpn", Ready: true}}
	clientset := fake.NewSimpleClientset(deploy, pod) // pod NOT running

	// Pending pod within a short timeout must NOT report ready.
	if err := waitForManagerPod(ctx, clientset, "kubevpn", 300*time.Millisecond); err == nil {
		t.Fatal("expected timeout while pod is not running")
	}

	// Once containers are running, the wait returns immediately.
	clientset2 := fake.NewSimpleClientset(deploy, running)
	if err := waitForManagerPod(ctx, clientset2, "kubevpn", time.Second); err != nil {
		t.Fatalf("expected nil once pod is running: %v", err)
	}
}
