//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/podutils"

	pkgconfig "github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

type ut struct {
	namespace  string
	clientset  *kubernetes.Clientset
	restconfig *rest.Config
}

const (
	local            = `{"status": "Reviews is healthy on local pc"}`
	local8080        = `{"status": "Reviews is healthy on local pc 8080"}`
	remote           = `{"status": "Reviews is healthy"}`
	remoteSyncOrigin = `{"status":"Authors is healthy"}`
	remoteSyncPod    = `{"status":"Authors is healthy in pod"}`
	// reviewsUDPPort is the UDP port declared on the reviews workload
	// (samples/bookinfo.yaml), distinct from the TCP 9080 so fargate's per-number
	// port map does not clash. In mesh full-proxy the envoy UDP listener binds this
	// container port and forwards to tunIP:<same port>, so the local udpServer must
	// listen on it and the client must dial it — it cannot be a random port.
	reviewsUDPPort = 9081
)

func TestFunctions(t *testing.T) {
	u := &ut{}
	// 1) test connect
	t.Run("01-connect/init", u.init)
	t.Run("01-connect/multiUserProxyRoutes", u.multiUserProxyRoutes)
	t.Run("01-connect/kubevpnConnect", u.kubevpnConnect)
	t.Run("01-connect/commonTest", u.commonTest)
	t.Run("01-connect/checkConnectStatus", u.checkConnectStatus)

	// 2) test proxy mode
	t.Run("02-proxy/kubevpnProxy", u.kubevpnProxy)
	t.Run("02-proxy/commonTest", u.commonTest)
	t.Run("02-proxy/testUDP", u.testUDP)
	t.Run("02-proxy/proxyServiceReviewsServiceIP", u.proxyServiceReviewsServiceIP)
	t.Run("02-proxy/proxyServiceReviewsPodIP", u.proxyServiceReviewsPodIP)
	t.Run("02-proxy/checkProxyStatus", u.checkProxyStatus)

	// 3) test proxy mode with service mesh
	t.Run("03-proxy-mesh/kubevpnLeave", u.kubevpnLeave)
	t.Run("03-proxy-mesh/kubevpnProxyWithServiceMesh", u.kubevpnProxyWithServiceMesh)
	t.Run("03-proxy-mesh/commonTest", u.commonTest)
	t.Run("03-proxy-mesh/serviceMeshReviewsServiceIP", u.serviceMeshReviewsServiceIP)
	t.Run("03-proxy-mesh/serviceMeshReviewsPodIP", u.serviceMeshReviewsPodIP)
	t.Run("03-proxy-mesh/checkProxyWithServiceMeshStatus", u.checkProxyWithServiceMeshStatus)

	// 4) test proxy mode with service mesh and gvisor
	t.Run("04-proxy-mesh-fargate/kubevpnLeave", u.kubevpnLeave)
	t.Run("04-proxy-mesh-fargate/kubevpnUninstall", u.kubevpnUninstall(""))
	t.Run("04-proxy-mesh-fargate/kubevpnProxyWithServiceMeshAndFargateMode", u.kubevpnProxyWithServiceMeshAndFargateMode)
	t.Run("04-proxy-mesh-fargate/commonTest", u.commonTest)
	t.Run("04-proxy-mesh-fargate/serviceMeshReviewsServiceIP", u.serviceMeshReviewsServiceIP)
	t.Run("04-proxy-mesh-fargate/checkProxyWithServiceMeshAndGvisorStatus", u.checkProxyWithServiceMeshAndGvisorStatus)
	t.Run("04-proxy-mesh-fargate/kubevpnLeaveService", u.kubevpnLeaveService)
	t.Run("04-proxy-mesh-fargate/kubevpnQuit", u.kubevpnQuit)

	// 5) test mode sync
	t.Run("05-sync/deleteDeployForSaveResource", u.deleteDeployForSaveResource)
	t.Run("05-sync-full/kubevpnSyncWithFullProxy", u.kubevpnSyncWithFullProxy)
	t.Run("05-sync-full/kubevpnSyncWithFullProxyStatus", u.checkSyncWithFullProxyStatus)
	t.Run("05-sync-full/commonTest", u.commonTest)
	t.Run("05-sync-full/kubevpnUnSync", u.kubevpnUnSync)
	t.Run("05-sync-mesh/kubevpnSyncWithServiceMesh", u.kubevpnSyncWithServiceMesh)
	t.Run("05-sync-mesh/kubevpnSyncWithServiceMeshStatus", u.checkSyncWithServiceMeshStatus)
	t.Run("05-sync-mesh/commonTest", u.commonTest)
	t.Run("05-sync-mesh/kubevpnUnSync", u.kubevpnUnSync)

	// 6) test mode run
	t.Run("06-run/resetDeployAuthors", u.resetDeployAuthors)
	t.Run("06-run/kubevpnRunWithFullProxy", u.kubevpnRunWithFullProxy)
	t.Run("06-run/kubevpnRunWithServiceMesh", u.kubevpnRunWithServiceMesh)
	t.Run("06-run/kubevpnQuit", u.kubevpnQuit)

	// 7) install centrally in ns kubevpn -- connect mode
	t.Run("07-central-connect/centerKubevpnUninstall", u.kubevpnUninstall(""))
	t.Run("07-central-connect/centerKubevpnInstallInNsKubevpn", u.kubevpnConnectToNsKubevpn)
	t.Run("07-central-connect/centerKubevpnConnect", u.kubevpnConnect)
	t.Run("07-central-connect/checkServiceShouldNotInNsDefault", u.checkServiceShouldNotInNsDefault)
	t.Run("07-central-connect/centerCheckConnectStatus", u.centerCheckConnectStatus)
	t.Run("07-central-connect/centerCommonTest", u.commonTest)

	// 8) install centrally in ns kubevpn -- proxy mode
	t.Run("08-central-proxy/centerKubevpnProxy", u.kubevpnProxy)
	t.Run("08-central-proxy/checkServiceShouldNotInNsDefault", u.checkServiceShouldNotInNsDefault)
	t.Run("08-central-proxy/centerCommonTest", u.commonTest)
	t.Run("08-central-proxy/centerTestUDP", u.testUDP)
	t.Run("08-central-proxy/centerProxyServiceReviewsServiceIP", u.proxyServiceReviewsServiceIP)
	t.Run("08-central-proxy/centerProxyServiceReviewsPodIP", u.proxyServiceReviewsPodIP)
	t.Run("08-central-proxy/centerCheckProxyStatus", u.centerCheckProxyStatus)

	// 9) install centrally in ns kubevpn -- proxy mode with service mesh
	t.Run("09-central-proxy-mesh/kubevpnLeave", u.kubevpnLeave)
	t.Run("09-central-proxy-mesh/kubevpnProxyWithServiceMesh", u.kubevpnProxyWithServiceMesh)
	t.Run("09-central-proxy-mesh/checkServiceShouldNotInNsDefault", u.checkServiceShouldNotInNsDefault)
	t.Run("09-central-proxy-mesh/commonTest", u.commonTest)
	t.Run("09-central-proxy-mesh/serviceMeshReviewsServiceIP", u.serviceMeshReviewsServiceIP)
	t.Run("09-central-proxy-mesh/serviceMeshReviewsPodIP", u.serviceMeshReviewsPodIP)
	t.Run("09-central-proxy-mesh/centerCheckProxyWithServiceMeshStatus", u.centerCheckProxyWithServiceMeshStatus)

	// 10) install centrally in ns kubevpn -- proxy mode with service mesh and gvisor
	t.Run("10-central-proxy-mesh-portmap/kubevpnQuit-reset", u.kubevpnQuit)
	t.Run("10-central-proxy-mesh-portmap/kubevpnProxyWithServiceMeshAndK8sServicePortMap", u.kubevpnProxyWithServiceMeshAndK8sServicePortMap)
	t.Run("10-central-proxy-mesh-portmap/checkServiceShouldNotInNsDefault", u.checkServiceShouldNotInNsDefault)
	t.Run("10-central-proxy-mesh-portmap/commonTest", u.commonTest)
	t.Run("10-central-proxy-mesh-portmap/serviceMeshReviewsServiceIPPortMap", u.serviceMeshReviewsServiceIPPortMap)
	t.Run("10-central-proxy-mesh-portmap/kubevpnLeave", u.kubevpnLeave)
	t.Run("10-central-proxy-mesh-portmap/centerCheckProxyWithServiceMeshAndGvisorStatus", u.centerCheckProxyWithServiceMeshAndGvisorStatus)
	t.Run("10-central-proxy-mesh-portmap/kubevpnLeaveService", u.kubevpnLeaveService)
	t.Run("10-central-proxy-mesh-portmap/kubevpnQuit-teardown", u.kubevpnQuit)

	// 11) test mode sync
	t.Run("11-central-sync-full/kubevpnSyncWithFullProxy", u.kubevpnSyncWithFullProxy)
	t.Run("11-central-sync-full/checkServiceShouldNotInNsDefault", u.checkServiceShouldNotInNsDefault)
	t.Run("11-central-sync-full/kubevpnSyncWithFullProxyStatus", u.checkSyncWithFullProxyStatus)
	t.Run("11-central-sync-full/commonTest", u.commonTest)
	t.Run("11-central-sync-full/kubevpnUnSync", u.kubevpnUnSync)
	t.Run("11-central-sync-mesh/kubevpnSyncWithServiceMesh", u.kubevpnSyncWithServiceMesh)
	t.Run("11-central-sync-mesh/checkServiceShouldNotInNsDefault", u.checkServiceShouldNotInNsDefault)
	t.Run("11-central-sync-mesh/kubevpnSyncWithServiceMeshStatus", u.checkSyncWithServiceMeshStatus)
	t.Run("11-central-sync-mesh/commonTest", u.commonTest)
	t.Run("11-central-sync-mesh/kubevpnUnSync", u.kubevpnUnSync)
	t.Run("11-central-sync/statusNamespaces", u.checkCrossNamespaceSyncStatus)
	t.Run("11-central-sync/kubevpnQuit", u.kubevpnQuit)

	// 12) test mode run
	t.Run("12-central-run/resetDeployAuthors", u.resetDeployAuthors)
	t.Run("12-central-run/kubevpnRunWithFullProxy", u.kubevpnRunWithFullProxy)
	t.Run("12-central-run/kubevpnRunWithServiceMesh", u.kubevpnRunWithServiceMesh)
	t.Run("12-central-run/kubevpnQuit-afterRun", u.kubevpnQuit)
	t.Run("12-central-run/kubevpnUninstall", u.kubevpnUninstall("kubevpn"))
	t.Run("12-central-run/kubevpnQuit-final", u.kubevpnQuit)
}

