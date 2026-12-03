package util

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	genericiooptions "k8s.io/cli-runtime/pkg/genericiooptions"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/kubectl/pkg/cmd/exec"
)

type blockingPodsGetter struct{ started chan struct{} }

func (g *blockingPodsGetter) Pods(string) coreclient.PodInterface {
	return &blockingPodInterface{started: g.started}
}

type blockingPodInterface struct {
	coreclient.PodInterface
	started chan struct{}
}

func (p *blockingPodInterface) Get(ctx context.Context, _ string, _ metav1.GetOptions) (*corev1.Pod, error) {
	close(p.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestExecOptionsRunPodGetUsesOperationContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	getter := &blockingPodsGetter{started: make(chan struct{})}
	options := exec.ExecOptions{
		StreamOptions: exec.StreamOptions{
			Namespace: "default",
			PodName:   "p",
			IOStreams: genericiooptions.IOStreams{Out: io.Discard, ErrOut: io.Discard},
		},
		PodClient: WithPodGetContext(ctx, getter),
		Config:    &rest.Config{},
	}
	done := make(chan error, 1)
	go func() { done <- options.Run() }()
	<-getter.started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pod GET did not observe operation cancellation")
	}
}
