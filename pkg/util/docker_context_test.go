package util

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
)

func TestWaitDockerContainerRunning_ContextStates(t *testing.T) {
	old := inspectContainer
	t.Cleanup(func() { inspectContainer = old })
	t.Run("cancel before inspection", func(t *testing.T) {
		calls := 0
		inspectContainer = func(context.Context, string) (types.ContainerJSON, error) {
			calls++
			return types.ContainerJSON{}, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := WaitDockerContainerRunning(ctx, "sidecar"); !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("cancel after pending inspection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		inspectContainer = func(context.Context, string) (types.ContainerJSON, error) {
			calls++
			cancel()
			return types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{State: &types.ContainerState{Running: false}}}, nil
		}
		started := time.Now()
		if err := WaitDockerContainerRunning(ctx, "sidecar"); !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
		if time.Since(started) >= time.Second {
			t.Fatal("cancellation waited for the polling interval")
		}
	})
	t.Run("running", func(t *testing.T) {
		inspectContainer = func(context.Context, string) (types.ContainerJSON, error) {
			return types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{State: &types.ContainerState{Running: true}}}, nil
		}
		if err := WaitDockerContainerRunning(context.Background(), "sidecar"); err != nil {
			t.Fatal(err)
		}
	})
}
