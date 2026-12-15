package manager

import (
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func genServiceAccount(namespace string) *v1.ServiceAccount {
	return &v1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: namespace,
		},
		AutomountServiceAccountToken: ptr.To(true),
	}
}

// genRBACRole is a private factory that constructs a namespaced Role with the given
// name, namespace, and policy rules. All three Role generators delegate to this
// function so that the structural skeleton (TypeMeta is implicit, ObjectMeta layout)
// is defined exactly once.
func genRBACRole(name, namespace string, rules []rbacv1.PolicyRule) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Rules: rules,
	}
}

// genRBACRoleBinding is a private factory that constructs a namespaced RoleBinding
// binding a Role (identified by name, living in roleNamespace) to the traffic manager
// ServiceAccount living in saNamespace. All three RoleBinding generators delegate to
// this function so that the structural skeleton (RoleRef.APIGroup/Kind, Subject.Kind/Name)
// is defined exactly once.
func genRBACRoleBinding(name, roleNamespace, saNamespace string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: roleNamespace,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: saNamespace,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     name,
		},
	}
}

func genRole(namespace string) *rbacv1.Role {
	return genRBACRole(
		config.ConfigMapPodTrafficManager,
		namespace,
		[]rbacv1.PolicyRule{
			{
				Verbs:         []string{"get", "list", "watch", "create", "update", "patch", "delete"},
				APIGroups:     []string{""},
				Resources:     []string{"configmaps", "secrets"},
				ResourceNames: []string{config.ConfigMapPodTrafficManager},
			},
			{
				// Server-side cluster CIDR detection (xds WarmClusterCIDRCache), done
				// WITHOUT a probe pod or exec: list pods to infer the pod CIDR (and read
				// kube-system component flags). Namespaced to the manager namespace; lets
				// the client shed pods/exec from its own kubeconfig. See docs/46. NOTE: an
				// existing manager keeps its old Role until recreated — the warm-up degrades
				// safely (cache stays empty → client falls back to local detection).
				Verbs:     []string{"list"},
				APIGroups: []string{""},
				Resources: []string{"pods"},
			},
			{
				// Server-side Service CIDR detection (xds WarmClusterCIDRCache), done
				// WITHOUT a probe pod or exec:
				//   - create: create a throwaway Service (rejected by the API) to read the
				//     Service CIDR from the error message. The Service is never actually created.
				//   - list: fallback that infers the Service CIDR from existing Services'
				//     ClusterIPs when the create-and-parse-error trick fails (e.g. the API
				//     error wording differs by k8s version). See docs/46.
				Verbs:     []string{"create", "list"},
				APIGroups: []string{""},
				Resources: []string{"services"},
			},
		},
	)
}

func genRoleBinding(namespace string) *rbacv1.RoleBinding {
	return genRBACRoleBinding(config.ConfigMapPodTrafficManager, namespace, namespace)
}

// routeRBACName is the name of the Role/RoleBinding that grants the traffic manager's
// ServiceAccount permission to list/watch pods and services in a workload namespace,
// for server-side route/service discovery (WatchNamespaceRoutes). It is distinct from
// the manager's own Role so it never clobbers it when workload ns == manager ns.
var routeRBACName = config.ConfigMapPodTrafficManager + "-route"

// genRouteRole grants list/watch on pods and services in the given namespace. list/watch
// cannot be restricted by resourceNames, so this is a namespaced (not cluster) grant with
// no resource-name filter — the least-privilege way to let the manager discover routes in
// one namespace without any cluster-scoped RBAC object.
func genRouteRole(namespace string) *rbacv1.Role {
	return genRBACRole(
		routeRBACName,
		namespace,
		[]rbacv1.PolicyRule{{
			Verbs:     []string{"list", "watch"},
			APIGroups: []string{""},
			Resources: []string{"pods", "services"},
		}},
	)
}

