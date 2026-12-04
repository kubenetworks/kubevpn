//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/controlplane"
	"github.com/wencaiwulue/kubevpn/v2/pkg/nodeagent"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// syncCmdTimeout bounds a `kubevpn sync` invocation. Clone creation, direct
// listener readiness, and sync-target resolution must all finish within this
// budget; otherwise the test fails with manager and node-agent diagnostics.
const syncCmdTimeout = 6 * time.Minute

// runSyncCommand runs `kubevpn sync <args>` under a bounded context, streaming output.
// On failure it dumps manager and node-agent logs so route/listener convergence
// failures are visible instead of only pod status.
func runSyncCommand(t *testing.T, ctx context.Context, clientset kubernetes.Interface, args []string) {
	t.Helper()
	syncCtx, cancel := context.WithTimeout(ctx, syncCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(syncCtx, "kubevpn", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if syncCtx.Err() == context.DeadlineExceeded {
		dumpKubeVPNSidecarLogs(t, clientset)
		t.Fatalf("kubevpn sync did not finish within %s — clone, listener, or sync-target readiness is stuck "+
			"(manager and node-agent logs dumped above)", syncCmdTimeout)
	}
	if err != nil {
		dumpKubeVPNSidecarLogs(t, clientset)
		t.Fatalf("kubevpn sync failed: %v (sidecar logs dumped above)", err)
	}
}

// kubeVPNSidecars includes the unified manager and legacy injected containers so
// failure dumps retain both current control-plane logs and legacy-sidecar evidence.
var kubeVPNSidecars = sets.New[string](
	config.ContainerTrafficManager,
	config.ContainerSidecarVPN,
	config.ContainerSidecarEnvoy,
	"agent",
)

// dumpKubeVPNSidecarLogs prints, across all namespaces, the status and container logs
// (previous crashed instance first, then current) of every KubeVPN sidecar (vpn,
// envoy), plus — for node-agent pods — the envoy file logs, host DNAT rules, direct
// listener probes, live envoy admin state (/config_dump, /clusters), and the desired
// NODE_ATTACHMENTS/ENVOY_CONFIG from the manager ConfigMap. The e2e tests otherwise
// only dump pod status/describe, never the sidecar logs that surface *why*
// `kubevpn proxy --foreground` exited or envoy failed to route. The admin dump
// contrasts envoy's runtime listeners/routes with the desired ConfigMap state, which
// is the missing evidence when a header route (e.g. `env: test` → local) never
// converges after a leave/re-proxy transition.
// Best-effort: it logs and continues past any API error, and uses its own short-lived
// context (a caller's context may already be dead).
func dumpKubeVPNSidecarLogs(t *testing.T, clientset kubernetes.Interface) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pods, err := clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Logf("dump kubevpn sidecar logs: list pods: %v", err)
		return
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		// Container state (restart count + last-termination exit code/reason) survives a
		// crash-loop and pinpoints whether a sidecar OOMed, errored, or exited 0.
		for _, cs := range pod.Status.ContainerStatuses {
			if !kubeVPNSidecars.Has(cs.Name) {
				continue
			}
			t.Logf("sidecar %s/%s [%s]: restartCount=%d state=%+v lastTermination=%+v",
				pod.Namespace, pod.Name, cs.Name, cs.RestartCount, cs.State, cs.LastTerminationState)
		}
		for _, c := range pod.Spec.Containers {
			if !kubeVPNSidecars.Has(c.Name) {
				continue
			}
			for _, previous := range []bool{true, false} {
				which := "current"
				if previous {
					which = "previous"
				}
				req := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
					Container: c.Name,
					Previous:  previous,
				})
				stream, err := req.Stream(ctx)
				if err != nil {
					t.Logf("dump sidecar logs (%s) %s/%s [%s]: %v", which, pod.Namespace, pod.Name, c.Name, err)
					continue
				}
				data, _ := io.ReadAll(stream)
				_ = stream.Close()
				if len(data) > 0 {
					t.Logf("===== sidecar %s logs (%s instance) %s/%s =====\n%s",
						c.Name, which, pod.Namespace, pod.Name, string(data))
				}
			}
		}
		if pod.Labels["app"] != "kubevpn-nodeagent" {
			continue
		}
		for _, c := range pod.Spec.Containers {
			if c.Name != "agent" {
				continue
			}
			cmd := exec.CommandContext(ctx, "kubectl", "-n", pod.Namespace, "exec", pod.Name, "-c", c.Name, "--",
				"sh", "-c", `for f in /tmp/kubevpn-nodeagent-*.log; do echo "=== $f ==="; tail -100 "$f"; done`)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("dump node-agent file logs %s/%s: %v", pod.Namespace, pod.Name, err)
				continue
			}
			t.Logf("===== node-agent file logs %s/%s =====\n%s", pod.Namespace, pod.Name, output)
			cmd = exec.CommandContext(ctx, "kubectl", "-n", pod.Namespace, "exec", pod.Name, "-c", c.Name, "--",
				"sh", "-c", `nsenter --net=/host/proc/1/ns/net iptables -t nat -nvL PREROUTING; nsenter --net=/host/proc/1/ns/net sh -c 'command -v ipvsadm >/dev/null && ipvsadm -Ln || true'`)
			output, err = cmd.CombinedOutput()
			if err != nil {
				t.Logf("dump node-agent host rules %s/%s: %v", pod.Namespace, pod.Name, err)
			} else {
				t.Logf("===== node-agent host DNAT %s/%s =====\n%s", pod.Namespace, pod.Name, output)
			}
			// Desired state first: NODE_ATTACHMENTS decides which direct-listener
			// and envoy admin ports actually exist on this node, so the probes
			// below follow the real allocation instead of hardcoded port numbers.
			cm, cmErr := clientset.CoreV1().ConfigMaps(pod.Namespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if cmErr != nil {
				t.Logf("dump node-agent desired state %s/%s: %v", pod.Namespace, pod.Name, cmErr)
			}
			tcpListenerPorts, adminPorts := nodeAgentProbePorts(pod, cm, cmErr)
			cmd = exec.CommandContext(ctx, "kubectl", "-n", pod.Namespace, "exec", pod.Name, "-c", c.Name, "--",
				"bash", "-c", `for p in `+shellPorts(tcpListenerPorts)+`; do echo "=== direct listener $p ==="; exec 3<>/dev/tcp/127.0.0.1/$p; printf 'GET /health HTTP/1.1\r\nHost: localhost\r\nenv: test\r\nConnection: close\r\n\r\n' >&3; timeout 10 cat <&3; exec 3<&-; exec 3>&-; done`)
			output, err = cmd.CombinedOutput()
			if err != nil {
				t.Logf("probe node-agent direct listeners %s/%s: %v", pod.Namespace, pod.Name, err)
			} else {
				t.Logf("===== node-agent direct listeners %s/%s =====\n%s", pod.Namespace, pod.Name, output)
			}
			// Envoy admin endpoints need no curl/wget in the image: bash /dev/tcp
			// works the same way as the direct-listener probe above. /config_dump
			// is the runtime truth (listeners, routes incl. header matchers,
			// clusters); /clusters adds endpoint health for the local tunnel
			// upstream. Responses may carry chunked-transfer markers; that is
			// acceptable for a diagnostic dump.
			cmd = exec.CommandContext(ctx, "kubectl", "-n", pod.Namespace, "exec", pod.Name, "-c", c.Name, "--",
				"bash", "-c", `for p in `+shellPorts(adminPorts)+`; do for path in config_dump clusters; do echo "=== envoy admin $p /$path ==="; exec 3<>/dev/tcp/127.0.0.1/$p; printf 'GET /%s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' "$path"; timeout 10 cat <&3; exec 3<&-; exec 3>&-; done; done`)
			output, err = cmd.CombinedOutput()
			if err != nil {
				t.Logf("dump node-agent envoy admin state %s/%s: %v", pod.Namespace, pod.Name, err)
			} else {
				t.Logf("===== node-agent envoy admin %s/%s =====\n%s", pod.Namespace, pod.Name, output)
			}
			if cmErr == nil {
				t.Logf("===== NODE_ATTACHMENTS %s/%s =====\n%s", pod.Namespace, pod.Name, cm.Data[config.KeyNodeAttachments])
				t.Logf("===== ENVOY_CONFIG %s/%s =====\n%s", pod.Namespace, pod.Name, cm.Data[config.KeyEnvoy])
			}
		}
	}
}