func (u *ut) commonTest(t *testing.T) {
	// Fail fast if the cluster connection never came up. Without this a broken
	// connect cascades into the networked subtests below, each of which retries
	// for 5-12 minutes (pingPodIP: 60 pings/pod; healthChecker: 30x10s), so a
	// handful of them can exhaust the 2h CI budget and mask the real failure.
	u.requireConnected(t)
	// 1) test domain access
	t.Run("kubevpnStatus", u.kubevpnStatus)
	t.Run("pingPodIP", u.pingPodIP)
	t.Run("healthCheckPodDetails", u.healthCheckPodDetails)
	t.Run("healthCheckServiceDetails", u.healthCheckServiceDetails)
	t.Run("shortDomainDetails", u.shortDomainDetails)
	t.Run("fullDomainDetails", u.fullDomainDetails)
}

// requireConnected asserts there is at least one active ("connected") connection,
// failing the current test immediately otherwise. Used as a precondition gate so a
// failed connect surfaces fast instead of hanging the networked subtests.
func (u *ut) requireConnected(t *testing.T) {
	t.Helper()
	output, err := exec.Command("kubevpn", "status", "-o", "json").Output()
	if err != nil {
		t.Fatalf("kubevpn status failed, cannot verify connection: %v", err)
	}
	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatalf("no active connection (status output=%q): %v", string(output), err)
	}
	for _, c := range statuses.List {
		if c != nil && c.Status == "connected" {
			return
		}
	}
	t.Fatalf("no active connection before running networked tests; status=%s", string(output))
}

