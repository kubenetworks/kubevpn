package action

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
)

type testLogsRPCServer struct {
	grpc.ServerStream
	ctx      context.Context
	request  *rpc.LogRequest
	messages []string
}

func (s *testLogsRPCServer) Context() context.Context {
	return s.ctx
}

func (s *testLogsRPCServer) Recv() (*rpc.LogRequest, error) {
	return s.request, nil
}

func (s *testLogsRPCServer) Send(response *rpc.LogResponse) error {
	s.messages = append(s.messages, response.GetMessage())
	return nil
}

func TestLogsRPCUsesSharedLocalReader(t *testing.T) {
	const helperEnv = "KUBEVPN_TEST_LOGS_RPC_HELPER"
	if os.Getenv(helperEnv) == "1" {
		stream := &testLogsRPCServer{
			ctx:     context.Background(),
			request: &rpc.LogRequest{Lines: 1, ConnectionID: "abc"},
		}
		if err := (&Server{}).Logs(stream); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, message := range stream.messages {
			_, _ = fmt.Fprint(os.Stdout, message)
		}
		return
	}

	dir := t.TempDir()
	logDir := filepath.Join(dir, config.HOME, config.Log)
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, config.UserLogFile), []byte("user-old\n[connID=abc] user-new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, config.SudoLogFile), []byte("root-old\n[connID=abc] root-new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLogsRPCUsesSharedLocalReader$")
	cmd.Env = append(os.Environ(), "HOME="+dir, "USERPROFILE="+dir, helperEnv+"=1", "KUBECONFIG="+filepath.Join(dir, "missing-kubeconfig"))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Logs RPC failed: %v\n%s", err, output)
	}
	got := string(output)
	for _, want := range []string{"[USER] [connID=abc] user-new\n", "[ROOT] [connID=abc] root-new\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("Logs RPC output=%q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "user-old") || strings.Contains(got, "root-old") {
		t.Fatalf("Logs RPC ignored last-N lines: %q", got)
	}
}