// legacyNodeAgentProbePorts is the fallback for the direct-listener probe when the
// manager ConfigMap is unreadable: the first two direct listeners ever allocated.
var legacyNodeAgentProbePorts = []int32{20001, 20003}

// legacyNodeAgentAdminPorts is the admin-port counterpart of
// legacyNodeAgentProbePorts (nodeagent.EnvoyAdminPort of workload listener 20000).
var legacyNodeAgentAdminPorts = []int32{25000}

// nodeAgentProbePorts derives, from the manager ConfigMap's NODE_ATTACHMENTS, the
// TCP direct-listener ports and the per-workload envoy admin ports present on pod's
// node. Best-effort: on a ConfigMap or decode failure it falls back to the legacy
// hardcoded probes; with zero matching attachments it returns empty slices (there is
// nothing to probe — the empty NODE_ATTACHMENTS dump is itself the evidence).
func nodeAgentProbePorts(pod *corev1.Pod, cm *corev1.ConfigMap, cmErr error) (tcpListenerPorts, adminPorts []int32) {
	if cmErr != nil || cm == nil {
		return legacyNodeAgentProbePorts, legacyNodeAgentAdminPorts
	}
	data := cm.Data[config.KeyNodeAttachments]
	if data == "" {
		return nil, nil
	}
	var attachments []controlplane.NodeAttachment
	if err := yaml.Unmarshal([]byte(data), &attachments); err != nil {
		return legacyNodeAgentProbePorts, legacyNodeAgentAdminPorts
	}
	tcp := map[int32]struct{}{}
	admin := map[int32]struct{}{}
	for _, a := range attachments {
		// Envoy processes for an attachment run in the node-agent of that
		// attachment's node; probing another node's ports from this pod is noise.
		if pod.Spec.NodeName != "" && a.NodeName != "" && a.NodeName != pod.Spec.NodeName {
			continue
		}
		admin[nodeagent.EnvoyAdminPort(a.AgentListenerPort)] = struct{}{}
		for _, p := range a.Ports {
			// The HTTP probe only works against TCP listeners; UDP origins are
			// skipped.
			if p.Protocol != corev1.ProtocolTCP {
				continue
			}
			tcp[p.AgentListenerPort] = struct{}{}
		}
	}
	return sortedInt32Keys(tcp), sortedInt32Keys(admin)
}

