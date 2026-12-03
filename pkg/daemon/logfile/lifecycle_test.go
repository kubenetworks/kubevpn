package logfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hpcloud/tail"

	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

func TestStreamFollowSendFailureDrainsBusyTail(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "")
	writeLogFile(t, root, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sendErr := errors.New("log output closed")
	done := make(chan error, 1)
	var once sync.Once
	go func() {
		done <- Stream(ctx, Options{Follow: true, UserPath: user, RootPath: root}, func(string) error {
			once.Do(func() { time.Sleep(100 * time.Millisecond) })
			return sendErr
		})
	}()
	time.Sleep(100 * time.Millisecond)
	appendLogFile(t, user, strings.Repeat("pending-user-line\n", 10000))
	select {
	case err := <-done:
		if !errors.Is(err, sendErr) {
			t.Fatalf("error=%v, want send failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("send failure deadlocked while a tail had pending lines")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("tail resources remained open: %v", err)
	}
}

func TestStreamFollowCancellationDrainsBusyTail(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "")
	writeLogFile(t, root, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var once sync.Once
	go func() {
		done <- Stream(ctx, Options{Follow: true, UserPath: user, RootPath: root}, func(string) error {
			once.Do(func() {
				cancel()
				time.Sleep(100 * time.Millisecond)
			})
			return nil
		})
	}()
	time.Sleep(100 * time.Millisecond)
	appendLogFile(t, user, strings.Repeat("pending-user-line\n", 10000))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancellation returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation deadlocked while a tail had pending lines")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("tail resources remained open: %v", err)
	}
}

func TestStreamFollowDoesNotReplayLinesAppendedDuringRecentReads(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "initial-1\ninitial-2\n")
	writeLogFile(t, root, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	appendedSeen := make(chan struct{})
	var appendOnce, seenOnce sync.Once
	var messages []string
	var appendErr error
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 10, UserPath: user, RootPath: root}, func(message string) error {
			messages = append(messages, message)
			appendOnce.Do(func() { appendErr = appendFile(user, "appended-during-read\n") })
			if appendErr != nil {
				return appendErr
			}
			if message == "[USER] appended-during-read\n" {
				seenOnce.Do(func() { close(appendedSeen) })
			}
			return nil
		})
	}()
	select {
	case <-appendedSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for appended line")
	}
	// A stale follow offset replays the append after the non-follow reader returns.
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow did not stop after cancellation")
	}
	appended := 0
	for _, message := range messages {
		if message == "[USER] appended-during-read\n" {
			appended++
		}
	}
	t.Logf("messages=%q", messages)
	if appended != 1 {
		t.Fatalf("appended line emitted %d times, want exactly once; messages=%q", appended, messages)
	}
}

func TestStreamMinInt32LinesUsesPositiveInt64Magnitude(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "first\nsecond\nthird\n")
	writeLogFile(t, root, "")
	var out strings.Builder
	if err := Stream(context.Background(), Options{Lines: -1 << 31, UserPath: user, RootPath: root}, func(message string) error {
		out.WriteString(message)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "second", "third"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("MinInt32 lines output=%q, missing %q", out.String(), want)
		}
	}
}

func TestStreamFollowDegradesWhenFileDeletedBeforeTailOpen(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "user-survives\n")
	writeLogFile(t, root, "root-before-race\n")
	oldTailFile := tailFile
	tailFile = func(path string, config tail.Config) (*tail.Tail, error) {
		if path == root {
			if err := os.Remove(root); err != nil {
				return nil, err
			}
		}
		return tail.TailFile(path, config)
	}
	t.Cleanup(func() { tailFile = oldTailFile })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	messages := make(chan string, 16)
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 1, UserPath: user, RootPath: root}, func(message string) error {
			messages <- message
			return nil
		})
	}()
	for _, want := range []string{"[USER] user-survives\n", "[ROOT] root-before-race\n"} {
		waitForLogMessage(t, messages, want)
	}
	waitForLogMessageContaining(t, messages, "warning: ")
	appendUntilLogMessage(t, messages, user, "user-after-open-race\n", "[USER] user-after-open-race\n")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("available source returned open-race error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("available source did not stop after cancellation")
	}
}

func TestStreamJoinsActualTailOpenErrors(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "user\n")
	writeLogFile(t, root, "root\n")
	userErr := errors.New("user tail open failed")
	rootErr := errors.New("root tail open failed")
	oldTailFile := tailFile
	tailFile = func(path string, config tail.Config) (*tail.Tail, error) {
		if path == user {
			return nil, userErr
		}
		return nil, rootErr
	}
	t.Cleanup(func() { tailFile = oldTailFile })
	var out strings.Builder
	err := Stream(context.Background(), Options{Follow: true, Lines: 1, UserPath: user, RootPath: root}, func(message string) error {
		out.WriteString(message)
		return nil
	})
	if !errors.Is(err, userErr) || !errors.Is(err, rootErr) {
		t.Fatalf("error=%v, want both actual open errors", err)
	}
	if got, want := out.String(), "[USER] user\n[ROOT] root\n"; got != want {
		t.Fatalf("initial snapshots before open failure=%q, want %q", got, want)
	}
}

