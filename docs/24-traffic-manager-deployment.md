# Traffic Manager Deployment Design

## 1. Overview

The traffic manager is a pod deployed in the cluster that provides the VPN server, envoy xDS control plane, and DNS forwarding. `pkg/cluster/manager` owns creation, resource generation, capability provisioning, upgrade and cleanup. The user-daemon session calls `manager.Ensure`; `ConnectOptions.UpgradeDeploy` retains the CLI version-compatibility policy and progress messages, then calls `manager.Upgrade`. Neither operation belongs to the root-daemon network runtime.

## 2. Resource Set

`createOutboundPod` creates the following resources in order:

| Step | Resource | Name | Purpose |
|------|----------|------|---------|
| 1 | Namespace label | `ns: {namespace}` | For label-based selection |
| 2 | ServiceAccount | `kubevpn-traffic-manager` | Pod identity (`automountServiceAccountToken: true`) |
| 3 | Role | `kubevpn-traffic-manager` | RBAC: get/list/watch/create/update/patch/delete on configmaps + secrets (resourceName scoped) |
| 4 | RoleBinding | `kubevpn-traffic-manager` | Binds Role to ServiceAccount |

> **Route-discovery RBAC** (separate, namespaced): a distinct `kubevpn-traffic-manager-route`
> Role + RoleBinding grants the manager SA `list,watch` on **pods and services** in each
> **workload** namespace, for server-side route/service discovery
> ([44-server-side-route-discovery.md](44-server-side-route-discovery.md)). It is created
> idempotently, best-effort, on every `CreateOutboundPod` (`ensureRouteRBAC`) — not part of
> the static resource set above, and **no cluster-scoped RBAC object** is used. If it cannot
> be created, discovery degrades to CIDR-only routing.
>
> **Proxy-inject RBAC** (`kubevpn-traffic-manager-proxy`, wildcard resources so any
> workload type — incl. CRDs like Argo Rollouts — can be patched): lets the manager perform
> sidecar injection/unpatch server-side (`ProxyInject`/`LeaveInject`, see
> [17-sidecar-injection.md](17-sidecar-injection.md) §7). Provisioned in **two modes by
> install type**:
> - **Helm central install → ClusterRole + ClusterRoleBinding** (cluster-scoped), so the
>   centralized manager can inject across **all** namespaces. Chart templates
>   `clusterrole.yaml` / `clusterrolebinding.yaml`, gated by `rbac.proxyClusterRole`
>   (default true), and also by `kubevpn connect` when it targets a manager in the kubevpn
>   namespace (`ensureProxyRBAC` -> `genProxyClusterRole`; same object name, so idempotent).
>   This is the only cluster-scoped RBAC object kubevpn uses.
> - **`kubevpn connect` → namespaced Role + RoleBinding** in the workload namespace
>   (`genProxyRole`/`genProxyRoleBinding`), created idempotently/best-effort on every
>   `CreateOutboundPod` (`ensureProxyRBAC`). Cleanup removes the cluster-scoped objects when
>   tearing down a kubevpn-namespace manager.
>
> Injection is server-side only (no client fallback), so if neither grants access the
> proxy/leave fails.
| 5 | Service | `kubevpn-traffic-manager` | ClusterIP: 10801/TCP, 10802/TCP, 9002/TCP, 53/UDP |
| 6 | ConfigMap | `kubevpn-traffic-manager` | Initial keys: ENVOY_CONFIG, TUN_IP_POOL, CLUSTER_CIDRS (TUN_ALLOCS added lazily on first IP allocation) |
| 7 | Secret | `kubevpn-traffic-manager` | TLS cert/key/server_name (Opaque type, env-var friendly keys) |
| 8 | Deployment | `kubevpn-traffic-manager` | 1 container: manager |

If any step fails, `cleanupTrafficManagerResources` deletes all resources (best-effort).

## 3. Deployment Spec (`genDeploySpec`)

### Unified container

| Container | Command | Ports | Resources | Security |
|-----------|---------|-------|-----------|----------|
| `manager` | `kubevpn server` (`--debug` from an explicit `connect --debug` request only during fresh creation or actual image upgrade) | 10801/TCP, 10802/TCP, 9002/TCP, 53/UDP | requests 500m/512Mi; limits 2 CPU/2Gi | `privileged: false` |

`trafficmanager.Run` starts VPN, xDS/DHCP, and DNS in one Go process. The original
standalone listener command is now `kubevpn tunnel`, which node-agent uses for its
node tunnel. Any core component's fatal error stops the other components and exits
the process so Kubernetes restarts the whole manager. Normal shutdown has a 25-second bound.

### Health probes

The 9002 gRPC server exposes the standard gRPC health service. It reports
`SERVING` only after the VPN listeners, DNS UDP socket, and xDS/DHCP server are all
ready. Startup, readiness, and liveness probes all use the aggregate gRPC check:

```
Liveness:  gRPC 9002, initialDelay=5s, period=15s, failureThreshold=3
Readiness: gRPC 9002, initialDelay=3s, period=10s, failureThreshold=3
Startup:   gRPC 9002, initialDelay=1s, period=2s,  failureThreshold=15
```

The unified health check requires Kubernetes 1.24+ (native gRPC probes).

### Other settings

- `sidecar.istio.io/inject: "false"` annotation (prevent Istio sidecar injection)
- `restartPolicy: Always`
- `Recreate` rollout strategy (at most one DHCP lease writer)
- Selector: `app: kubevpn-traffic-manager`
- `envFrom: secretRef` on the manager container (TLS env vars)
- Optional `imagePullSecrets` if configured

## 4. TLS Secret

Generated by `GenTLSCert(ns)`:
- Self-signed cert with CN = `kubevpn-traffic-manager.{namespace}`
- Alternate IPs: `127.0.0.1`
- Alternate DNS: `localhost`
- Stored as `SecretTypeOpaque` (not `SecretTypeTls`) because key names use underscores (`tls_crt`, `tls_key`, `tls_server_name`) to be valid as shell env var names

## 5. Upgrade Flow (`UpgradeDeploy`)

When a newer client connects to an older traffic manager:

```
UpgradeDeploy:
  1. Get current Deployment + running pod
  2. Compare client version vs server image version (util.IsNewer)
  3. If upgrade needed:
     a. upgradeSecretSpec — ensure Secret has all 3 TLS fields
     b. upgradeDeploySpec — update pod spec to match genDeploySpec + wait for rollout
     c. upgradeServiceSpec — update Service ports to match genService
```

When neither the Deployment image nor the running pod image needs an upgrade,
`UpgradeDeploy` returns before `manager.Upgrade`: it does not rewrite args, patch the
Deployment, or trigger a rollout. For an actual image upgrade,
`ConnectOptions.UpgradeDeploy` passes `ManagerDebug` through `manager.Upgrade` to
`genDeploySpec`, applying the same explicit debug intent as fresh creation. The default
newly created or upgraded manager still runs `server` without `--debug`; this is the
performance fix. The value originates at `ConnectRequest.Level`; daemon replay restores
the connection's original value from persisted `RequestRaw` instead of reading the user
daemon's global `config.Debug`. Replay alone does not toggle args on already-running
manager state.

Manager debug args are creation/upgrade inputs, not desired state to reconcile on every
connect.

## 6. Existence Check

Before creating, `createOutboundPod` calls `util.DetectPodExists` to check if a traffic manager pod already exists. If it does, creation is skipped with "Use exist traffic manager" message. Reuse does not compare or rewrite manager args, update the Deployment, or trigger a rollout, and the subsequent same-version `UpgradeDeploy` check is a no-op. In particular, reusing a Helm-installed manager preserves Helm ownership instead of patching its Deployment.

An already-registered connection skips both `CreateOutboundPod` and `UpgradeDeploy`, so
reconnecting cannot rewrite manager args or replace the retained session's original
`RequestRaw.Level`/`ManagerDebug` intent. A separate new connection never rewrites existing
sessions' persisted debug intent; when it reuses a same-version manager, it also leaves the running
args unchanged. Only fresh creation or an actual image upgrade applies manager debug args.

## 7. Cleanup

`cleanupTrafficManagerResources` performs best-effort deletion of all resources with `GracePeriodSeconds: 0`:
- RoleBinding, Role, ServiceAccount, Service, ConfigMap, Secret
- CNI network pod (`config.CniNetName`)
- Job (Helm post-install hook)
- Deployment

## 8. Helm Chart vs Code

The Helm chart (`charts/kubevpn/`) creates the same resources but via templates. The chart also includes a `Job` (post-install hook running `kubevpn helm-init`) for TLS cert generation and namespace labeling that `createOutboundPod` does inline.

## 9. Related Files

| File | Purpose |
|------|---------|
| `pkg/cluster/manager/manager.go` | Ensure, createOutboundPod, TLS creation, capability provisioning and cleanup |
| `pkg/cluster/manager/resources.go` | ServiceAccount, Role, binding, Service, Secret and Deployment generation |
| `pkg/cluster/manager/upgrade.go` | Images, Upgrade and RotateTLS resource operations |
| `pkg/cluster/manager/discovery.go` | Existing manager and Helm namespace discovery |
| `pkg/cluster/workload/pod.go` | Pod readiness and status reporting |
| `pkg/handler/connect_upgrade.go` | Session-level version checks, CLI banner and upgrade progress |
| `pkg/handler/once.go` | Helm post-install hook entry point |
| `pkg/trafficmanager/` | Single-process VPN/xDS/DNS orchestration, aggregate health and bounded shutdown |
| `cmd/kubevpn/cmds/server.go` | Unified manager process entry point |
| `cmd/kubevpn/cmds/tunnel.go` | Generic listener/tunnel command used by node-agent |
| `pkg/util/netutil/tls.go` | GenTLSCert, GetTlsClientConfig, GetTlsServerConfig |
| `charts/kubevpn/` | Helm chart equivalent |