// shellPorts renders a port list for a bash for-loop; an empty list makes the loop
// run zero iterations, which is the intended no-op.
func shellPorts(ports []int32) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, strconv.FormatInt(int64(p), 10))
	}
	return strings.Join(parts, " ")
}

func sortedInt32Keys(m map[int32]struct{}) []int32 {
	out := make([]int32, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// nodeAttachmentsFixture is a NODE_ATTACHMENTS shape captured from a real e2e run:
// a pod attachment and its sibling Service attachment share AgentListenerPort 20000
// (one envoy process per workload), and an attachment on another node must be
// skipped — its envoy runs in that node's agent, not this one.
const nodeAttachmentsFixture = `
- agentListenerPort: 20000
  namespace: default
  nodeID: deployments.apps.reviews.nodes.minikube
  nodeName: minikube
  podIP: 10.244.0.4
  podUID: f9b77c10-f294-408a-8099-da9f6cb61845
  ports:
  - agentListenerPort: 20001
    containerPort: 9080
    protocol: TCP
  - agentListenerPort: 20002
    containerPort: 9081
    protocol: UDP
  workloadUID: deployments.apps.reviews
- agentListenerPort: 20000
  namespace: default
  nodeID: deployments.apps.reviews.nodes.minikube
  nodeName: minikube
  originIP: 10.110.58.35
  podIP: 10.110.58.35
  podUID: service/default/reviews
  ports:
  - agentListenerPort: 20003
    containerPort: 9080
    originPort: 9080
    protocol: TCP
  - agentListenerPort: 20004
    containerPort: 9081
    originPort: 9081
    protocol: UDP
  serviceName: reviews
  workloadUID: deployments.apps.reviews
- agentListenerPort: 20006
  namespace: default
  nodeID: deployments.apps.authors.nodes.other-node
  nodeName: other-node
  podIP: 10.244.0.5
  ports:
  - agentListenerPort: 20007
    containerPort: 9080
    protocol: TCP
  workloadUID: deployments.apps.authors
`

func TestNodeAgentProbePorts(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "minikube"}}
	cm := &corev1.ConfigMap{Data: map[string]string{
		config.KeyNodeAttachments: strings.TrimPrefix(nodeAttachmentsFixture, "\n"),
	}}

	t.Run("derives unique TCP listener and admin ports for this node", func(t *testing.T) {
		tcp, admin := nodeAgentProbePorts(pod, cm, nil)
		if !reflect.DeepEqual(tcp, []int32{20001, 20003}) {
			t.Errorf("tcpListenerPorts = %v, want [20001 20003] (UDP origins skipped, other node skipped)", tcp)
		}
		if !reflect.DeepEqual(admin, []int32{25000}) {
			t.Errorf("adminPorts = %v, want [25000] (pod + Service attachment dedup to one envoy)", admin)
		}
	})

	t.Run("configmap error falls back to legacy hardcoded probes", func(t *testing.T) {
		tcp, admin := nodeAgentProbePorts(pod, nil, errors.New("configmap not found"))
		if !reflect.DeepEqual(tcp, legacyNodeAgentProbePorts) {
			t.Errorf("tcpListenerPorts = %v, want legacy %v", tcp, legacyNodeAgentProbePorts)
		}
		if !reflect.DeepEqual(admin, legacyNodeAgentAdminPorts) {
			t.Errorf("adminPorts = %v, want legacy %v", admin, legacyNodeAgentAdminPorts)
		}
	})

	t.Run("no attachments means nothing to probe", func(t *testing.T) {
		tcp, admin := nodeAgentProbePorts(pod, &corev1.ConfigMap{Data: map[string]string{}}, nil)
		if len(tcp) != 0 || len(admin) != 0 {
			t.Errorf("tcpListenerPorts = %v, adminPorts = %v, want empty (nothing to probe)", tcp, admin)
		}
	})

	t.Run("undecodable attachments falls back to legacy probes", func(t *testing.T) {
		bad := &corev1.ConfigMap{Data: map[string]string{config.KeyNodeAttachments: "agentListenerPort: [not a number"}}
		tcp, admin := nodeAgentProbePorts(pod, bad, nil)
		if !reflect.DeepEqual(tcp, legacyNodeAgentProbePorts) || !reflect.DeepEqual(admin, legacyNodeAgentAdminPorts) {
			t.Errorf("tcpListenerPorts = %v, adminPorts = %v, want legacy fallback", tcp, admin)
		}
	})

	t.Run("attachment without nodeName is still probed", func(t *testing.T) {
		noNode := &corev1.ConfigMap{Data: map[string]string{config.KeyNodeAttachments: strings.TrimPrefix(nodeAttachmentsFixture, "\n")}}
		noNode.Data[config.KeyNodeAttachments] = strings.ReplaceAll(noNode.Data[config.KeyNodeAttachments], "  nodeName: other-node\n", "")
		_, admin := nodeAgentProbePorts(pod, noNode, nil)
		if !reflect.DeepEqual(admin, []int32{25000, 25006}) {
			t.Errorf("adminPorts = %v, want [25000 25006] (empty nodeName is not filtered out)", admin)
		}
	})
}