func (u *ut) pingPodIP(t *testing.T) {
	list, err := u.clientset.CoreV1().Pods(u.namespace).List(context.Background(), v1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var wg = &sync.WaitGroup{}
	for _, item := range list.Items {
		if item.Status.Phase != corev1.PodRunning {
			continue
		}
		if item.DeletionTimestamp != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				cmd := exec.Command("ping", "-c", "1", item.Status.PodIP)
				cmd.Stdout = os.Stdout
				cmd.Stderr = os.Stderr
				err = cmd.Run()
				if err == nil && cmd.ProcessState.Success() {
					return
				}
			}
			t.Errorf("Failed to ping IP: %s of pod: %s", item.Status.PodIP, item.Name)
			u.kubectl(t)
		}()
	}
	wg.Wait()
}

func (u *ut) healthCheckPodDetails(t *testing.T) {
	var app = "details"
	ip, err := u.getPodIP(app)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.healthChecker(t, endpoint, nil, "")
}

// healthCheckBackoff is the default retry budget for a health check:
// 30 × 5s = 150s.
func healthCheckBackoff() wait.Backoff {
	return wait.Backoff{Duration: time.Second * 5, Factor: 1.0, Jitter: 0, Steps: 30}
}

// meshHealthCheckBackoff is the extended budget for mesh-mode checks:
// ~60 × 5s ≈ 300s+. Mesh assertions depend on a live envoy xDS/ADS stream to the
// traffic-manager pod. On the macOS CI runner the apiserver can stall for several
// minutes (TLS handshake timeouts), blacking out the traffic-manager pod and
// breaking the ADS stream until it recovers; the default 150s budget expires
// mid-outage and the assertion fails on infra flakiness rather than a real bug.
// See docs/43-macos-ci-apiserver-flakiness.md.
func meshHealthCheckBackoff() wait.Backoff {
	return wait.Backoff{Duration: time.Second * 5, Factor: 1.0, Jitter: 0.1, Steps: 60}
}

func (u *ut) healthChecker(t *testing.T, endpoint string, header map[string]string, keyword string) {
	// 0 = this frame.
	_, file, line, ok := runtime.Caller(1)
	u.healthCheckWithBackoff(t, file, line, ok, endpoint, header, keyword, healthCheckBackoff())
}

// meshHealthChecker is healthChecker with the extended mesh retry budget.
func (u *ut) meshHealthChecker(t *testing.T, endpoint string, header map[string]string, keyword string) {
	// 0 = this frame.
	_, file, line, ok := runtime.Caller(1)
	u.healthCheckWithBackoff(t, file, line, ok, endpoint, header, keyword, meshHealthCheckBackoff())
}

func (u *ut) healthCheckWithBackoff(t *testing.T, file string, line int, ok bool, endpoint string, header map[string]string, keyword string, backoff wait.Backoff) {
	if ok {
		// Trim any directory path from the file.
		slash := strings.LastIndexByte(file, byte('/'))
		if slash >= 0 {
			file = file[slash+1:]
		}
	} else {
		// We don't have a filename.
		file = "???"
		line = 0
	}

	req, err := http.NewRequest("GET", endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Add(k, v)
	}

	client := &http.Client{Timeout: time.Second * 5}
	err = retry.OnError(
		backoff,
		func(err error) bool { return err != nil },
		func() error {
			var resp *http.Response
			resp, err = client.Do(req)
			if err != nil {
				t.Logf("%s failed to do health check endpoint %s with header %v: %v", time.Now().Format(time.DateTime), endpoint, header, err)
				return err
			}
			if resp.StatusCode != 200 {
				if resp.Body != nil {
					defer resp.Body.Close()
					all, _ := io.ReadAll(resp.Body)
					return fmt.Errorf("status code is %s, content: %v", resp.Status, string(all))
				}
				return fmt.Errorf("status code is %s", resp.Status)
			}
			defer resp.Body.Close()
			if keyword != "" {
				content, err := io.ReadAll(resp.Body)
				if err != nil {
					return err
				}
				if string(content) != keyword {
					return fmt.Errorf("response=%s, want: %s", string(content), keyword)
				}
				return nil
			}
			return nil
		},
	)
	if err != nil {
		t.Errorf("%s:%d:%v", file, line, err)
		u.kubectl(t)
		t.FailNow()
	}
}

