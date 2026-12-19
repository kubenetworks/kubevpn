package cmds

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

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
	oldStart, oldWait, oldClient, oldSnapshot := statusStartupDaemon, statusWaitForRecovery, readOnlyDaemonClient, readOnlySnapshot
	t.Cleanup(func() {
		statusStartupDaemon, statusWaitForRecovery = oldStart, oldWait
		readOnlyDaemonClient, readOnlySnapshot = oldClient, oldSnapshot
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
	readOnlyDaemonClient = func(bool) (rpc.DaemonClient, error) {
		calls = append(calls, "query")
		return client, nil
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
