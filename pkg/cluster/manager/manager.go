package manager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubectl/pkg/polymorphichelpers"
	"k8s.io/utils/ptr"

	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/workload"
	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	netutil "github.com/wencaiwulue/kubevpn/v2/pkg/util/netutil"
)

// Config contains the cluster inputs needed to ensure a traffic manager.
type Config struct {
	Clientset           kubernetes.Interface
	ManagerNamespace    string
	WorkloadNamespace   string
	Image               string
	ImagePullSecretName string
	Debug               bool
}

// Ensure creates or reuses a ready traffic manager, then provisions its capabilities.
// Reusing a central manager never requires the connecting user to manage RBAC.
func Ensure(ctx context.Context, cfg Config) error {
	created, err := createOutboundPod(ctx, cfg.Clientset, cfg.ManagerNamespace, cfg.Image, cfg.ImagePullSecretName, cfg.Debug)
	if err != nil {
		return fmt.Errorf("%w: %w", err, config.ErrTrafficManagerDeploy)
	}
	if !created && cfg.ManagerNamespace == config.DefaultNamespaceKubevpn {
		return nil
	}
	ensureRouteRBAC(ctx, cfg.Clientset, cfg.WorkloadNamespace, cfg.ManagerNamespace)
	ensureProxyRBAC(ctx, cfg.Clientset, cfg.WorkloadNamespace, cfg.ManagerNamespace)
	return nil
}

// managerRecreateGrace bounds how long createOutboundPod waits for an
// installing manager pod to become fully running before recreating everything.
const managerRecreateGrace = 10 * time.Second

// waitForManagerPod polls until a manager pod has all containers running.
// Returns nil as soon as one qualifies; error when the timeout expires first.
// Skips the wait entirely if no manager pods exist at all.
func waitForManagerPod(ctx context.Context, clientset kubernetes.Interface, namespace string, timeout time.Duration) error {
	label := fields.OneTermEqualSelector("app", config.ConfigMapPodTrafficManager).String()
	// First check if any pods exist at all
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return nil // don't wait on transient errors
	}
	if len(pods.Items) == 0 {
		return nil // no pods to wait for
	}
	// At least one pod exists: wait for it to become ready
	return wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: label})
		if err != nil {
			return false, nil // transient read error: keep waiting
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.GetDeletionTimestamp() == nil && workload.AllContainersRunning(pod) {
				return true, nil
			}
		}
		return false, nil
	})
}

// reconcileManagerDebugArgs aligns only the manager container's arguments with
// the current request, leaving every other Deployment field untouched.
func reconcileManagerDebugArgs(ctx context.Context, clientset kubernetes.Interface, deploy *appsv1.Deployment, debug bool) error {
	args := []string{"server"}
	if debug {
		args = append(args, "--debug")
	}
	for i := range deploy.Spec.Template.Spec.Containers {
		container := &deploy.Spec.Template.Spec.Containers[i]
		if container.Name != config.ContainerTrafficManager || slices.Equal(container.Args, args) {
			continue
		}
		container.Args = args
		updated, err := clientset.AppsV1().Deployments(deploy.Namespace).Update(ctx, deploy, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("failed to reconcile manager debug arguments: %w", err)
		}
		_, selector, err := polymorphichelpers.SelectorsForObject(updated)
		if err != nil {
			return err
		}
		return workload.WaitPodReady(ctx, clientset.CoreV1(), deploy.Namespace, selector.String(), "traffic manager")
	}
	return nil
}

