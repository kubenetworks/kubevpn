package cmds

import (
	"context"
	"errors"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/run"
)

func TestRunProcessCleanupRunsRollbackListInOrder(t *testing.T) {
	options := &run.Options{}
	firstErr := errors.New("leave and disconnect failed")
	var events []string
	options.AddRollbackFunc(func() error {
		events = append(events, "leave-disconnect")
		return firstErr
	})
	options.AddRollbackFunc(func() error {
		events = append(events, "remove-containers")
		return nil
	})

	err := runWithProcessCleanup(context.Background(), options, func() error { return nil })
	if !errors.Is(err, firstErr) {
		t.Fatalf("run error=%v, want rollback error", err)
	}
	if len(events) != 2 || events[0] != "leave-disconnect" || events[1] != "remove-containers" {
		t.Fatalf("rollback order=%v", events)
	}
}

func TestRunProcessCleanupJoinsRunAndRollbackErrors(t *testing.T) {
	options := &run.Options{}
	runErr := errors.New("docker run failed")
	rollbackErr := errors.New("disconnect failed")
	options.AddRollbackFunc(func() error { return rollbackErr })

	err := runWithProcessCleanup(context.Background(), options, func() error { return runErr })
	if !errors.Is(err, runErr) || !errors.Is(err, rollbackErr) {
		t.Fatalf("run error=%v, want both run and rollback errors", err)
	}
}

func TestRunProcessCleanupPreservesInterruptResult(t *testing.T) {
	options := &run.Options{}
	ctx, cancel := context.WithCancel(context.Background())
	rollbackCalls := 0
	options.AddRollbackFunc(func() error {
		rollbackCalls++
		return errors.New("cleanup after interrupt failed")
	})

	err := runWithProcessCleanup(ctx, options, func() error {
		cancel()
		return nil
	})
	if err != nil {
		t.Fatalf("interrupt returned cleanup error instead of preserving exit 130 path: %v", err)
	}
	if rollbackCalls != 1 {
		t.Fatalf("rollback calls=%d, want 1", rollbackCalls)
	}
}
