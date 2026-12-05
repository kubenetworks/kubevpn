package cmds

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	yaml "sigs.k8s.io/yaml/goyaml.v3"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

const statusAliasIsolatedHomeEnv = "KUBEVPN_TEST_STATUS_ALIAS_ISOLATED_HOME"

const (
	statusAliasWorkloadUID = "12345678-1234-1234-1234-111111111111"
	statusAliasManagerUID  = "12345678-1234-1234-1234-abcdefabcdef"
	statusAliasToken       = "status-alias-secret-token"
)

func TestStatusAliasInlineUsesMemoryAndManagerNamespace(t *testing.T) {
	isolateStatusAliasTest(t)

	for _, tt := range []struct {
		name             string
		managerFlag      string
		managerInstalled bool
		wantID           string
		wantNamespace    string
	}{
		{name: "explicit manager namespace", managerFlag: "kubevpn", managerInstalled: true, wantID: "abcdefabcdef", wantNamespace: "kubevpn"},
		{name: "detected manager namespace", managerInstalled: true, wantID: "abcdefabcdef", wantNamespace: "kubevpn"},
		{name: "no manager falls back to workload namespace", managerInstalled: false, wantID: "111111111111", wantNamespace: "default"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := newNamespaceAPIServer(t, "kubevpn", statusAliasManagerUID, tt.managerInstalled)
			raw := kubeconfigJSONForServer(server.URL)
			flags := []string{"connect", "--namespace=default", "--kubeconfig-json=" + raw}
			if tt.managerFlag != "" {
				flags = append(flags, "--manager-namespace="+tt.managerFlag)
			}
			aliasFile := writeAliasConfig(t, "dev", flags)
			before := snapshotRegularFiles(t, config.GetTempPath())

			id, err := getConnectionIDForAliasTest(t, aliasFile, "dev")
			if err != nil {
				t.Fatalf("resolve connection ID: %v (requests=%v)", err, server.requestPaths())
			}
			if id != tt.wantID {
				t.Fatalf("connection ID=%q, want %q from namespace %q", id, tt.wantID, tt.wantNamespace)
			}
			assertFileSetEqual(t, before, snapshotRegularFiles(t, config.GetTempPath()))
			if !slices.Contains(server.requestPaths(), "/api/v1/namespaces/"+tt.wantNamespace) {
				t.Fatalf("manager namespace UID was not queried; requests=%v", server.requestPaths())
			}
			if tt.managerFlag != "" && slices.Contains(server.requestPaths(), "/api/v1/namespaces/default/pods") {
				t.Fatalf("explicit manager namespace unexpectedly ran detection; requests=%v", server.requestPaths())
			}
		})
	}
}

func TestStatusAliasInlineCommandFiltersWithoutCredentialOutput(t *testing.T) {
	isolateStatusAliasTest(t)

	server := newNamespaceAPIServer(t, "kubevpn", statusAliasManagerUID, true)
	raw := kubeconfigJSONForServer(server.URL)
	aliasFile := writeAliasConfig(t, "dev", []string{
		"connect", "--namespace=default", "--manager-namespace=kubevpn", "--kubeconfig-json", raw,
	})
	client := &statusAliasRPCClient{response: &rpc.StatusResponse{
		CurrentConnectionID: "abcdefabcdef",
		List:                []*rpc.Status{{ConnectionID: "abcdefabcdef", Namespace: "default", Status: "connected"}},
	}}
	oldClient := readOnlyDaemonClient
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) { return client, nil }
	t.Cleanup(func() { readOnlyDaemonClient = oldClient })
	before := snapshotRegularFiles(t, config.GetTempPath())

	root := NewKubeVPNCommand()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"status", "--alias", "dev", "--kubevpnconfig", aliasFile, "--output", "json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("status --alias failed: %v\n%s", err, output.String())
	}
	if client.request == nil || !reflect.DeepEqual(client.request.ConnectionIDs, []string{"abcdefabcdef"}) {
		t.Fatalf("status request=%v, want only the manager-derived connection ID", client.request)
	}
	for _, forbidden := range []string{raw, statusAliasToken, "certificate-authority-data"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("status output leaked inline credential material %q: %s", forbidden, output.String())
		}
	}
	assertFileSetEqual(t, before, snapshotRegularFiles(t, config.GetTempPath()))
}