var content = `package main

import (
	"encoding/json"
	"log"
	"net/http"
)

func main() {
	http.HandleFunc("/health", health)

	log.Println("Start listening http port 9080 ...")
	if err := http.ListenAndServe(":9080", nil); err != nil {
		panic(err)
	}
}

func health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	resp, err := json.Marshal(map[string]string{
		"status": "Authors is healthy in pod",
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		log.Println(err)
		return
	}
	w.Write(resp)
}`

func (u *ut) kubevpnSyncWithFullProxy(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()

	endpoint := u.kubevpnSync(t, ctx, false)
	u.healthChecker(t, endpoint, nil, remoteSyncPod)
	u.healthChecker(t, endpoint, map[string]string{"env": "test"}, remoteSyncPod)
}

func (u *ut) kubevpnSync(t *testing.T, ctx context.Context, isServiceMesh bool) string {
	path := u.writeTempFile(t)
	name := filepath.Base(path)
	dir := filepath.Dir(path)
	remoteDir := "/app/test"

	args := []string{"sync",
		"deploy/authors",
		"--debug",
		"--sync", fmt.Sprintf("%s:%s", dir, remoteDir),
		"-c", "authors",
		"--target-image", "ghcr.io/kubenetworks/authors:latest",
	}
	if isServiceMesh {
		args = append(args, "--headers", "env=test")
	}
	identity := captureWorkloadIdentity(t, u.clientset, u.namespace, "authors", "authors")
	runSyncCommand(t, ctx, u.clientset, args)

	list, err := util.GetRunningPodList(ctx, u.clientset, u.namespace, fields.OneTermEqualSelector("origin-workload", "authors").String())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 {
		t.Fatal("expect at least one pod")
	}
	assertWorkloadIdentityUnchanged(t, u.clientset, u.namespace, "authors", "authors", identity)
	hasSyncthing := false
	for _, container := range list[0].Spec.Containers {
		if container.Name == config.ContainerSidecarVPN || container.Name == config.ContainerSidecarEnvoy {
			t.Fatalf("traffic sidecar found in sync clone: %s", container.Name)
		}
		if container.Name == config.ContainerSidecarSyncthing {
			hasSyncthing = true
		}
	}
	if !hasSyncthing {
		t.Fatal("sync clone is missing the syncthing helper")
	}

	remotePath := fmt.Sprintf("%s/%s", remoteDir, name)
	containerName := "authors"
	u.checkContent(ctx, t, list[0].Name, containerName, remotePath)
	go u.execServer(ctx, t, list[0].Name, containerName, remotePath)

	endpoint := fmt.Sprintf("http://%s:%v/health", list[0].Status.PodIP, 9080)
	u.healthChecker(t, endpoint, nil, remoteSyncPod)
	app := "authors"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	endpoint = fmt.Sprintf("http://%s:%v/health", ip, 9080)
	return endpoint
}