func (u *ut) healthCheckServiceDetails(t *testing.T) {
	var app = "details"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.healthChecker(t, endpoint, nil, "")
}

func (u *ut) shortDomainDetails(t *testing.T) {
	if workloadNamespace := activeWorkloadNamespace(t); workloadNamespace != u.namespace {
		t.Skipf("bare details belongs to workload namespace %q, not Service namespace %q", workloadNamespace, u.namespace)
	}
	ip, err := u.getServiceIP("details")
	if err != nil {
		t.Fatal(err)
	}
	u.healthChecker(t, shortDomainEndpoint(t, ip, func() { u.kubectl(t) }), nil, "")
}

func (u *ut) fullDomainDetails(t *testing.T) {
	app := "details"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	requireServiceHostsRecord(t, ip, "details."+u.namespace, func() { u.kubectl(t) })
	domains := []string{
		fmt.Sprintf("%s.%s.svc.cluster.local", app, u.namespace),
		fmt.Sprintf("%s.%s.svc", app, u.namespace),
		fmt.Sprintf("%s.%s", app, u.namespace),
	}
	for _, domain := range domains {
		endpoint := fmt.Sprintf("http://%s:%v/health", domain, 9080)
		u.healthChecker(t, endpoint, nil, "")
	}
}

func (u *ut) serviceMeshReviewsPodIP(t *testing.T) {
	app := "reviews"
	ip, err := u.getPodIP(app)
	if err != nil {
		t.Fatal(err)
	}
	u.waitManagerReady(t)
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.meshHealthChecker(t, endpoint, nil, remote)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "test"}, local)
}

func (u *ut) serviceMeshReviewsServiceIP(t *testing.T) {
	app := "reviews"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	u.waitManagerReady(t)
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.meshHealthChecker(t, endpoint, nil, remote)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "test"}, local)
}

func (u *ut) serviceMeshReviewsServiceIPPortMap(t *testing.T) {
	app := "reviews"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	u.waitManagerReady(t)
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.meshHealthChecker(t, endpoint, nil, remote)
	u.meshHealthChecker(t, endpoint, map[string]string{"env": "test"}, local8080)
}

// waitManagerReady blocks (best-effort, ~2m) until a kubevpn-traffic-manager pod
// is Ready in any namespace, so mesh assertions do not begin against a blacked-out
// xDS control plane. It lists across all namespaces because the manager lives in
// the workload namespace for per-namespace installs but in "kubevpn" for the
// central-mode tests. Best-effort: on timeout it only logs — the extended mesh
// health-check budget (meshHealthCheckBackoff) is the real backstop, so a
// transient apiserver stall in this gate never turns into a false failure.
// See docs/43-macos-ci-apiserver-flakiness.md.
func (u *ut) waitManagerReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	label := fields.OneTermEqualSelector("app", pkgconfig.ConfigMapPodTrafficManager).String()
	err := wait.PollUntilContextCancel(ctx, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		pods, err := u.clientset.CoreV1().Pods("").List(ctx, v1.ListOptions{LabelSelector: label})
		if err != nil {
			// Transient apiserver error — keep polling within the timeout.
			return false, nil
		}
		for i := range pods.Items {
			if podutils.IsPodReady(&pods.Items[i]) && pods.Items[i].DeletionTimestamp == nil {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Logf("%s traffic-manager not observed Ready before mesh assertions: %v", time.Now().Format(time.DateTime), err)
	}
}

func (u *ut) getServiceIP(app string) (string, error) {
	serviceList, err := u.clientset.CoreV1().Services(u.namespace).List(context.Background(), v1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", app).String(),
	})
	if err != nil {
		return "", err
	}
	var ip string
	for _, item := range serviceList.Items {
		ip = item.Spec.ClusterIP
		if ip != "" {
			return ip, nil
		}
	}
	return "", fmt.Errorf("failed to find service IP for service %s", app)
}

func (u *ut) proxyServiceReviewsPodIP(t *testing.T) {
	app := "reviews"
	ip, err := u.getPodIP(app)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.healthChecker(t, endpoint, nil, local)
	u.healthChecker(t, endpoint, map[string]string{"env": "test"}, local)
}

func (u *ut) getPodIP(app string) (string, error) {
	list, err := u.clientset.CoreV1().Pods(u.namespace).List(context.Background(), v1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", app).String(),
	})
	if err != nil {
		return "", err
	}
	for _, pod := range list.Items {
		if pod.DeletionTimestamp == nil &&
			pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" {
			return pod.Status.PodIP, nil
		}
	}
	return "", fmt.Errorf("failed to find pod IP for service %s", app)
}

func (u *ut) proxyServiceReviewsServiceIP(t *testing.T) {
	app := "reviews"
	ip, err := u.getServiceIP(app)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := fmt.Sprintf("http://%s:%v/health", ip, 9080)
	u.healthChecker(t, endpoint, nil, local)
	u.healthChecker(t, endpoint, map[string]string{"env": "test"}, local)
}

