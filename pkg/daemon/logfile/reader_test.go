package logfile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStreamReturnsAvailableLogWhenPeerMissing(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	if err := os.WriteFile(user, []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.log")
	var out strings.Builder
	err := Stream(context.Background(), Options{Lines: 10, UserPath: user, RootPath: missing}, func(s string) error {
		out.WriteString(s)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "[USER] first") || !strings.Contains(out.String(), "[USER] second") {
		t.Fatalf("available log missing from output=%q", out.String())
	}
	if !strings.Contains(out.String(), "warning:") || !strings.Contains(out.String(), missing) {
		t.Fatalf("missing-log warning with path absent from output=%q", out.String())
	}
	if strings.Contains(out.String(), "[ROOT]") {
		t.Fatalf("missing root log produced root entries: %q", out.String())
	}
}

func TestStreamJoinsUnreadableLogErrors(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "missing-user.log")
	root := filepath.Join(dir, "missing-root.log")
	var out strings.Builder
	err := Stream(context.Background(), Options{Lines: 10, UserPath: user, RootPath: root}, func(s string) error {
		out.WriteString(s)
		return nil
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error=%v, want joined not-exist errors", err)
	}
	if !strings.Contains(err.Error(), user) || !strings.Contains(err.Error(), root) {
		t.Fatalf("joined error does not identify both paths: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("both logs unreadable produced output=%q", out.String())
	}
}

func TestStreamUsesAbsoluteNegativeLineCountAndPrefixes(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	if err := os.WriteFile(user, []byte("user-old\nuser-recent\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("root-old\nroot-recent\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := Stream(context.Background(), Options{Lines: -1, UserPath: user, RootPath: root}, func(s string) error {
		out.WriteString(s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "old") {
		t.Fatalf("negative line count returned more than the last line: %q", out.String())
	}
	for _, want := range []string{"[USER] user-recent\n", "[ROOT] root-recent\n"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output=%q, want %q", out.String(), want)
		}
	}
}

func TestStreamFiltersConnectionAndTunLeniently(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	userLog := strings.Join([]string{
		"shared setup",
		"[connID=abc] user daemon has no tun tag",
		"[connID=other] wrong connection",
		"[connID=abcd] connection prefix is not a match",
		"[connID=abc tun=utun5] matching connection and tun",
		"[connID=abc tun=utun50] wrong tun",
	}, "\n") + "\n"
	if err := os.WriteFile(user, []byte(userLog), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("[connID=abc tun=utun5] root match\n[connID=other tun=utun5] root mismatch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	opts := Options{Lines: 10, ConnectionID: "abc", Tun: "utun5", UserPath: user, RootPath: root}
	if err := Stream(context.Background(), opts, func(s string) error {
		out.WriteString(s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"shared setup", "user daemon has no tun tag", "matching connection and tun", "root match"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output=%q, want matching or lenient line %q", out.String(), want)
		}
	}
	for _, unwanted := range []string{"wrong connection", "connection prefix", "wrong tun", "root mismatch"} {
		if strings.Contains(out.String(), unwanted) {
			t.Fatalf("output=%q, unexpectedly kept %q", out.String(), unwanted)
		}
	}
}

func TestStreamFollowStopsOnCancellation(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	if err := os.WriteFile(user, []byte("user-initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("root-initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	messages := make(chan string, 16)
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 1, UserPath: user, RootPath: root}, func(s string) error {
			messages <- s
			return nil
		})
	}()
	waitForLogMessages(t, messages, "[USER] user-initial\n", "[ROOT] root-initial\n")
	appendUntilLogMessage(t, messages, user, "user-followed\n", "[USER] user-followed\n")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow returned cancellation error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not stop after context cancellation")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("tail resources remained open: %v", err)
	}
}

func appendUntilLogMessage(t *testing.T, messages <-chan string, path, content, want string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		if err := appendFile(path, content); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-messages:
			if got == want {
				return
			}
		case <-time.After(50 * time.Millisecond):
		case <-deadline.C:
			t.Fatalf("timed out waiting for appended log message %q", want)
		}
	}
}

func waitForLogMessages(t *testing.T, messages <-chan string, wants ...string) {
	t.Helper()
	pending := make(map[string]struct{}, len(wants))
	for _, want := range wants {
		pending[want] = struct{}{}
	}
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for len(pending) > 0 {
		select {
		case got := <-messages:
			delete(pending, got)
		case <-timeout.C:
			t.Fatalf("timed out waiting for log messages %q", pending)
		}
	}
}

func waitForLogMessage(t *testing.T, messages <-chan string, want string) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case got := <-messages:
			if got == want {
				return
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for log message %q", want)
		}
	}
}