func (u *ut) execServer(ctx context.Context, t *testing.T, podName string, containerName string, remoteDir string) {
	for ctx.Err() == nil {
		output, err := util.Shell(
			ctx,
			u.clientset,
			u.restconfig,
			podName,
			containerName,
			u.namespace,
			[]string{"go", "run", remoteDir},
		)
		if err != nil {
			t.Log(err, output)
		}
		time.Sleep(time.Second * 1)
	}
}

func (u *ut) kubevpnSyncWithServiceMesh(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()

	endpoint := u.kubevpnSync(t, ctx, true)
	u.healthChecker(t, endpoint, nil, remoteSyncOrigin)
	u.healthChecker(t, endpoint, map[string]string{"env": "test"}, remoteSyncPod)
}

func (u *ut) checkContent(ctx context.Context, t *testing.T, podName string, containerName string, remotePath string) {
	err := retry.OnError(
		wait.Backoff{Duration: time.Second, Factor: 1, Jitter: 0, Steps: 120},
		func(err error) bool { return err != nil },
		func() error {
			shell, err := util.Shell(
				ctx,
				u.clientset,
				u.restconfig,
				podName,
				containerName,
				u.namespace,
				[]string{"cat", remotePath},
			)
			if err != nil {
				return err
			}
			if strings.TrimSpace(shell) != strings.TrimSpace(content) {
				t.Logf("expect: %s, but was: %s", content, shell)
				return fmt.Errorf("expect: %s, but was: %s", content, shell)
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCompile(t *testing.T) {
	u := &ut{}
	u.writeTempFile(t)
}

func (u *ut) writeTempFile(t *testing.T) string {
	dir := t.TempDir()
	file := filepath.Join(dir, "main.go")
	temp, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	_, err = temp.WriteString(content)
	if err != nil {
		t.Fatal(err)
	}
	err = temp.Chmod(0755)
	if err != nil {
		t.Fatal(err)
	}
	err = temp.Close()
	if err != nil {
		t.Fatal(err)
	}
	absPath, err := filepath.Abs(temp.Name())
	if err != nil {
		t.Fatal(err)
	}
	return absPath
}

func (u *ut) checkSyncWithFullProxyStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err, string(output))
	}

	expect := connStatus{List: []*connection{{
		Namespace: u.namespace,
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: u.namespace,
			Workload:  "deployments.apps/authors",
			RuleList: []*proxyRule{{
				Headers:       nil,
				CurrentDevice: false,
				PortMap:       map[int32]int32{9080: 9080, 80: 80},
			}},
		}},
		SyncList: []*syncItem{{
			Namespace: u.namespace,
			Workload:  "deploy/authors",
			RuleList:  []*syncRule{{}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}

	if len(statuses.List) == 0 || len(statuses.List[0].SyncList) == 0 || len(statuses.List[0].SyncList[0].RuleList) == 0 {
		t.Fatal("statuses List[0].SyncList[0].RuleList[0] not found", string(output))
	}

	expect.List[0].SyncList[0].RuleList[0].DstWorkload = statuses.List[0].SyncList[0].RuleList[0].DstWorkload
	fillDeploymentTunIPs(&expect, &statuses)

	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		marshalB, _ := json.Marshal(statuses)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(marshalB))
	}
}

func (u *ut) kubevpnUnSync(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err, string(output))
	}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}

	if len(statuses.List) == 0 || len(statuses.List[0].SyncList) == 0 || len(statuses.List[0].SyncList[0].RuleList) == 0 {
		t.Fatal("expect List[0].SyncList[0].RuleList[0] not found", string(output))
	}

	cmd = exec.Command("kubevpn", "unsync", statuses.List[0].SyncList[0].RuleList[0].DstWorkload)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) checkSyncWithServiceMeshStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err, string(output))
	}

	expect := connStatus{List: []*connection{{
		Namespace: u.namespace,
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: u.namespace,
			Workload:  "deployments.apps/authors",
			RuleList: []*proxyRule{{
				Headers:       map[string]string{"env": "test"},
				CurrentDevice: false,
				PortMap:       map[int32]int32{9080: 9080, 80: 80},
			}},
		}},
		SyncList: []*syncItem{{
			Namespace: u.namespace,
			Workload:  "deploy/authors",
			RuleList:  []*syncRule{{}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}

	if len(statuses.List) == 0 || len(statuses.List[0].SyncList) == 0 || len(statuses.List[0].SyncList[0].RuleList) == 0 {
		t.Fatal("statuses List[0].SyncList[0].RuleList[0] not found", string(output))
	}

	expect.List[0].SyncList[0].RuleList[0].DstWorkload = statuses.List[0].SyncList[0].RuleList[0].DstWorkload
	fillDeploymentTunIPs(&expect, &statuses)

	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		marshalB, _ := json.Marshal(statuses)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(marshalB))
	}
}