func (u *ut) testUDP(t *testing.T) {
	app := "reviews"
	// Fixed port matching the UDP port declared on reviews: envoy binds it and
	// forwards to tunIP:<same port>, which the client's gvisor dials on localhost.
	port := reviewsUDPPort
	// Tie the server's lifetime to the test so its socket is released when the
	// test finishes; otherwise the goroutine keeps the fixed port bound and a
	// later testUDP run (e.g., centerTestUDP) fails with "address already in use".
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go u.udpServer(ctx, t, port)

	var ip string
	var err error
	err = retry.OnError(
		wait.Backoff{Duration: time.Second, Factor: 2, Jitter: 0.2, Steps: 5},
		func(err error) bool {
			return err != nil
		},
		func() error {
			ip, err = u.getPodIP(app)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("Dial udp to IP: %s", ip)
			return u.udpClient(t, ip, port)
		})
	if err != nil {
		t.Fatalf("Failed to access pod IP: %s, port: %v", ip, port)
	}
}

func (u *ut) udpClient(t *testing.T, ip string, port int) error {
	udpConn, err := net.DialUDP("udp4", nil, &net.UDPAddr{
		IP:   net.ParseIP(ip),
		Port: port,
	})
	if err != nil {
		return err
	}
	defer udpConn.Close()

	err = udpConn.SetDeadline(time.Now().Add(time.Second * 30))
	if err != nil {
		return err
	}

	sendData := []byte("hello server!")
	_, err = udpConn.Write(sendData)
	if err != nil {
		t.Logf("Failed to send udp packet: %v", err)
		return err
	}

	data := make([]byte, 4096)
	read, remoteAddr, err := udpConn.ReadFromUDP(data)
	if err != nil {
		t.Logf("Failed to read udp packet: %v", err)
		return err
	}
	t.Logf("read data from %v: %v", remoteAddr, string(data[:read]))
	return nil
}

func (u *ut) udpServer(ctx context.Context, t *testing.T, port int) {
	// Create listening
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: port,
	})
	if err != nil {
		t.Errorf("failed to listen udp: %v", err)
		return
	}
	defer udpConn.Close()
	// Close the socket on cleanup so ReadFromUDP unblocks and the port is freed.
	go func() {
		<-ctx.Done()
		_ = udpConn.Close()
	}()

	data := make([]byte, 4096)
	for {
		read, remoteAddr, err := udpConn.ReadFromUDP(data[:])
		if err != nil {
			if ctx.Err() != nil {
				return // socket closed on cleanup
			}
			t.Logf("failed to read udp data from %v: %v", remoteAddr, err)
			continue
		}
		t.Logf("read data from %v: %v", remoteAddr, string(data[:read]))

		sendData := []byte("hello client!")
		_, err = udpConn.WriteToUDP(sendData, remoteAddr)
		if err != nil {
			t.Logf("failed to send udp data to %v: %v", remoteAddr, err)
			return
		}
	}
}

func (u *ut) kubevpnConnect(t *testing.T) {
	cmd := exec.Command("kubevpn", "connect", "--debug")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) kubevpnConnectToNsKubevpn(t *testing.T) {
	_, err := u.clientset.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
		ObjectMeta: v1.ObjectMeta{
			Name: "kubevpn",
		},
	}, v1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cmdConnect := exec.Command("kubevpn", "connect", "--namespace", "kubevpn", "--debug")
	cmdQuit := exec.Command("kubevpn", "quit")
	for _, cmd := range []*exec.Cmd{cmdConnect, cmdQuit} {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err = cmd.Run()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (u *ut) kubevpnProxy(t *testing.T) {
	cmd := exec.Command("kubevpn", "proxy", "deployments/reviews", "--debug")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) kubevpnProxyWithServiceMesh(t *testing.T) {
	cmd := exec.Command("kubevpn", "proxy", "deployments/reviews", "--headers", "env=test", "--debug")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) kubevpnProxyWithServiceMeshAndFargateMode(t *testing.T) {
	identity := captureWorkloadIdentity(t, u.clientset, u.namespace, "reviews", "reviews")
	targetPorts := captureServiceTargetPorts(t, u.clientset, u.namespace, "reviews")
	cmd := exec.Command("kubevpn", "proxy", "svc/reviews", "--headers", "env=test", "--debug")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
	assertWorkloadIdentityUnchanged(t, u.clientset, u.namespace, "reviews", "reviews", identity)
	assertServiceTargetPortsUnchanged(t, u.clientset, u.namespace, "reviews", targetPorts)
}

func (u *ut) kubevpnProxyWithServiceMeshAndK8sServicePortMap(t *testing.T) {
	cmd := exec.Command("kubevpn", "proxy", "svc/reviews", "--headers", "env=test", "--debug", "--portmap", "9080:8080")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) kubevpnLeave(t *testing.T) {
	// The leave RPC dials the in-cluster traffic manager over the minikube
	// service network; CI runners hit transient deadline-exceeded blips, so
	// retry a bounded number of times before failing (same rationale as
	// meshHealthCheckBackoff, see docs/43-macos-ci-apiserver-flakiness.md).
	var err error
	for range 3 {
		cmd := exec.Command("kubevpn", "leave", "deployments/reviews")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err = cmd.Run()
		if err == nil {
			return
		}
		t.Logf("kubevpn leave deployments/reviews attempt failed: %v", err)
		time.Sleep(5 * time.Second)
	}
	t.Fatal(err)
}

func (u *ut) kubevpnLeaveService(t *testing.T) {
	cmd := exec.Command("kubevpn", "leave", "services/reviews")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) checkConnectStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: u.namespace,
		Status:    "connected",
		ProxyList: nil,
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) centerCheckConnectStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: "default",
		Status:    "connected",
		ProxyList: nil,
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

