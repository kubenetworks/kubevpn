package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

type mainTestDaemon struct {
	rpc.UnimplementedDaemonServer
}

func (mainTestDaemon) Upgrade(context.Context, *rpc.UpgradeRequest) (*rpc.UpgradeResponse, error) {
	return &rpc.UpgradeResponse{NeedUpgrade: false}, nil
}

const mainInheritanceHelperEnv = "KUBEVPN_TEST_MAIN_INHERITANCE"

func TestMainInheritanceHelper(t *testing.T) {
	if os.Getenv(mainInheritanceHelperEnv) != "1" {
		return
	}
	// Drive the actual main.go entry function. MCP is stdio-only and remains
	// blocked until the parent closes its input, making inherited Close observable.
	os.Args = []string{"kubevpn", "mcp"}
	os.Exit(run())
}

func TestFinalReviewMainChildInheritsAndClosesReference(t *testing.T) {
	dir, err := os.MkdirTemp("", "kmcp-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	credential := filepath.Join(dir, "credential")
	if err := os.WriteFile(credential, []byte("credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster: {server: "http://127.0.0.1:1"}
contexts:
- name: test
  context: {cluster: test, user: test, namespace: default}
current-context: test
users:
- name: test
  user: {}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	referenceDir := filepath.Join(dir, ".kubevpn", "temp", "process-references")
	parent := lifecycle.StartProcess(lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "alias-main-parent"}, referenceDir)
	if err := parent.AddFileReference(credential); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(dir, ".kubevpn", "daemon", "user_daemon.sock")
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	socket, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	grpcServer := grpc.NewServer()
	rpc.RegisterDaemonServer(grpcServer, mainTestDaemon{})
	grpc_health_v1.RegisterHealthServer(grpcServer, health.NewServer())
	go func() { _ = grpcServer.Serve(socket) }()
	t.Cleanup(grpcServer.Stop)
	stdinReader, stdinWriter := io.Pipe()
	child := exec.Command(os.Args[0], "-test.run=^TestMainInheritanceHelper$")
	child.Env = append(os.Environ(), mainInheritanceHelperEnv+"=1", "KUBECONFIG="+kubeconfig, "HOME="+dir, "USERPROFILE="+dir)
	child.Stdin = stdinReader
	var output bytes.Buffer
	child.Stdout = &output
	child.Stderr = &output
	if err := parent.ApplyToCommand(child); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		t.Logf("main child output: %s", output.String())
		_ = child.Process.Kill()
		_ = stdinWriter.Close()
		_ = parent.Close(t.Context())
	})
	waitMainReferenceCount(t, referenceDir, 2)
	if err := stdinWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	waitMainReferenceCount(t, referenceDir, 1)
	if err := parent.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitMainReferenceCount(t, referenceDir, 0)
}

func waitMainReferenceCount(t *testing.T, dir string, count int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		records := 0
		for _, entry := range entries {
			if filepath.Ext(entry.Name()) == ".json" {
				records++
			}
		}
		if records == count {
			return
		}
		if count == 0 && records > 0 {
			// A stale parent record may require one liveness/lock-convergent reap.
			_, _ = lifecycle.ProcessFileReferences(dir)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("reference record count did not converge to %d", count)
}
