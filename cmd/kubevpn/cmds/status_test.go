package cmds

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"k8s.io/cli-runtime/pkg/printers"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

func TestPrintProxyAndSync(t *testing.T) {
	var status = &rpc.StatusResponse{
		List: []*rpc.Status{
			{
				ConnectionID: "9c775fd22b84",
				Cluster:      "ccm6epn7qvcplhs3o8p00",
				Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun4",
				ProxyList: []*rpc.Proxy{
					{
						ConnectionID: "9c775fd22b84",
						Cluster:      "ccm6epn7qvcplhs3o8p00",
						Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
						Namespace:    "vke-system",
						Workload:     "deployment.apps/authors",
						RuleList: []*rpc.ProxyRule{
							{
								Headers:       map[string]string{"user": "naison"},
								LocalTunIPv4:  "198.18.0.103",
								LocalTunIPv6:  "2001:2::999d",
								CurrentDevice: false,
								PortMap:       map[int32]int32{8910: 8910},
							},
						},
					},
				},
				SyncList: []*rpc.Sync{
					{
						ConnectionID: "9c775fd22b84",
						Cluster:      "ccm6epn7qvcplhs3o8p00",
						Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
						Namespace:    "vke-system",
						Workload:     "deployment.apps/ratings",
						RuleList: []*rpc.SyncRule{{
							Headers:     map[string]string{"user": "naison"},
							DstWorkload: "deployment.apps/ratings-sync-5ngn6",
						}},
					},
				},
			},
			{
				ConnectionID: "38e6a2f11443",
				Cluster:      "ccnepblsebp68ivej4a20",
				Kubeconfig:   "/Users/bytedance/.kube/dev_fy_config_new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun5",
				ProxyList:    []*rpc.Proxy{},
				SyncList:     []*rpc.Sync{},
			},
		},
	}
	output, err := genOutput(status, FormatTable)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(output)
}

func TestPrintProxy(t *testing.T) {
	var status = &rpc.StatusResponse{
		List: []*rpc.Status{
			{
				ConnectionID: "9c775fd22b84",
				Cluster:      "ccm6epn7qvcplhs3o8p00",
				Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun4",
				ProxyList: []*rpc.Proxy{
					{
						ConnectionID: "9c775fd22b84",
						Cluster:      "ccm6epn7qvcplhs3o8p00",
						Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
						Namespace:    "vke-system",
						Workload:     "deployment.apps/authors",
						RuleList: []*rpc.ProxyRule{
							{
								Headers:       map[string]string{"user": "naison"},
								LocalTunIPv4:  "198.18.0.103",
								LocalTunIPv6:  "2001:2::999d",
								CurrentDevice: false,
								PortMap:       map[int32]int32{8910: 8910},
							},
						},
					},
				},
				SyncList: []*rpc.Sync{},
			},
			{
				ConnectionID: "38e6a2f11443",
				Cluster:      "ccnepblsebp68ivej4a20",
				Kubeconfig:   "/Users/bytedance/.kube/dev_fy_config_new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun5",
				ProxyList:    []*rpc.Proxy{},
				SyncList:     []*rpc.Sync{},
			},
		},
	}
	output, err := genOutput(status, FormatTable)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(output)
}

func TestPrintSync(t *testing.T) {
	var status = &rpc.StatusResponse{
		List: []*rpc.Status{
			{
				ConnectionID: "9c775fd22b84",
				Cluster:      "ccm6epn7qvcplhs3o8p00",
				Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun4",
				ProxyList:    []*rpc.Proxy{},
				SyncList: []*rpc.Sync{
					{
						ConnectionID: "9c775fd22b84",
						Cluster:      "ccm6epn7qvcplhs3o8p00",
						Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
						Namespace:    "vke-system",
						Workload:     "deployment.apps/ratings",
						RuleList: []*rpc.SyncRule{{
							Headers:     map[string]string{"user": "naison"},
							DstWorkload: "deployment.apps/ratings-sync-5ngn6",
						}},
					},
				},
			},
			{
				ConnectionID: "38e6a2f11443",
				Cluster:      "ccnepblsebp68ivej4a20",
				Kubeconfig:   "/Users/bytedance/.kube/dev_fy_config_new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun5",
				ProxyList:    []*rpc.Proxy{},
				SyncList:     []*rpc.Sync{},
			},
		},
	}
	output, err := genOutput(status, FormatTable)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(output)
}

func TestGenSyncMsgMapsSourcesToClonesByPosition(t *testing.T) {
	tests := []struct {
		name       string
		workload   string
		rules      []*rpc.SyncRule
		wantNames  []string
		wantClones []string
	}{
		{
			name: "aligned sources and rules", workload: "a,b", rules: []*rpc.SyncRule{{DstWorkload: "A"}, {DstWorkload: "B"}},
			wantNames: []string{"a", "b"}, wantClones: []string{"A", "B"},
		},
		{
			name: "mismatched count retains joined compatibility display", workload: "a,b", rules: []*rpc.SyncRule{{DstWorkload: "A"}},
			wantNames: []string{"a,b"}, wantClones: []string{"A"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			writer := printers.GetNewTabWriter(&output)
			genSyncMsg(writer, []*rpc.Status{{
				ConnectionID: "conn", SyncList: []*rpc.Sync{{Namespace: "ns", Workload: tt.workload, SyncthingGUIAddr: "gui", RuleList: tt.rules}},
			}})
			if err := writer.Flush(); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(output.String()), "\n")
			if len(lines) != len(tt.rules)+1 {
				t.Fatalf("output lines=%q", lines)
			}
			for i := range tt.rules {
				fields := strings.Fields(lines[i+1])
				if len(fields) != 6 || fields[2] != tt.wantNames[i] || fields[4] != tt.wantClones[i] {
					t.Fatalf("rule %d source/clone row=%v, want %s -> %s", i, fields, tt.wantNames[i], tt.wantClones[i])
				}
			}
		})
	}
}

func TestPrint(t *testing.T) {
	var status = &rpc.StatusResponse{
		List: []*rpc.Status{
			{
				ConnectionID: "9c775fd22b84",
				Cluster:      "ccm6epn7qvcplhs3o8p00",
				Kubeconfig:   "/Users/bytedance/.kube/test-feiyan-config-private-new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun4",
				ProxyList:    []*rpc.Proxy{},
				SyncList:     []*rpc.Sync{},
			},
			{
				ConnectionID: "38e6a2f11443",
				Cluster:      "ccnepblsebp68ivej4a20",
				Kubeconfig:   "/Users/bytedance/.kube/dev_fy_config_new",
				Namespace:    "vke-system",
				Status:       "connected",
				Netif:        "utun5",
				ProxyList:    []*rpc.Proxy{},
				SyncList:     []*rpc.Sync{},
			},
		},
	}
	output, err := genOutput(status, FormatTable)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(output)
}