type connStatus struct {
	List []*connection
}

type connection struct {
	Namespace string
	Status    string
	ProxyList []*proxyItem
	SyncList  []*syncItem
	IPv4      string
	IPv6      string
}
type proxyItem struct {
	Namespace string
	Workload  string
	RuleList  []*proxyRule
}
type proxyRule struct {
	Headers       map[string]string
	LocalTunIPv4  string
	LocalTunIPv6  string
	CurrentDevice bool
	PortMap       map[int32]int32
}
type syncItem struct {
	Namespace string
	Workload  string
	RuleList  []*syncRule
}
type syncRule struct {
	DstWorkload string
}

func fillDeploymentTunIPs(expect *connStatus, actual *connStatus) {
	if expect == nil || actual == nil || len(expect.List) == 0 || len(actual.List) == 0 {
		return
	}
	for i, expectedConn := range expect.List {
		// Set connection-level IPv4/IPv6 from actual
		if i < len(actual.List) {
			expectedConn.IPv4 = actual.List[i].IPv4
			expectedConn.IPv6 = actual.List[i].IPv6
		}
		// Build a map from actual workload name to its proxyItem
		actualWorkloadMap := make(map[string]*proxyItem)
		if i < len(actual.List) && actual.List[i] != nil {
			for _, actualProxy := range actual.List[i].ProxyList {
				if actualProxy != nil {
					actualWorkloadMap[actualProxy.Workload] = actualProxy
				}
			}
		}
		// Set proxy rule-level LocalTunIPv4/LocalTunIPv6 from matching actual rules
		for _, proxy := range expectedConn.ProxyList {
			if proxy == nil {
				continue
			}
			actualProxy, ok := actualWorkloadMap[proxy.Workload]
			if !ok {
				continue // no matching actual proxy, leave expected as-is
			}
			for ruleIdx, rule := range proxy.RuleList {
				if ruleIdx < len(actualProxy.RuleList) && actualProxy.RuleList[ruleIdx] != nil {
					rule.LocalTunIPv4 = actualProxy.RuleList[ruleIdx].LocalTunIPv4
					rule.LocalTunIPv6 = actualProxy.RuleList[ruleIdx].LocalTunIPv6
				}
				// else leave expected as-is
			}
		}
	}
}

