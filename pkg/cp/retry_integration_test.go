package cp

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

type scriptedCopyExecutor struct {
	calls    int
	archives [][]byte
	errs     []error
	called   chan struct{}
}

func (e *scriptedCopyExecutor) Execute(_ *url.URL, _ *restclient.Config, _ io.Reader, stdout, _ io.Writer, _ bool, _ remotecommand.TerminalSizeQueue) error {
	i := e.calls
	e.calls++
	if e.called != nil {
		e.called <- struct{}{}
	}
	if i < len(e.archives) {
		if _, err := stdout.Write(e.archives[i]); err != nil {
			return err
		}
	}
	if i < len(e.errs) {
		return e.errs[i]
	}
	return nil
}

func makeCopyArchive(t *testing.T, content string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: "src/file.txt", Mode: 0o600, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newCopyPipeline(executor *scriptedCopyExecutor, maxTries int) (*CopyOptions, fileSpec) {
	o := &CopyOptions{
		Container: "c",
		Clientset: fake.NewSimpleClientset(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}),
		ClientConfig: &restclient.Config{
			Host: "https://127.0.0.1", APIPath: "/api",
			ContentConfig: restclient.ContentConfig{
				GroupVersion:         &schema.GroupVersion{Version: "v1"},
				NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
			},
		},
		MaxTries: maxTries,
		executor: executor,
	}
	o.ErrOut = io.Discard
	src := fileSpec{PodName: "p", PodNamespace: "default", File: newRemotePath("/src")}
	return o, src
}

func TestCopyPipeline_TransientFailureRestartsCompleteArchive(t *testing.T) {
	full := makeCopyArchive(t, "complete")
	executor := &scriptedCopyExecutor{
		archives: [][]byte{full[:len(full)/2], full},
		errs:     []error{fmt.Errorf("remote stream: %w", io.EOF), nil},
	}
	o, src := newCopyPipeline(executor, 1)
	dest := newLocalPath(t.TempDir())
	if err := o.retryCopyFromPod(context.Background(), src, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest.String(), "file.txt"))
	if err != nil || string(got) != "complete" {
		t.Fatalf("copied content=%q err=%v", got, err)
	}
	if executor.calls != 2 {
		t.Fatalf("executions=%d, want 2", executor.calls)
	}
}

func TestCopyPipeline_NormalEOFDoesNotRetry(t *testing.T) {
	executor := &scriptedCopyExecutor{archives: [][]byte{makeCopyArchive(t, "ok")}}
	o, src := newCopyPipeline(executor, 10)
	if err := o.retryCopyFromPod(context.Background(), src, newLocalPath(t.TempDir())); err != nil {
		t.Fatal(err)
	}
	if executor.calls != 1 {
		t.Fatalf("normal EOF caused %d executions", executor.calls)
	}
}

func TestCopyPipeline_PermanentErrorDoesNotRetry(t *testing.T) {
	permanent := errors.New("command terminated with exit code 1")
	executor := &scriptedCopyExecutor{errs: []error{permanent}}
	o, src := newCopyPipeline(executor, 10)
	if err := o.retryCopyFromPod(context.Background(), src, newLocalPath(t.TempDir())); err == nil || executor.calls != 1 {
		t.Fatalf("permanent error retried: calls=%d err=%v", executor.calls, err)
	}
}

func TestCopyPipeline_CancelRetryDelay(t *testing.T) {
	executor := &scriptedCopyExecutor{
		errs:   []error{fmt.Errorf("remote stream: %w", io.EOF)},
		called: make(chan struct{}, 1),
	}
	o, src := newCopyPipeline(executor, -1)
	old := copyRetryBackoff
	copyRetryBackoff.Duration = time.Hour
	copyRetryBackoff.Factor = 1
	t.Cleanup(func() { copyRetryBackoff = old })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- o.retryCopyFromPod(ctx, src, newLocalPath(t.TempDir())) }()
	<-executor.called
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("copy remained in retry delay after cancellation")
	}
}