func TestStatusAliasInlineRejectsMalformedWithoutAmbientFallback(t *testing.T) {
	isolateStatusAliasTest(t)

	server := newNamespaceAPIServer(t, "kubevpn", statusAliasManagerUID, true)
	ambient := filepath.Join(t.TempDir(), "ambient-kubeconfig")
	if err := os.WriteFile(ambient, []byte(kubeconfigJSONForServer(server.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", ambient)
	const malformed = "{status-alias-malformed-secret"
	aliasFile := writeAliasConfig(t, "dev", []string{
		"connect", "--namespace=default", "--kubeconfig-json=" + malformed,
	})
	before := snapshotRegularFiles(t, config.GetTempPath())

	_, err := getConnectionIDForAliasTest(t, aliasFile, "dev")
	if err == nil || !strings.Contains(err.Error(), `alias "dev": invalid inline kubeconfig`) {
		t.Fatalf("error=%v, want sanitized inline validation failure", err)
	}
	if strings.Contains(err.Error(), malformed) {
		t.Fatalf("error leaked malformed inline value: %v", err)
	}
	if paths := server.requestPaths(); len(paths) != 0 {
		t.Fatalf("invalid inline kubeconfig fell back to ambient config; requests=%v", paths)
	}
	assertFileSetEqual(t, before, snapshotRegularFiles(t, config.GetTempPath()))
}

func TestStatusAliasInlineClosesSSHTunnel(t *testing.T) {
	isolateStatusAliasTest(t)

	server := newNamespaceAPIServer(t, "kubevpn", statusAliasManagerUID, true)
	sshServer := newStatusAliasSSHServer(t)
	raw := kubeconfigJSONForServer(server.URL)
	aliasFile := writeAliasConfig(t, "dev", []string{
		"connect", "--namespace=default", "--manager-namespace=kubevpn", "--kubeconfig-json=" + raw,
		"--ssh-addr=" + sshServer.addr, "--ssh-username=test", "--ssh-password=test",
	})
	before := snapshotRegularFiles(t, config.GetTempPath())

	id, err := getConnectionIDForAliasTest(t, aliasFile, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if id != "abcdefabcdef" {
		t.Fatalf("connection ID=%q through SSH, want manager-derived ID", id)
	}
	sshServer.waitForNoConnections(t)
	assertFileSetEqual(t, before, snapshotRegularFiles(t, config.GetTempPath()))
}

func TestStatusAliasInlineOrdinaryCommandsHaveNoInlineFlag(t *testing.T) {
	root := NewKubeVPNCommand()
	if root.PersistentFlags().Lookup("kubeconfig-json") != nil {
		t.Fatal("root command exposes alias-only inline kubeconfig")
	}
	for _, command := range root.Commands() {
		if command.Flags().Lookup("kubeconfig-json") != nil || command.PersistentFlags().Lookup("kubeconfig-json") != nil {
			t.Errorf("ordinary command %s exposes alias-only inline kubeconfig", command.Name())
		}
	}
}

func isolateStatusAliasTest(t *testing.T) {
	t.Helper()
	if os.Getenv(statusAliasIsolatedHomeEnv) == "1" {
		return
	}
	home := t.TempDir()
	command := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	command.Env = append(os.Environ(),
		"HOME="+home,
		"USERPROFILE="+home,
		"KUBECONFIG="+filepath.Join(home, "missing-ambient-kubeconfig"),
		"KUBEVPNCONFIG=",
		"HELM_DRIVER=secret",
		statusAliasIsolatedHomeEnv+"=1",
	)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated status alias test failed: %v\n%s", err, output)
	}
}

func getConnectionIDForAliasTest(t *testing.T, aliasFile, name string) (string, error) {
	t.Helper()
	configs, err := ParseAndGet(aliasFile, "", name)
	if err != nil {
		return "", err
	}
	if len(configs) != 1 {
		return "", fmt.Errorf("got %d resolved aliases, want one", len(configs))
	}
	root := NewKubeVPNCommand()
	var statusCommand *cobra.Command
	for _, command := range root.Commands() {
		if command.Name() == "status" {
			statusCommand = command
			break
		}
	}
	if statusCommand == nil {
		t.Fatal("status command is not registered")
	}
	statusCommand.SetContext(context.Background())
	return GetConnectionIDByConfig(statusCommand, configs[0])
}

type statusAliasRPCClient struct {
	rpc.DaemonClient
	response *rpc.StatusResponse
	request  *rpc.StatusRequest
}

func (c *statusAliasRPCClient) Status(_ context.Context, request *rpc.StatusRequest, _ ...grpc.CallOption) (*rpc.StatusResponse, error) {
	c.request = request
	return c.response, nil
}

type namespaceAPIServer struct {
	*httptest.Server
	mu               sync.Mutex
	paths            []string
	managerNamespace string
	managerUID       string
	managerInstalled bool
}

func newNamespaceAPIServer(t *testing.T, managerNamespace, managerUID string, managerInstalled bool) *namespaceAPIServer {
	t.Helper()
	s := &namespaceAPIServer{managerNamespace: managerNamespace, managerUID: managerUID, managerInstalled: managerInstalled}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, request.URL.Path)
		s.mu.Unlock()
		writeJSON := func(value any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		switch request.URL.Path {
		case "/api/v1/namespaces/default":
			writeJSON(&corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID(statusAliasWorkloadUID)}})
		case "/api/v1/namespaces/" + managerNamespace:
			writeJSON(&corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: managerNamespace, UID: types.UID(managerUID)}})
		case "/api/v1/namespaces/default/pods", "/api/v1/namespaces/" + managerNamespace + "/pods":
			list := &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}}
			if managerInstalled && request.URL.Path == "/api/v1/namespaces/"+managerNamespace+"/pods" {
				list.Items = []corev1.Pod{statusAliasManagerPod(managerNamespace)}
			}
			writeJSON(list)
		case "/api/v1/namespaces/" + managerNamespace + "/configmaps/" + config.ConfigMapPodTrafficManager:
			if managerInstalled {
				writeJSON(&corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: managerNamespace}})
				return
			}
			writeNamespaceAPINotFound(w)
		case "/version":
			writeJSON(&version.Info{Major: "1", Minor: "30", GitVersion: "v1.30.0"})
		case "/api/v1/secrets":
			writeJSON(&corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}})
		default:
			writeNamespaceAPINotFound(w)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func statusAliasManagerPod(namespace string) corev1.Pod {
	return corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: config.ConfigMapPodTrafficManager, Namespace: namespace, Labels: map[string]string{"app": config.ConfigMapPodTrafficManager}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: config.ContainerTrafficManager}}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: config.ContainerTrafficManager, Ready: true}},
		},
	}
}

func writeNamespaceAPINotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound})
}

func (s *namespaceAPIServer) requestPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.paths)
}

func kubeconfigJSONForServer(serverURL string) string {
	raw, err := json.Marshal(map[string]any{
		"apiVersion":      "v1",
		"kind":            "Config",
		"current-context": "status-alias",
		"clusters": []any{map[string]any{
			"name": "status-alias",
			"cluster": map[string]any{
				"server":                     serverURL,
				"certificate-authority-data": "c3RhdHVzLWFsaWFzLWNlcnRpZmljYXRl",
			},
		}},
		"contexts": []any{map[string]any{
			"name":    "status-alias",
			"context": map[string]any{"cluster": "status-alias", "user": "status-alias", "namespace": "default"},
		}},
		"users": []any{map[string]any{
			"name": "status-alias",
			"user": map[string]any{"token": statusAliasToken},
		}},
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func writeAliasConfig(t *testing.T, name string, flags []string) string {
	t.Helper()
	content, err := yaml.Marshal(Config{Name: name, Flags: flags})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "aliases.yaml")
	if err = os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func snapshotRegularFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[relative] = fmt.Sprintf("%d:%s", info.Size(), info.Mode().String())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func assertFileSetEqual(t *testing.T, before, after map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("temporary files changed:\nbefore=%v\nafter=%v", before, after)
	}
}

// statusAliasSSHServer is a real, password-authenticated SSH server supporting
// direct-tcpip forwarding to the httptest API server. It tracks SSH connections
// so the test can prove status-scoped cancellation closes the tunnel pool.
type statusAliasSSHServer struct {
	addr    string
	mu      sync.Mutex
	active  map[net.Conn]struct{}
	changed chan struct{}
}

func newStatusAliasSSHServer(t *testing.T) *statusAliasSSHServer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig := &gossh.ServerConfig{PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) {
		return nil, nil
	}}
	serverConfig.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &statusAliasSSHServer{addr: listener.Addr().String(), active: map[net.Conn]struct{}{}, changed: make(chan struct{}, 1)}
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			s.mu.Lock()
			s.active[connection] = struct{}{}
			s.mu.Unlock()
			s.signal()
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer func() {
					_ = connection.Close()
					s.mu.Lock()
					delete(s.active, connection)
					s.mu.Unlock()
					s.signal()
				}()
				sshConnection, channels, requests, handshakeErr := gossh.NewServerConn(connection, serverConfig)
				if handshakeErr != nil {
					return
				}
				defer sshConnection.Close()
				go gossh.DiscardRequests(requests)
				for channel := range channels {
					if channel.ChannelType() != "direct-tcpip" {
						_ = channel.Reject(gossh.UnknownChannelType, "only direct-tcpip is supported")
						continue
					}
					var target struct {
						DestinationAddress string
						DestinationPort    uint32
						OriginAddress      string
						OriginPort         uint32
					}
					if unmarshalErr := gossh.Unmarshal(channel.ExtraData(), &target); unmarshalErr != nil {
						_ = channel.Reject(gossh.Prohibited, "invalid forwarding request")
						continue
					}
					upstream, dialErr := net.DialTimeout("tcp", net.JoinHostPort(target.DestinationAddress, strconv.Itoa(int(target.DestinationPort))), 3*time.Second)
					if dialErr != nil {
						_ = channel.Reject(gossh.ConnectionFailed, dialErr.Error())
						continue
					}
					stream, channelRequests, acceptChannelErr := channel.Accept()
					if acceptChannelErr != nil {
						_ = upstream.Close()
						continue
					}
					workers.Add(1)
					go func() {
						defer workers.Done()
						defer stream.Close()
						defer upstream.Close()
						go gossh.DiscardRequests(channelRequests)
						copyDone := make(chan struct{})
						go func() {
							_, _ = io.Copy(stream, upstream)
							close(copyDone)
						}()
						_, _ = io.Copy(upstream, stream)
						_ = upstream.Close()
						<-copyDone
					}()
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		s.mu.Lock()
		for connection := range s.active {
			_ = connection.Close()
		}
		s.mu.Unlock()
		workers.Wait()
	})
	return s
}

func (s *statusAliasSSHServer) signal() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *statusAliasSSHServer) activeConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

func (s *statusAliasSSHServer) waitForNoConnections(t *testing.T) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		if s.activeConnections() == 0 {
			return
		}
		select {
		case <-s.changed:
		case <-deadline.C:
			t.Fatalf("status returned with %d SSH tunnel connections still open", s.activeConnections())
		}
	}
}