func TestFillDeploymentTunIPs(t *testing.T) {
	t.Run("deployment expectation filled from actual rule IP, not connection IP", func(t *testing.T) {
		expect := &connStatus{
			List: []*connection{
				{
					Namespace: "test-ns",
					Status:    "connected",
					ProxyList: []*proxyItem{
						{
							Namespace: "test-ns",
							Workload:  "deployments.apps/reviews",
							RuleList: []*proxyRule{
								{
									Headers:       map[string]string{"env": "test"},
									CurrentDevice: true,
								},
							},
						},
					},
				},
			},
		}

		actual := &connStatus{
			List: []*connection{
				{
					Namespace: "test-ns",
					Status:    "connected",
					IPv4:      "192.18.0.1",
					IPv6:      "fd00::1",
					ProxyList: []*proxyItem{
						{
							Namespace: "test-ns",
							Workload:  "deployments.apps/reviews",
							RuleList: []*proxyRule{
								{
									Headers:       map[string]string{"env": "test"},
									LocalTunIPv4:  "192.18.0.4",
									LocalTunIPv6:  "fd00::4",
									CurrentDevice: true,
								},
							},
						},
					},
				},
			},
		}

		fillDeploymentTunIPs(expect, actual)

		// Connection IP should be set from actual connection
		if expect.List[0].IPv4 != "192.18.0.1" {
			t.Errorf("expected connection IPv4 to be 192.18.0.1, got %s", expect.List[0].IPv4)
		}
		if expect.List[0].IPv6 != "fd00::1" {
			t.Errorf("expected connection IPv6 to be fd00::1, got %s", expect.List[0].IPv6)
		}

		// Deployment rule IP should be set from actual rule, not actual connection
		if expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv4 != "192.18.0.4" {
			t.Errorf("expected deployment rule LocalTunIPv4 to be 192.18.0.4, got %s", expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv4)
		}
		if expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv6 != "fd00::4" {
			t.Errorf("expected deployment rule LocalTunIPv6 to be fd00::4, got %s", expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv6)
		}
	})

	t.Run("service expectation is filled from actual node-agent rule IP", func(t *testing.T) {
		expect := &connStatus{
			List: []*connection{
				{
					Namespace: "test-ns",
					Status:    "connected",
					ProxyList: []*proxyItem{
						{
							Namespace: "test-ns",
							Workload:  "services/reviews",
							RuleList: []*proxyRule{
								{
									Headers:       map[string]string{"env": "test"},
									LocalTunIPv4:  "127.0.0.1",
									LocalTunIPv6:  "::1",
									CurrentDevice: true,
								},
							},
						},
					},
				},
			},
		}

		actual := &connStatus{
			List: []*connection{
				{
					Namespace: "test-ns",
					Status:    "connected",
					IPv4:      "192.18.0.1",
					IPv6:      "fd00::1",
					ProxyList: []*proxyItem{
						{
							Namespace: "test-ns",
							Workload:  "services/reviews",
							RuleList: []*proxyRule{
								{
									Headers:       map[string]string{"env": "test"},
									LocalTunIPv4:  "192.18.0.5", // different from expected
									LocalTunIPv6:  "fd00::5",
									CurrentDevice: true,
								},
							},
						},
					},
				},
			},
		}

		fillDeploymentTunIPs(expect, actual)

		// Connection IP should still be set from actual connection
		if expect.List[0].IPv4 != "192.18.0.1" {
			t.Errorf("expected connection IPv4 to be 192.18.0.1, got %s", expect.List[0].IPv4)
		}
		if expect.List[0].IPv6 != "fd00::1" {
			t.Errorf("expected connection IPv6 to be fd00::1, got %s", expect.List[0].IPv6)
		}

		if expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv4 != "192.18.0.5" {
			t.Errorf("expected services rule LocalTunIPv4 to be 192.18.0.5, got %s", expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv4)
		}
		if expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv6 != "fd00::5" {
			t.Errorf("expected services rule LocalTunIPv6 to be fd00::5, got %s", expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv6)
		}
	})

	t.Run("no matching actual proxy leaves expected as-is", func(t *testing.T) {
		expect := &connStatus{
			List: []*connection{
				{
					Namespace: "test-ns",
					Status:    "connected",
					ProxyList: []*proxyItem{
						{
							Namespace: "test-ns",
							Workload:  "deployments.apps/other",
							RuleList: []*proxyRule{
								{
									Headers:       map[string]string{"env": "test"},
									LocalTunIPv4:  "192.18.0.9", // original expected value
									LocalTunIPv6:  "fd00::9",
									CurrentDevice: true,
								},
							},
						},
					},
				},
			},
		}

		actual := &connStatus{
			List: []*connection{
				{
					Namespace: "test-ns",
					Status:    "connected",
					IPv4:      "192.18.0.1",
					IPv6:      "fd00::1",
					ProxyList: []*proxyItem{
						{
							Namespace: "test-ns",
							Workload:  "deployments.apps/reviews", // different workload
							RuleList: []*proxyRule{
								{
									Headers:       map[string]string{"env": "test"},
									LocalTunIPv4:  "192.18.0.4",
									LocalTunIPv6:  "fd00::4",
									CurrentDevice: true,
								},
							},
						},
					},
				},
			},
		}

		fillDeploymentTunIPs(expect, actual)

		// Connection IP should still be set from actual connection
		if expect.List[0].IPv4 != "192.18.0.1" {
			t.Errorf("expected connection IPv4 to be 192.18.0.1, got %s", expect.List[0].IPv4)
		}
		if expect.List[0].IPv6 != "fd00::1" {
			t.Errorf("expected connection IPv6 to be fd00::1, got %s", expect.List[0].IPv6)
		}

		// Deployment rule IP should remain as expected (192.18.0.9 and fd00::9)
		if expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv4 != "192.18.0.9" {
			t.Errorf("expected deployment rule LocalTunIPv4 to remain 192.18.0.9, got %s", expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv4)
		}
		if expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv6 != "fd00::9" {
			t.Errorf("expected deployment rule LocalTunIPv6 to remain fd00::9, got %s", expect.List[0].ProxyList[0].RuleList[0].LocalTunIPv6)
		}
	})
}

