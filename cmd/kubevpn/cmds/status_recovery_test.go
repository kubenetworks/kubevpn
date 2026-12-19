package cmds

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func init() {
	// Command tests use RPC fakes and must not launch real daemon processes. The
	// recovery tests below replace these seams to verify the production call order.
	statusStartupDaemon = func(context.Context) error { return nil }
	statusWaitForRecovery = func(context.Context) error { return nil }
}

func TestStatusStartsDaemonsAndWaitsBeforeQuery(t *testing.T) {
	oldStart, oldWait, oldClient, oldReadOnly, oldSnapshot := statusStartupDaemon, statusWaitForRecovery, liveDaemonClient, readOnlyDaemonClient, readOnlySnapshot
	t.Cleanup(func() {
		statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait
		liveDaemonClient, readOnlyDaemonClient, readOnlySnapshot = oldClient, oldReadOnly, oldSnapshot
	})
	var calls []string
	statusStartupDaemon = func(context.Context) error {
		calls = append(calls, "startup")
		return nil
	}
	statusWaitForRecovery = func(context.Context) error {
		calls = append(calls, "wait")
		return nil
	}
	client := &readOnlyRPCClient{statusResponse: &rpc.StatusResponse{}}
	liveDaemonClient = func(bool) (rpc.DaemonClient, error) {
		calls = append(calls, "query")
		return client, nil
	}
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) {
		t.Fatal("status used read-only daemon acquisition")
		return nil, nil
	}
	readOnlySnapshot = func() (lifecycle.State, error) {
		t.Fatal("status used offline Store after successful recovery")
		return lifecycle.State{}, nil
	}
	cmd := CmdStatus(nil)
	cmd.SetArgs([]string{"--output", "json"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status recovery failed: %v\n%s", err, output.String())
	}
	if want := []string{"startup", "wait", "query"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("call order=%v, want %v", calls, want)
	}
}

func TestStatusReturnsLiveAcquisitionFailureAfterRecovery(t *testing.T) {
	oldStart, oldWait, oldClient, oldReadOnly, oldSnapshot := statusStartupDaemon, statusWaitForRecovery, liveDaemonClient, readOnlyDaemonClient, readOnlySnapshot
	t.Cleanup(func() {
		statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait
		liveDaemonClient, readOnlyDaemonClient, readOnlySnapshot = oldClient, oldReadOnly, oldSnapshot
	})
	statusStartupDaemon = func(context.Context) error { return nil }
	statusWaitForRecovery = func(context.Context) error { return nil }
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) {
		t.Fatal("status fell back to read-only daemon acquisition")
		return nil, nil
	}
	readOnlySnapshot = func() (lifecycle.State, error) {
		t.Fatal("status fell back to the offline Store")
		return lifecycle.State{}, nil
	}
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "daemon-not-running", err: config.ErrDaemonNotRunning},
		{name: "socket-unavailable", err: status.Error(codes.Unavailable, "socket disappeared after readiness")},
		{name: "probe-failure", err: errors.New("live acquisition failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			liveDaemonClient = func(bool) (rpc.DaemonClient, error) { return nil, test.err }
			cmd := CmdStatus(nil)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetArgs([]string{"--output", "json"})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			if err := cmd.Execute(); !errors.Is(err, test.err) {
				t.Fatalf("status acquisition error=%v, want %v", err, test.err)
			}
			if output.Len() != 0 {
				t.Fatalf("status rendered stale output after acquisition failure: %q", output.String())
			}
		})
	}
}

func TestStatusRecoveryStopsOnStartupFailure(t *testing.T) {
	startupErr := errors.New("startup failed")
	oldStart, oldWait := statusStartupDaemon, statusWaitForRecovery
	t.Cleanup(func() { statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait })
	statusStartupDaemon = func(context.Context) error { return startupErr }
	statusWaitForRecovery = func(context.Context) error {
		t.Fatal("recovery wait ran after startup failure")
		return nil
	}
	cmd := CmdStatus(nil)
	cmd.SetArgs([]string{"--output", "json"})
	if err := cmd.Execute(); !errors.Is(err, startupErr) {
		t.Fatalf("status error=%v, want startup failure", err)
	}
}

func TestStatusRecoveryStopsOnWaitFailure(t *testing.T) {
	waitErr := errors.New("recovery wait failed")
	oldStart, oldWait := statusStartupDaemon, statusWaitForRecovery
	t.Cleanup(func() { statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait })
	statusStartupDaemon = func(context.Context) error { return nil }
	statusWaitForRecovery = func(context.Context) error { return waitErr }
	cmd := CmdStatus(nil)
	cmd.SetArgs([]string{"--output", "json"})
	if err := cmd.Execute(); !errors.Is(err, waitErr) {
		t.Fatalf("status error=%v, want recovery wait failure", err)
	}
}

func TestStatusStartupFailurePreservesStore(t *testing.T) {
	const helperEnv = "KUBEVPN_TEST_STATUS_STARTUP_FAILURE_STORE"
	if os.Getenv(helperEnv) == "1" {
		storePath := config.GetLifecycleStorePath()
		before, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		startupErr := errors.New("isolated startup failure")
		statusStartupDaemon = func(context.Context) error { return startupErr }
		statusWaitForRecovery = func(context.Context) error {
			t.Fatal("recovery wait ran after startup failure")
			return nil
		}
		liveDaemonClient = func(bool) (rpc.DaemonClient, error) {
			t.Fatal("live query ran after startup failure")
			return nil, nil
		}
		readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) {
			t.Fatal("read-only query ran after startup failure")
			return nil, nil
		}
		readOnlySnapshot = func() (lifecycle.State, error) {
			t.Fatal("offline Store fallback ran after startup failure")
			return lifecycle.State{}, nil
		}
		cmd := CmdStatus(nil)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs([]string{"--output", "json"})
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		if err = cmd.Execute(); !errors.Is(err, startupErr) {
			t.Fatalf("status startup error=%v, want %v", err, startupErr)
		}
		if output.Len() != 0 {
			t.Fatalf("startup failure rendered output %q", output.String())
		}
		after, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Fatal("startup failure changed retained Store bytes")
		}
		return
	}

	home := t.TempDir()
	storePath := filepath.Join(home, config.HOME, config.Daemon, "resources.yaml")
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, []byte("retained Store bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStatusStartupFailurePreservesStore$")
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"), helperEnv+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated startup-failure test failed: %v\n%s", err, output)
	}
}