func TestStreamFollowContinuesPeerAfterSourceTerminalError(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "user-initial\n")
	writeLogFile(t, root, "root-initial\n")
	rootErr := errors.New("root tail terminal failure")
	rootOpened := make(chan struct{})
	var rootTail *tail.Tail
	oldTailFile := tailFile
	tailFile = func(path string, config tail.Config) (*tail.Tail, error) {
		tailed, err := tail.TailFile(path, config)
		if path == root && config.Follow {
			rootTail = tailed
			close(rootOpened)
		}
		return tailed, err
	}
	t.Cleanup(func() { tailFile = oldTailFile })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	messages := make(chan string, 16)
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 1, UserPath: user, RootPath: root}, func(message string) error {
			messages <- message
			return nil
		})
	}()
	for _, want := range []string{"[USER] user-initial\n", "[ROOT] root-initial\n"} {
		waitForLogMessage(t, messages, want)
	}
	select {
	case <-rootOpened:
	case <-time.After(3 * time.Second):
		t.Fatal("follow root source was not opened")
	}
	rootTail.Kill(rootErr)
	<-rootTail.Dead()
	appendUntilLogMessage(t, messages, user, "user-after-root-close\n", "[USER] user-after-root-close\n")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, rootErr) {
			t.Fatalf("error=%v, want root terminal error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stream did not finish after peer cancellation")
	}
}

func TestStreamFollowJoinsTerminalErrors(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "")
	writeLogFile(t, root, "")
	userErr := errors.New("user terminal failure")
	rootErr := errors.New("root terminal failure")
	opened := make(chan struct{})
	var openMu sync.Mutex
	tails := make(map[string]*tail.Tail)
	oldTailFile := tailFile
	tailFile = func(path string, config tail.Config) (*tail.Tail, error) {
		tailed, err := tail.TailFile(path, config)
		if config.Follow {
			openMu.Lock()
			tails[path] = tailed
			if len(tails) == 2 {
				close(opened)
			}
			openMu.Unlock()
		}
		return tailed, err
	}
	t.Cleanup(func() { tailFile = oldTailFile })
	done := make(chan error, 1)
	go func() {
		done <- Stream(context.Background(), Options{Follow: true, UserPath: user, RootPath: root}, func(string) error { return nil })
	}()
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Fatal("follow sources were not opened")
	}
	openMu.Lock()
	tails[user].Kill(userErr)
	tails[root].Kill(rootErr)
	openMu.Unlock()
	select {
	case err := <-done:
		if !errors.Is(err, userErr) || !errors.Is(err, rootErr) {
			t.Fatalf("error=%v, want both terminal errors", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stream did not finish after both sources closed")
	}
}

func TestStreamFollowRotationUsesSingleContinuousTail(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.log")
	root := filepath.Join(dir, "root.log")
	writeLogFile(t, user, "before-rotation\n")
	writeLogFile(t, root, "")
	followOpened := make(chan struct{})
	userOpens := 0
	oldTailFile := tailFile
	tailFile = func(path string, config tail.Config) (*tail.Tail, error) {
		if path == user {
			userOpens++
		}
		tailed, err := tail.TailFile(path, config)
		if path == user && config.Follow {
			close(followOpened)
		}
		return tailed, err
	}
	t.Cleanup(func() { tailFile = oldTailFile })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	messages := make(chan string, 16)
	var sent []string
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, Options{Follow: true, Lines: 1, UserPath: user, RootPath: root}, func(message string) error {
			sent = append(sent, message)
			messages <- message
			return nil
		})
	}()
	waitForLogMessage(t, messages, "[USER] before-rotation\n")
	select {
	case <-followOpened:
	case <-time.After(3 * time.Second):
		t.Fatal("continuous follow source was not opened")
	}
	appendUntilLogMessage(t, messages, user, "tail-ready\n", "[USER] tail-ready\n")
	// Let the tail producer finish its post-append read and arm rotation notifications.
	time.Sleep(100 * time.Millisecond)
	if err := os.Rename(user, user+".old"); err != nil {
		t.Fatal(err)
	}
	writeLogFile(t, user, "after-rotation\n")
	waitForLogMessage(t, messages, "[USER] after-rotation\n")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("rotation follow returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rotation follow did not stop")
	}
	if userOpens != 1 {
		t.Fatalf("user source opened %d times, want one continuous tail", userOpens)
	}
	for _, message := range []string{"[USER] before-rotation\n", "[USER] after-rotation\n"} {
		count := 0
		for _, got := range sent {
			if got == message {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("rotation message %q emitted %d times; messages=%q", message, count, sent)
		}
	}
}

func TestSeekToLastLineHonorsContextBetweenChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.log")
	writeLogFile(t, path, strings.Repeat("0123456789\n", 1000))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, _, err = seekToLastLine(ctx, file, 10)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want context cancellation", err)
	}
}

func TestConnectionFieldKeyIsSharedWithLogPackage(t *testing.T) {
	if plog.FieldConnID != "connID" {
		t.Fatalf("shared connection field=%q, want connID", plog.FieldConnID)
	}
}

func waitForLogMessageContaining(t *testing.T, messages <-chan string, want string) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case got := <-messages:
			if strings.Contains(got, want) {
				return
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for log message containing %q", want)
		}
	}
}

func writeLogFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func appendLogFile(t *testing.T, path, content string) {
	t.Helper()
	if err := appendFile(path, content); err != nil {
		t.Fatal(err)
	}
}

func appendFile(path, content string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = file.WriteString(content); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
