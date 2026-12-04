package logfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hpcloud/tail"
)

func TestFinalReviewInitialSendCancellationRequiresCanceledContext(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error()+" sender error", func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.log")
			root := filepath.Join(dir, "root.log")
			writeLogFile(t, user, "line\n")
			writeLogFile(t, root, "")
			err := Stream(context.Background(), Options{Lines: 1, UserPath: user, RootPath: root}, func(string) error { return cause })
			if !errors.Is(err, cause) {
				t.Fatalf("Stream error = %v, want sender cause %v", err, cause)
			}
		})
		t.Run(cause.Error()+" actual context", func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.log")
			root := filepath.Join(dir, "root.log")
			writeLogFile(t, user, "line\n")
			writeLogFile(t, root, "")
			ctx, cancel := context.WithCancelCause(context.Background())
			cancel(cause)
			if err := Stream(ctx, Options{Lines: 1, UserPath: user, RootPath: root}, func(string) error { return nil }); err != nil {
				t.Fatalf("Stream with %v context returned %v", cause, err)
			}
		})
	}
}

func TestStreamFollowEmitsInitialPartialLinesInSourceOrder(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "user-first\nuser-partial")
	writeLogFile(t, root, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	messages := make(chan string, 16)
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 10, UserPath: user, RootPath: root}, func(message string) error {
			messages <- message
			return nil
		})
	}()
	for _, want := range []string{
		"[USER] user-first\n",
		"[USER] user-partial\n",
	} {
		select {
		case got := <-messages:
			if got != want {
				t.Fatalf("initial message=%q, want %q", got, want)
			}
		case err := <-done:
			t.Fatalf("Stream returned before initial snapshots completed: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for initial partial message %q", want)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow did not stop after cancellation")
	}
}

func TestStreamFollowInitialSnapshotsAreStrictlyUserThenRoot(t *testing.T) {
	for iteration := 0; iteration < 20; iteration++ {
		dir := t.TempDir()
		user := filepath.Join(dir, "user.log")
		root := filepath.Join(dir, "root.log")
		writeLogFile(t, user, "user-1\nuser-2\n")
		writeLogFile(t, root, "root-1\nroot-2\n")
		ctx, cancel := context.WithCancel(context.Background())
		messages := make(chan string, 16)
		done := make(chan error, 1)
		go func() {
			done <- Stream(ctx, Options{Follow: true, Lines: 10, UserPath: user, RootPath: root}, func(message string) error {
				messages <- message
				return nil
			})
		}()
		for _, want := range []string{"[USER] user-1\n", "[USER] user-2\n", "[ROOT] root-1\n", "[ROOT] root-2\n"} {
			select {
			case got := <-messages:
				if got != want {
					cancel()
					t.Fatalf("iteration %d initial message=%q, want %q", iteration, got, want)
				}
			case err := <-done:
				cancel()
				t.Fatalf("iteration %d Stream returned early: %v", iteration, err)
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatalf("iteration %d timed out waiting for %q", iteration, want)
			}
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("iteration %d follow returned error: %v", iteration, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("iteration %d follow did not stop", iteration)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStreamFollowShorterReplacementDoesNotSkipExistingContent(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "old-line-1\nold-line-2\nold-line-3\nold-line-4\n")
	writeLogFile(t, root, "")
	oldFollowTailFile := followTailFile
	followTailFile = func(ctx context.Context, source *logSource, lines int64) (*tail.Tail, error) {
		if source.path == user {
			if err := os.Rename(user, user+".old"); err != nil {
				return nil, err
			}
			if err := os.WriteFile(user, []byte("new-1\nnew-2\n"), 0600); err != nil {
				return nil, err
			}
		}
		return openTailFile(ctx, source, lines)
	}
	t.Cleanup(func() { followTailFile = oldFollowTailFile })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	messages := make(chan string, 16)
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 2, UserPath: user, RootPath: root}, func(message string) error {
			messages <- message
			return nil
		})
	}()
	for _, want := range []string{"[USER] old-line-3\n", "[USER] old-line-4\n", "[USER] new-1\n", "[USER] new-2\n"} {
		select {
		case got := <-messages:
			if got != want {
				t.Fatalf("replacement message=%q, want %q", got, want)
			}
		case err := <-done:
			t.Fatalf("Stream returned before replacement content: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for shorter replacement content %q", want)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow did not stop after replacement cancellation")
	}
}