// createOutboundPod reports whether this call created the traffic manager, rather
// than reusing a running manager with an existing Deployment.
func createOutboundPod(ctx context.Context, clientset kubernetes.Interface, namespace, image, imagePullSecretName string, debug bool) (created bool, err error) {
	var exists bool
	exists, err = DetectPodExists(ctx, clientset, namespace)
	if err != nil {
		return false, err
	}
	if exists {
		// A running manager pod is present, but make sure its Deployment still
		// exists before treating the manager as installed. `kubevpn uninstall`
		// deletes the Deployment with GracePeriodSeconds=0 while its pod may
		// briefly linger (cascade GC lag): the pod still reports Running with no
		// deletionTimestamp, so DetectPodExists returns true. Skipping creation
		// here would then make the next step (UpgradeDeploy → Deployment Get)
		// fail with NotFound. Re-create from scratch when the Deployment is gone.
		deploy, derr := clientset.AppsV1().Deployments(namespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
		if derr == nil {
			if err = reconcileManagerDebugArgs(ctx, clientset, deploy, debug); err != nil {
				return false, err
			}
			plog.StepDone(ctx, "Using traffic manager in namespace %q", namespace)
			return false, nil
		}
		if !apierrors.IsNotFound(derr) {
			return false, fmt.Errorf("failed to get deployment %s: %w", config.ConfigMapPodTrafficManager, derr)
		}
	}

	// The install's pod may still be pulling its image when connect runs
	// (DetectPodExists requires AllContainersRunning). Give it a short grace
	// period before deleting everything — recreating clobbers any pre-connect
	// customization of the manager before its first connect.
	if werr := waitForManagerPod(ctx, clientset, namespace, managerRecreateGrace); werr == nil {
		deploy, derr := clientset.AppsV1().Deployments(namespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
		if derr == nil {
			if err = reconcileManagerDebugArgs(ctx, clientset, deploy, debug); err != nil {
				return false, err
			}
			plog.StepDone(ctx, "Using traffic manager in namespace %q", namespace)
			return false, nil
		}
		if !apierrors.IsNotFound(derr) {
			return false, fmt.Errorf("failed to get deployment %s: %w", config.ConfigMapPodTrafficManager, derr)
		}
	}

	defer func() {
		if err != nil {
			CleanupTrafficManagerResources(context.Background(), clientset, namespace)
		}
	}()
	CleanupTrafficManagerResources(ctx, clientset, namespace)

	// 1) label namespace
	plog.StepStart(ctx, "Labeling namespace")
	ns, err := clientset.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to get namespace %s: %w", namespace, err)
	}
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	ns.Labels["ns"] = namespace
	if _, err = clientset.CoreV1().Namespaces().Update(ctx, ns, metav1.UpdateOptions{}); err != nil {
		return false, fmt.Errorf("failed to label namespace %s: %w", namespace, err)
	}
	plog.StepDone(ctx, "Labeled namespace %q", namespace)

	// 2) create serviceAccount
	plog.StepStart(ctx, "Creating ServiceAccount")
	if _, err = clientset.CoreV1().ServiceAccounts(namespace).Create(ctx, genServiceAccount(namespace), metav1.CreateOptions{}); err != nil {
		return false, fmt.Errorf("failed to create service account: %w", err)
	}
	plog.StepDone(ctx, "Created ServiceAccount %q", config.ConfigMapPodTrafficManager)

	// 3) create role
	plog.StepStart(ctx, "Creating Role")
	if _, err = clientset.RbacV1().Roles(namespace).Create(ctx, genRole(namespace), metav1.CreateOptions{}); err != nil {
		return false, fmt.Errorf("failed to create role: %w", err)
	}
	plog.StepDone(ctx, "Created Role %q", config.ConfigMapPodTrafficManager)

	// 4) create roleBinding
	plog.StepStart(ctx, "Creating RoleBinding")
	if _, err = clientset.RbacV1().RoleBindings(namespace).Create(ctx, genRoleBinding(namespace), metav1.CreateOptions{}); err != nil {
		return false, fmt.Errorf("failed to create role binding: %w", err)
	}
	plog.StepDone(ctx, "Created RoleBinding %q", config.ConfigMapPodTrafficManager)

	// 5) create service
	plog.StepStart(ctx, "Creating Service")
	if _, err = clientset.CoreV1().Services(namespace).Create(ctx, genService(namespace), metav1.CreateOptions{}); err != nil {
		return false, fmt.Errorf("failed to create service: %w", err)
	}
	plog.StepDone(ctx, "Created Service %q", config.ConfigMapPodTrafficManager)

	// 6) create configMap
	plog.StepStart(ctx, "Creating ConfigMap")
	_, err = clientset.CoreV1().ConfigMaps(namespace).Create(ctx, &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: namespace,
		},
		Data: map[string]string{
			config.KeyEnvoy:        "",
			config.KeyAgentXDS:     "",
			config.KeyTunIPPool:    "",
			config.KeyClusterCIDRs: "",
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to create config map: %w", err)
	}
	plog.StepDone(ctx, "Created ConfigMap %q", config.ConfigMapPodTrafficManager)

	// 7) create TLS secret (not surfaced as a step)
	if _, err = createTLSSecret(ctx, clientset, namespace); err != nil {
		return false, err
	}

	// 8) create deployment
	plog.StepStart(ctx, "Creating Deployment")
	deploy := genDeploySpec(namespace, image, imagePullSecretName, debug)
	deploy, err = clientset.AppsV1().Deployments(namespace).Create(ctx, deploy, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to create deployment for %s: %w", config.ConfigMapPodTrafficManager, err)
	}
	plog.StepDone(ctx, "Created Deployment %q", config.ConfigMapPodTrafficManager)

	_, selector, err := polymorphichelpers.SelectorsForObject(deploy)
	if err != nil {
		return false, err
	}
	if err = workload.WaitPodReady(ctx, clientset.CoreV1(), namespace, selector.String(), "traffic manager"); err != nil {
		return false, err
	}
	plog.StepDone(ctx, "Traffic manager ready in namespace %q", namespace)
	if err = ensureNodeAgentDaemonSet(ctx, clientset, namespace, image); err != nil {
		return false, fmt.Errorf("ensure node-agent daemonset: %w", err)
	}
	return true, nil
}

// createTLSSecret generates a TLS certificate and creates the corresponding
// Secret in the cluster.
// Note: v1.SecretTypeOpaque is used instead of v1.SecretTypeTls because TLS
// secret keys (tls.crt, tls.key) contain dots which are invalid as shell
// environment variable names, and the secret is mounted as env vars.
func createTLSSecret(ctx context.Context, clientset kubernetes.Interface, namespace string) (crt []byte, err error) {
	var key, host []byte
	crt, key, host, err = netutil.GenTLSCert(ctx, namespace)
	if err != nil {
		return nil, err
	}
	_, err = clientset.CoreV1().Secrets(namespace).Create(ctx, genSecret(namespace, crt, key, host), metav1.CreateOptions{})
	if err != nil {
		plog.G(ctx).Errorf("Creating secret error: %v", err)
		return nil, err
	}
	return crt, nil
}

// ensureRouteRBAC creates (idempotently, best-effort) the namespaced Role + RoleBinding
// that lets the traffic manager's ServiceAccount list/watch pods and services in the
// workload namespace, enabling server-side route/service discovery. It never fails the
// connect: if the RBAC cannot be created the manager returns Enabled=false and the client
// degrades to CIDR-only routing.
func ensureRouteRBAC(ctx context.Context, clientset kubernetes.Interface, workloadNamespace, managerNamespace string) {
	if workloadNamespace == "" {
		workloadNamespace = managerNamespace
	}
	if _, err := clientset.RbacV1().Roles(workloadNamespace).Create(ctx, genRouteRole(workloadNamespace), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		plog.G(ctx).Warnf("Could not create route-discovery Role in namespace %q (server route discovery will fall back to CIDR-only): %v", workloadNamespace, err)
		return
	}
	if _, err := clientset.RbacV1().RoleBindings(workloadNamespace).Create(ctx, genRouteRoleBinding(workloadNamespace, managerNamespace), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		plog.G(ctx).Warnf("Could not create route-discovery RoleBinding in namespace %q: %v", workloadNamespace, err)
	}
}

// ensureProxyRBAC creates (idempotently, best-effort) the RBAC that lets the traffic
// manager's ServiceAccount inject/uninject sidecars server-side (ProxyInject/LeaveInject).
// Injection is server-side only (no client fallback), so this grants wildcard resources to
// cover any workload type (incl. CRDs). Scope depends on the manager namespace:
//   - central manager (config.DefaultNamespaceKubevpn): a ClusterRole + ClusterRoleBinding,
//     since a central manager injects across all namespaces (matches the helm chart's
//     ClusterRole by name, so the two are idempotent);
//   - per-namespace manager: a namespaced Role + RoleBinding in the workload namespace.
//
// It never fails the connect: if the RBAC cannot be created (e.g. the user lacks
// permission), ProxyInject later fails with a clear error.
func ensureProxyRBAC(ctx context.Context, clientset kubernetes.Interface, workloadNamespace, managerNamespace string) {
	if workloadNamespace == "" {
		workloadNamespace = managerNamespace
	}
	if managerNamespace == config.DefaultNamespaceKubevpn {
		if _, err := clientset.RbacV1().ClusterRoles().Create(ctx, genProxyClusterRole(), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			plog.G(ctx).Warnf("Could not create proxy-inject ClusterRole (server-side injection may fail): %v", err)
			return
		}
		if _, err := clientset.RbacV1().ClusterRoleBindings().Create(ctx, genProxyClusterRoleBinding(managerNamespace), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			plog.G(ctx).Warnf("Could not create proxy-inject ClusterRoleBinding: %v", err)
		}
		return
	}
	if _, err := clientset.RbacV1().Roles(workloadNamespace).Create(ctx, genProxyRole(workloadNamespace), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		plog.G(ctx).Warnf("Could not create proxy-inject Role in namespace %q (server-side injection may fail): %v", workloadNamespace, err)
		return
	}
	if _, err := clientset.RbacV1().RoleBindings(workloadNamespace).Create(ctx, genProxyRoleBinding(workloadNamespace, managerNamespace), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		plog.G(ctx).Warnf("Could not create proxy-inject RoleBinding in namespace %q: %v", workloadNamespace, err)
	}
}

// CleanupTrafficManagerResources removes every traffic-manager resource KubeVPN creates
// in the given namespace: the route-discovery and proxy-inject RBAC (-route, -proxy),
// the nine core resources named config.ConfigMapPodTrafficManager, and — when the
// namespace is the central kubevpn namespace — the cluster-scoped proxy
// ClusterRole/ClusterRoleBinding. It also removes all node-agent jobs across all
// namespaces. It is the shared teardown for both the handler-layer connect cleanup and
// the daemon-layer Uninstall RPC, so the two paths cannot drift on which resources an
// uninstall must remove.
func CleanupTrafficManagerResources(ctx context.Context, clientset kubernetes.Interface, namespace string) error {
	options := metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)}
	var errs []error
	recordDelete := func(resource, name string, err error) {
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete %s %s: %w", resource, name, err))
		}
	}
	// Route-discovery and proxy-inject RBAC (distinct names). In central mode they live
	// in the workload namespace and are cleaned up there; here we clear the
	// manager-namespace copy (non-central mode, where workload ns == manager ns).
	recordDelete("role binding", proxyRBACName, clientset.RbacV1().RoleBindings(namespace).Delete(ctx, proxyRBACName, options))
	recordDelete("role", proxyRBACName, clientset.RbacV1().Roles(namespace).Delete(ctx, proxyRBACName, options))
	recordDelete("role binding", routeRBACName, clientset.RbacV1().RoleBindings(namespace).Delete(ctx, routeRBACName, options))
	recordDelete("role", routeRBACName, clientset.RbacV1().Roles(namespace).Delete(ctx, routeRBACName, options))
	// The traffic-manager core resources (deploy/svc/configmap/secret/sa/role/rolebinding/job),
	// named config.ConfigMapPodTrafficManager. Shared with the daemon-layer Uninstall path.
	errs = append(errs, DeleteTrafficManagerCoreResources(ctx, clientset, namespace, config.ConfigMapPodTrafficManager, options))
	// Central (kubevpn-namespace) manager owns the cluster-scoped proxy RBAC; remove it too.
	if namespace == config.DefaultNamespaceKubevpn {
		recordDelete("cluster role binding", proxyRBACName, clientset.RbacV1().ClusterRoleBindings().Delete(ctx, proxyRBACName, options))
		recordDelete("cluster role", proxyRBACName, clientset.RbacV1().ClusterRoles().Delete(ctx, proxyRBACName, options))
	}
	return errors.Join(errs...)
}