func (u *ut) checkProxyStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: u.namespace,
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: u.namespace,
			Workload:  "deployments.apps/reviews",
			RuleList: []*proxyRule{{
				Headers:       nil,
				CurrentDevice: true,
				PortMap:       map[int32]int32{9080: 9080, 9081: 9081},
			}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) centerCheckProxyStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: "default",
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: "default",
			Workload:  "deployments.apps/reviews",
			RuleList: []*proxyRule{{
				Headers:       nil,
				CurrentDevice: true,
				PortMap:       map[int32]int32{9080: 9080, 9081: 9081},
			}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) checkProxyWithServiceMeshStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: u.namespace,
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: u.namespace,
			Workload:  "deployments.apps/reviews",
			RuleList: []*proxyRule{{
				Headers:       map[string]string{"env": "test"},
				CurrentDevice: true,
				PortMap:       map[int32]int32{9080: 9080, 9081: 9081},
			}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) centerCheckProxyWithServiceMeshStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: "default",
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: "default",
			Workload:  "deployments.apps/reviews",
			RuleList: []*proxyRule{{
				Headers:       map[string]string{"env": "test"},
				CurrentDevice: true,
				PortMap:       map[int32]int32{9080: 9080, 9081: 9081},
			}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	if !reflect.DeepEqual(statuses, expect) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) checkProxyWithServiceMeshAndGvisorStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: u.namespace,
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: u.namespace,
			Workload:  "services/reviews",
			RuleList: []*proxyRule{{
				Headers:       map[string]string{"env": "test"},
				LocalTunIPv4:  "127.0.0.1",
				LocalTunIPv6:  "::1",
				CurrentDevice: true,
				PortMap:       map[int32]int32{9080: 9080, 9081: 9081},
			}},
		}},
	}}}

	var statuses connStatus
	if err = json.Unmarshal(output, &statuses); err != nil {
		t.Fatal(err)
	}
	fillDeploymentTunIPs(&expect, &statuses)
	opt := cmp.FilterPath(func(p cmp.Path) bool {
		vx := p.Last().String()
		if vx == `["Headers"]` {
			return true
		}
		return false
	}, cmp.Ignore())
	if !cmp.Equal(statuses, expect, opt) {
		marshal, _ := json.Marshal(expect)
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) centerCheckProxyWithServiceMeshAndGvisorStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status", "-o", "json")
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	expect := connStatus{List: []*connection{{
		Namespace: "default",
		Status:    "connected",
		ProxyList: []*proxyItem{{
			Namespace: "default",
			Workload:  "services/reviews",
			RuleList: []*proxyRule{{
				Headers:       map[string]string{"env": "test"},
				LocalTunIPv4:  "127.0.0.1",
				LocalTunIPv6:  "::1",
				CurrentDevice: true,
				PortMap:       map[int32]int32{9080: 8080, 9081: 9081},
			}},
		}},
	}}}

	var statuses connStatus
	opt := cmp.FilterPath(func(p cmp.Path) bool {
		vx := p.Last().String()
		if vx == `["Headers"]` {
			return true
		}
		return false
	}, cmp.Ignore())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		cmd := exec.Command("kubevpn", "status", "-o", "json")
		output, err = cmd.Output()
		if err != nil {
			return false, nil
		}
		statuses = connStatus{}
		if err = json.Unmarshal(output, &statuses); err != nil {
			return false, nil
		}
		fillDeploymentTunIPs(&expect, &statuses)
		return cmp.Equal(statuses, expect, opt), nil
	})
	if err != nil {
		marshal, _ := json.Marshal(expect)
		if list, listErr := u.clientset.CoreV1().ConfigMaps("").List(context.Background(), v1.ListOptions{}); listErr == nil {
			for _, cm := range list.Items {
				if cm.Name == pkgconfig.ConfigMapPodTrafficManager {
					t.Logf("ENVOY_CONFIG for portmap status mismatch (%s):\n%s", cm.Namespace, cm.Data[pkgconfig.KeyEnvoy])
				}
			}
		} else {
			t.Logf("list traffic-manager ConfigMaps failed: %v", listErr)
		}
		t.Fatalf("expect: %s, but was: %s", string(marshal), string(output))
	}
}

func (u *ut) kubevpnUninstall(ns string) func(t *testing.T) {
	if ns != "" {
		return func(t *testing.T) {
			cmd := exec.Command("kubevpn", "uninstall", "kubevpn", "-n", ns)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			err := cmd.Run()
			if err != nil {
				t.Fatal(err)
			}
			cmd = exec.Command("kubectl", "delete", "ns", ns, "--wait")
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			err = cmd.Run()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return func(t *testing.T) {
		cmd := exec.Command("kubevpn", "uninstall", "kubevpn")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (u *ut) kubevpnStatus(t *testing.T) {
	cmd := exec.Command("kubevpn", "status")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) kubevpnQuit(t *testing.T) {
	cmd := exec.Command("kubevpn", "quit")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		t.Fatal(err)
	}
}

func (u *ut) checkServiceShouldNotInNsDefault(t *testing.T) {
	_, err := u.clientset.CoreV1().Services(u.namespace).Get(context.Background(), pkgconfig.ConfigMapPodTrafficManager, v1.GetOptions{})
	if !k8serrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

func (u *ut) kubectl(t *testing.T) {
	// Capture KubeVPN sidecar logs first: the kubectl commands below dump pod status
	// and describe (events, exit codes) but not the sidecar container logs that explain
	// why traffic did not route or a sidecar crash-loops.
	dumpKubeVPNSidecarLogs(t, u.clientset)
	cmdGetPod := exec.Command("kubectl", "get", "pods", "-o", "wide", "-A")
	cmdGetSvc := exec.Command("kubectl", "get", "services", "-o", "wide", "-A")
	cmdDescribePod := exec.Command("kubectl", "describe", "pods", "-A")
	cmdDescribeSvc := exec.Command("kubectl", "describe", "services", "-A")
	for _, cmd := range []*exec.Cmd{cmdGetPod, cmdDescribePod, cmdGetSvc, cmdDescribeSvc} {
		t.Logf("exec: %v", cmd.Args)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (u *ut) init(t *testing.T) {
	var err error

	configFlags := genericclioptions.NewConfigFlags(true)
	f := cmdutil.NewFactory(cmdutil.NewMatchVersionFlags(configFlags))

	if u.restconfig, err = f.ToRESTConfig(); err != nil {
		t.Fatal(err)
	}
	if u.clientset, err = kubernetes.NewForConfig(u.restconfig); err != nil {
		t.Fatal(err)
	}
	if u.namespace, _, err = f.ToRawKubeConfigLoader().Namespace(); err != nil {
		t.Fatal(err)
	}

	go u.startupHttpServer(t, "localhost:9080", local)
	go u.startupHttpServer(t, "localhost:8080", local8080)
}

func (u *ut) startupHttpServer(t *testing.T, addr, str string) {
	var health = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(str))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", health)
	mux.HandleFunc("/health", health)
	t.Logf("Start listening http addr %s ...", addr)
	_ = http.ListenAndServe(addr, mux)
}
