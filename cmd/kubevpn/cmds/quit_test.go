package cmds

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestQuitDaemonsAttemptsBothAndJoinsErrors(t *testing.T) {
	userErr := errors.New("user daemon failed")
	sudoErr := errors.New("sudo daemon failed")
	var calls []bool
	err := quitDaemons(context.Background(), func(_ context.Context, isSudo bool) error {
		calls = append(calls, isSudo)
		if isSudo {
			return sudoErr
		}
		return userErr
	})
	if len(calls) != 2 || calls[0] || !calls[1] {
		t.Fatalf("unexpected quit order: %v", calls)
	}
	if !errors.Is(err, userErr) || !errors.Is(err, sudoErr) {
		t.Fatalf("joined error = %v", err)
	}
}

func TestNormalizeQuitErrorDaemonUnavailableIsSuccess(t *testing.T) {
	for _, message := range []string{
		"error reading from server: EOF",
		`connection error: desc = "transport: Error while dialing: dial unix /tmp/user_daemon.sock: connect: connection refused"`,
	} {
		err := status.Error(codes.Unavailable, message)
		if normalized := normalizeQuitError(err); normalized != nil {
			t.Errorf("daemon shutdown %q returned %v", message, normalized)
		}
	}
}

func TestNormalizeQuitErrorPreservesFailures(t *testing.T) {
	sentinel := errors.New("cleanup failed")
	if err := normalizeQuitError(sentinel); !errors.Is(err, sentinel) {
		t.Fatalf("cleanup error = %v", err)
	}
}

func TestNormalizeQuitErrorDoesNotEraseCleanupFailureWithUnavailable(t *testing.T) {
	cleanupErr := errors.New("connection cleanup failed")
	unavailable := status.Error(codes.Unavailable, "daemon exited before closing stream")
	err := normalizeQuitError(errors.Join(cleanupErr, unavailable))
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("normalized error = %v, want cleanup failure", err)
	}
}
