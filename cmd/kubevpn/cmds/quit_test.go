package cmds

import (
	"context"
	"errors"
	"testing"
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