// genRouteRoleBinding binds genRouteRole (in roleNamespace, a workload namespace) to the
// traffic manager ServiceAccount living in saNamespace (the manager namespace). In the
// non-central case the two namespaces are the same.
func genRouteRoleBinding(roleNamespace, saNamespace string) *rbacv1.RoleBinding {
	return genRBACRoleBinding(routeRBACName, roleNamespace, saNamespace)
}

// proxyRBACName is the name of the Role/RoleBinding that grants the traffic manager's
// ServiceAccount permission to inject sidecars into workloads in a workload namespace
// (server-side ProxyInject). Distinct from the manager's own Role and the -route Role
// so the three never clobber each other when workload ns == manager ns.
var proxyRBACName = config.ConfigMapPodTrafficManager + "-proxy"

// genProxyRole grants the verbs needed to inject/uninject sidecars in the given
// (workload) namespace for server-side ProxyInject/LeaveInject. Resources are wildcard
// so the manager can patch ANY workload type — including CRD-based workloads (e.g. Argo
// Rollouts) the user could previously proxy with their own kubeconfig — since injection
// is now server-side with no local fallback. Namespaced only (no cluster-scoped RBAC);
// the helm central-install path uses a ClusterRole instead (see charts clusterrole.yaml).
// list/watch cannot be filtered by resourceNames, so the rule carries no name filter.
func genProxyRole(namespace string) *rbacv1.Role {
	return genRBACRole(
		proxyRBACName,
		namespace,
		[]rbacv1.PolicyRule{{
			Verbs:     []string{"get", "list", "watch", "create", "delete", "patch", "update"},
			APIGroups: []string{"*"},
			Resources: []string{"*"},
		}},
	)
}

// genProxyRoleBinding binds genProxyRole (in roleNamespace, a workload namespace) to
// the traffic manager ServiceAccount in saNamespace (the manager namespace). In the
// non-central case the two namespaces are the same.
func genProxyRoleBinding(roleNamespace, saNamespace string) *rbacv1.RoleBinding {
	return genRBACRoleBinding(proxyRBACName, roleNamespace, saNamespace)
}

// genProxyClusterRole is the cluster-scoped counterpart of genProxyRole, used when the
// traffic manager lives in the central kubevpn namespace (config.DefaultNamespaceKubevpn):
// a central manager injects workloads across ALL namespaces, so it needs cluster-wide
// permission rather than a per-workload-namespace Role. Same name as the helm chart's
// ClusterRole so the two are idempotent.
func genProxyClusterRole() *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: proxyRBACName},
		Rules: []rbacv1.PolicyRule{{
			Verbs:     []string{"get", "list", "watch", "create", "delete", "patch", "update"},
			APIGroups: []string{"*"},
			Resources: []string{"*"},
		}},
	}
}

// genProxyClusterRoleBinding binds genProxyClusterRole to the traffic manager
// ServiceAccount in saNamespace (the central kubevpn namespace).
func genProxyClusterRoleBinding(saNamespace string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: proxyRBACName},
		Subjects: []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: saNamespace,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     proxyRBACName,
		},
	}
}

func genService(namespace string) *v1.Service {
	tcp10801 := config.PortNameTCP
	tcp10802 := config.PortNameUDP
	tcp9002 := config.PortNameEnvoy
	udp53 := config.PortNameDNS
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: namespace,
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{{
				Name:       tcp10801,
				Protocol:   v1.ProtocolTCP,
				Port:       config.PortTCP,
				TargetPort: intstr.FromInt32(config.PortTCP),
			}, {
				Name:       tcp10802,
				Protocol:   v1.ProtocolTCP,
				Port:       config.PortUDP,
				TargetPort: intstr.FromInt32(config.PortUDP),
			}, {
				Name:       tcp9002,
				Protocol:   v1.ProtocolTCP,
				Port:       config.PortXDS,
				TargetPort: intstr.FromInt32(config.PortXDS),
			}, {
				Name:       udp53,
				Protocol:   v1.ProtocolUDP,
				Port:       config.PortDNS,
				TargetPort: intstr.FromInt32(config.PortDNS),
			}},
			Selector: map[string]string{"app": config.ConfigMapPodTrafficManager},
			Type:     v1.ServiceTypeClusterIP,
		},
	}
}

