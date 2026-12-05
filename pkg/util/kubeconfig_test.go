package util

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
)

// makeKubeconfig builds a minimal kubeconfig YAML with the given server URL.
func makeKubeconfig(server string) []byte {
	return []byte(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: ` + server + `
    insecure-skip-tls-verify: true
  name: test
contexts:
- context:
    cluster: test
    user: test
  name: test
current-context: test
users:
- name: test
  user:
    token: fake
`)
}

func TestGetAPIServerFromKubeConfigBytes(t *testing.T) {
	tests := []struct {
		name   string
		server string
		want   string // expected IPNet.String(), or "" for nil
	}{
		{
			name:   "IPv4 with port",
			server: "https://10.0.0.1:6443",
			want:   "10.0.0.1/32",
		},
		{
			name:   "IPv4 without port",
			server: "https://192.168.1.100:443",
			want:   "192.168.1.100/32",
		},
		{
			name:   "IPv6 with port",
			server: "https://[fd00::1]:6443",
			want:   "fd00::1/128",
		},
		{
			name:   "hostname returns nil",
			server: "https://kube.example.com:6443",
			want:   "",
		},
		{
			name:   "hostname without port returns nil",
			server: "https://kube.example.com",
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetAPIServerFromKubeConfigBytes(makeKubeconfig(tt.server))
			if tt.want == "" {
				if got != nil {
					t.Fatalf("expected nil, got %s", got.String())
				}
				return
			}
			if got == nil {
				t.Fatalf("expected %s, got nil", tt.want)
			}
			if got.String() != tt.want {
				t.Errorf("got %s, want %s", got.String(), tt.want)
			}
		})
	}
}

func TestGetAPIServerFromKubeConfigBytes_InvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		input []byte
	}{
		{
			name:  "nil bytes",
			input: nil,
		},
		{
			name:  "empty bytes",
			input: []byte{},
		},
		{
			name:  "invalid YAML",
			input: []byte("not valid kubeconfig"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetAPIServerFromKubeConfigBytes(tt.input)
			if got != nil {
				t.Fatalf("expected nil for invalid input, got %s", got.String())
			}
		})
	}
}

func TestGetAPIServerFromKubeConfigBytes_IPv4Mask(t *testing.T) {
	got := GetAPIServerFromKubeConfigBytes(makeKubeconfig("https://172.16.0.5:6443"))
	if got == nil {
		t.Fatal("expected non-nil result")
	}
	expectedMask := net.CIDRMask(32, 32)
	if got.Mask.String() != expectedMask.String() {
		t.Errorf("IPv4 mask: got %s, want %s", got.Mask.String(), expectedMask.String())
	}
}

func TestGetAPIServerFromKubeConfigBytes_IPv6Mask(t *testing.T) {
	got := GetAPIServerFromKubeConfigBytes(makeKubeconfig("https://[2001:db8::1]:6443"))
	if got == nil {
		t.Fatal("expected non-nil result")
	}
	expectedMask := net.CIDRMask(128, 128)
	if got.Mask.String() != expectedMask.String() {
		t.Errorf("IPv6 mask: got %s, want %s", got.Mask.String(), expectedMask.String())
	}
}

func TestConvertToTempKubeconfigFile(t *testing.T) {
	content := makeKubeconfig("https://10.0.0.1:6443")

	t.Run("explicit path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "kubeconfig-test")
		got, err := ConvertToTempKubeconfigFile(content, path)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != path {
			t.Errorf("returned path %q, want %q", got, path)
		}

		data, err := os.ReadFile(got)
		if err != nil {
			t.Fatalf("failed to read written file: %v", err)
		}
		if string(data) != string(content) {
			t.Error("file content does not match input")
		}

		info, err := os.Stat(got)
		if err != nil {
			t.Fatalf("failed to stat file: %v", err)
		}
		// Windows does not honor Unix file permission bits.
		if runtime.GOOS != "windows" {
			perm := info.Mode().Perm()
			if perm != 0600 {
				t.Errorf("file permissions: got %o, want 0600", perm)
			}
		}
	})

	t.Run("auto-generated path", func(t *testing.T) {
		got, err := ConvertToTempKubeconfigFile(content, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer os.Remove(got)

		if got == "" {
			t.Fatal("expected non-empty path")
		}

		data, err := os.ReadFile(got)
		if err != nil {
			t.Fatalf("failed to read written file: %v", err)
		}
		if string(data) != string(content) {
			t.Error("file content does not match input")
		}
	})

	t.Run("invalid path returns error", func(t *testing.T) {
		_, err := ConvertToTempKubeconfigFile(content, "/nonexistent-dir-abc123/kubeconfig")
		if err == nil {
			t.Fatal("expected error for invalid path, got nil")
		}
	})

	// Regression: the auto-generated name used "<cluster>_<ns>_<unix-second>", so
	// two callers writing a kubeconfig for the same cluster in the same second
	// derived the *same* path. When those callers are the root daemon (Connect)
	// and the user daemon (Sync), the root-owned 0644 file cannot be truncated by
	// the user daemon's os.Create -> EACCES ("permission denied"), aborting sync.
	// Every auto-generated path must therefore be unique.
	t.Run("auto-generated paths are unique", func(t *testing.T) {
		const n = 20
		seen := make(map[string]bool, n)
		for i := 0; i < n; i++ {
			got, err := ConvertToTempKubeconfigFile(content, "")
			if err != nil {
				t.Fatalf("call %d: unexpected error: %v", i, err)
			}
			defer os.Remove(got)
			seen[got] = true

			data, err := os.ReadFile(got)
			if err != nil {
				t.Fatalf("call %d: failed to read written file: %v", i, err)
			}
			if string(data) != string(content) {
				t.Fatalf("call %d: file content does not match input", i)
			}
		}
		if len(seen) != n {
			t.Fatalf("expected %d unique temp kubeconfig paths, got %d (collision)", n, len(seen))
		}
	})
}

func TestConvertToTempKubeconfigFileReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	path := filepath.Join(dir, "kubeconfig")
	oldContent := makeKubeconfig("https://old.example.com:6443")
	newContent := makeKubeconfig("https://new.example.com:6443")
	if err := os.WriteFile(target, oldContent, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows symlink creation requires additional privileges: %v", err)
		}
		t.Fatal(err)
	}

	got, err := ConvertToTempKubeconfigFile(newContent, path)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("returned path=%q, want %q", got, path)
	}
	assertKubeconfigFileContent(t, path, newContent)
	assertKubeconfigFileContent(t, target, oldContent)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("materialized path is still a symlink")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("replacement mode=%o, want 0600", info.Mode().Perm())
	}
}

func TestConvertToTempKubeconfigFileReplacesPermissiveExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kubeconfig")
	observer := filepath.Join(dir, "existing-inode-observer")
	oldContent := makeKubeconfig("https://old.example.com:6443")
	newContent := makeKubeconfig("https://new.example.com:6443")
	if err := os.WriteFile(path, oldContent, 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, observer); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows hard link creation is unavailable: %v", err)
		}
		t.Fatal(err)
	}

	got, err := ConvertToTempKubeconfigFile(newContent, path)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("returned path=%q, want %q", got, path)
	}
	assertKubeconfigFileContent(t, path, newContent)
	assertKubeconfigFileContent(t, observer, oldContent)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("replacement mode=%o, want 0600", info.Mode().Perm())
		}
	}
}

func assertKubeconfigFileContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s content differs", path)
	}
	if _, err = clientcmd.Load(got); err != nil {
		t.Fatalf("%s is not loadable kubeconfig: %v", path, err)
	}
}

func TestInitFactoryByBytes(t *testing.T) {
	content := makeKubeconfig("https://10.0.0.1:6443")

	t.Run("builds factory and honors namespace override", func(t *testing.T) {
		f := InitFactoryByBytes(content, "my-ns")
		if f == nil {
			t.Fatal("expected non-nil factory")
		}
		cfg, err := f.ToRESTConfig()
		if err != nil {
			t.Fatalf("ToRESTConfig: %v", err)
		}
		if cfg.Host == "" {
			t.Fatal("expected non-empty host in rest config")
		}
		ns, _, err := f.ToRawKubeConfigLoader().Namespace()
		if err != nil {
			t.Fatalf("Namespace: %v", err)
		}
		if ns != "my-ns" {
			t.Fatalf("namespace override not honored: got %q, want %q", ns, "my-ns")
		}
		// RESTMapper construction is lazy (deferred discovery), so it must not
		// error without a live server.
		if _, err = f.ToRESTMapper(); err != nil {
			t.Fatalf("ToRESTMapper: %v", err)
		}
	})

	t.Run("malformed bytes surface error lazily from ToRESTConfig", func(t *testing.T) {
		f := InitFactoryByBytes([]byte("::not a kubeconfig::"), "ns")
		if f == nil {
			t.Fatal("expected non-nil factory even for malformed bytes")
		}
		if _, err := f.ToRESTConfig(); err == nil {
			t.Fatal("expected error from ToRESTConfig for malformed kubeconfig")
		}
	})

	// Regression: the byte-backed RESTMapper must expand short resource names
	// (svc → services) like the standard kubectl Factory. Without a
	// ShortcutExpander, `kubevpn proxy svc/reviews` failed with
	// "the server doesn't have a resource type svc".
	t.Run("RESTMapper expands short resource names", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(metav1.APIVersions{Versions: []string{"v1"}})
		})
		mux.HandleFunc("/api/v1", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(metav1.APIResourceList{
				GroupVersion: "v1",
				APIResources: []metav1.APIResource{
					{Name: "services", Namespaced: true, Kind: "Service", ShortNames: []string{"svc"}},
				},
			})
		})
		mux.HandleFunc("/apis", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(metav1.APIGroupList{})
		})
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		f := InitFactoryByBytes(makeKubeconfig(srv.URL), "ns")
		mapper, err := f.ToRESTMapper()
		if err != nil {
			t.Fatalf("ToRESTMapper: %v", err)
		}
		gvr, err := mapper.ResourceFor(schema.GroupVersionResource{Resource: "svc"})
		if err != nil {
			t.Fatalf("short name %q did not resolve: %v", "svc", err)
		}
		if gvr.Resource != "services" {
			t.Fatalf("svc resolved to %q, want %q", gvr.Resource, "services")
		}
	})
}
