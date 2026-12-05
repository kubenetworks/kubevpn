package lifecycle

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestProcessSessionCloseIsReverseJoinedAndIdempotent(t *testing.T) {
	session := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "process-a"})
	var events []string
	if err := session.AddCleanup(func(context.Context) error {
		events = append(events, "first")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	closeErr := errors.New("close failed")
	if err := session.AddCleanup(func(context.Context) error {
		events = append(events, "second")
		return closeErr
	}); err != nil {
		t.Fatal(err)
	}

	err := session.Close(context.Background())
	if !errors.Is(err, closeErr) || strings.Join(events, ",") != "second,first" {
		t.Fatalf("events=%v err=%v", events, err)
	}
	if err = session.Close(context.Background()); err != nil {
		t.Fatalf("second close=%v", err)
	}
	if len(events) != 2 {
		t.Fatalf("cleanup repeated: %v", events)
	}
}

func TestProcessSessionCloseJoinsEveryCleanupError(t *testing.T) {
	session := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "process-errors"})
	firstErr := errors.New("first failed")
	secondErr := errors.New("second failed")
	if err := session.AddCleanup(func(context.Context) error { return firstErr }); err != nil {
		t.Fatal(err)
	}
	if err := session.AddCleanup(func(context.Context) error { return secondErr }); err != nil {
		t.Fatal(err)
	}

	err := session.Close(context.Background())
	if !errors.Is(err, firstErr) || !errors.Is(err, secondErr) {
		t.Fatalf("close error %v does not join both cleanup errors", err)
	}
}

func TestProcessSessionAddCleanupAfterCloseRunsImmediately(t *testing.T) {
	session := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "process-late"})
	closeCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := session.Close(closeCtx); err != nil {
		t.Fatal(err)
	}

	cleanupErr := errors.New("late cleanup failed")
	calls := 0
	err := session.AddCleanup(func(ctx context.Context) error {
		calls++
		if ctx == nil || ctx.Err() != nil {
			t.Fatalf("late cleanup received canceled context: %v", ctx)
		}
		return cleanupErr
	})
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("AddCleanup error=%v, want %v", err, cleanupErr)
	}
	if calls != 1 {
		t.Fatalf("late cleanup calls=%d, want 1", calls)
	}
}

func TestProcessCancellationClosesPipe(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	session := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "pipe"})
	if err := session.AddCleanup(func(context.Context) error { return left.Close() }); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = left.Read(make([]byte, 1))
		close(done)
	}()
	if err := session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pipe remained blocked")
	}
}