// DeleteTrafficManagerCoreResources deletes the nine namespaced resources that make up
// a traffic-manager instance under the given name: Deployment, Job, Service, ConfigMap,
// Secret, ServiceAccount, Role, RoleBinding and the node-agent DaemonSet. It is the inner teardown primitive invoked by
// CleanupTrafficManagerResources, which is itself the shared teardown for both the
// handler-layer connect cleanup and the daemon-layer Uninstall RPC (pkg/daemon/action),
// which previously triplicated this deletion list.
//
// Deletion is idempotent: NotFound is success, while every other error is retained
// in the aggregate so callers cannot report partial cleanup as complete success.
func DeleteTrafficManagerCoreResources(ctx context.Context, clientset kubernetes.Interface, namespace, name string, options metav1.DeleteOptions) error {
	var errs []error
	recordDelete := func(resource, resourceName string, err error) {
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete %s %s: %w", resource, resourceName, err))
		}
	}
	recordDelete("role binding", name, clientset.RbacV1().RoleBindings(namespace).Delete(ctx, name, options))
	recordDelete("role", name, clientset.RbacV1().Roles(namespace).Delete(ctx, name, options))
	recordDelete("service account", name, clientset.CoreV1().ServiceAccounts(namespace).Delete(ctx, name, options))
	recordDelete("service", name, clientset.CoreV1().Services(namespace).Delete(ctx, name, options))
	recordDelete("config map", name, clientset.CoreV1().ConfigMaps(namespace).Delete(ctx, name, options))
	recordDelete("secret", name, clientset.CoreV1().Secrets(namespace).Delete(ctx, name, options))
	recordDelete("job", name, clientset.BatchV1().Jobs(namespace).Delete(ctx, name, options))
	recordDelete("deployment", name, clientset.AppsV1().Deployments(namespace).Delete(ctx, name, options))
	recordDelete("daemon set", nodeAgentDaemonSetName, clientset.AppsV1().DaemonSets(namespace).Delete(ctx, nodeAgentDaemonSetName, options))
	return errors.Join(errs...)
}