func genSecret(namespace string, crt []byte, key []byte, host []byte) *v1.Secret {
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: namespace,
		},
		Data: map[string][]byte{
			config.TLSCertKey:       crt,
			config.TLSPrivateKeyKey: key,
			config.TLSServerName:    host,
		},
		Type: v1.SecretTypeOpaque,
	}
	return secret
}

func grpcProbes(port int32) (*v1.Probe, *v1.Probe, *v1.Probe) {
	handler := v1.ProbeHandler{GRPC: &v1.GRPCAction{Port: port}}
	return &v1.Probe{ProbeHandler: handler, InitialDelaySeconds: 5, PeriodSeconds: 15, FailureThreshold: 3},
		&v1.Probe{ProbeHandler: handler, InitialDelaySeconds: 3, PeriodSeconds: 10, FailureThreshold: 3},
		&v1.Probe{ProbeHandler: handler, InitialDelaySeconds: 1, PeriodSeconds: 2, FailureThreshold: 15}
}

func genDeploySpec(namespace, image, imagePullSecretName string, debug bool) *appsv1.Deployment {
	resources := v1.ResourceRequirements{
		Requests: map[v1.ResourceName]resource.Quantity{
			v1.ResourceCPU:    resource.MustParse("500m"),
			v1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: map[v1.ResourceName]resource.Quantity{
			v1.ResourceCPU:    resource.MustParse("2000m"),
			v1.ResourceMemory: resource.MustParse("2048Mi"),
		},
	}

	args := []string{"server"}
	if debug {
		args = append(args, "--debug")
	}

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.ConfigMapPodTrafficManager,
			Namespace: namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			// Recreate guarantees at most one DHCP lease writer during rollout.
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RecreateDeploymentStrategyType,
			},
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": config.ConfigMapPodTrafficManager},
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": config.ConfigMapPodTrafficManager},
					Annotations: map[string]string{
						"sidecar.istio.io/inject": "false",
					},
				},
				Spec: v1.PodSpec{
					ServiceAccountName: config.ConfigMapPodTrafficManager,
					Volumes:            []v1.Volume{},
					Containers: []v1.Container{{
						Name:    config.ContainerTrafficManager,
						Image:   image,
						Command: []string{"kubevpn"},
						Args:    args,
						EnvFrom: []v1.EnvFromSource{{
							SecretRef: &v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{
								Name: config.ConfigMapPodTrafficManager,
							}},
						}},
						Ports: []v1.ContainerPort{
							{Name: "tunnel-tcp", ContainerPort: config.PortTCP, Protocol: v1.ProtocolTCP},
							{Name: "tunnel-gudp", ContainerPort: config.PortUDP, Protocol: v1.ProtocolTCP},
							{Name: "xds", ContainerPort: config.PortXDS, Protocol: v1.ProtocolTCP},
							{Name: "dns", ContainerPort: config.PortDNS, Protocol: v1.ProtocolUDP},
						},
						Resources:       resources,
						ImagePullPolicy: v1.PullIfNotPresent,
						SecurityContext: &v1.SecurityContext{
							Capabilities: &v1.Capabilities{Add: []v1.Capability{}},
							Privileged:   ptr.To(false),
						},
					}},
					RestartPolicy: v1.RestartPolicyAlways,
				},
			},
		},
	}
	manager := &deploy.Spec.Template.Spec.Containers[0]
	manager.LivenessProbe, manager.ReadinessProbe, manager.StartupProbe = grpcProbes(config.PortXDS)

	if imagePullSecretName != "" {
		deploy.Spec.Template.Spec.ImagePullSecrets = []v1.LocalObjectReference{{
			Name: imagePullSecretName,
		}}
	}
	return deploy
}
