package util

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

// WithPodGetContext adapts a PodsGetter so kubectl exec's prefetched Pod lookup
// uses the operation context instead of its internal context.TODO().
func WithPodGetContext(ctx context.Context, getter coreclient.PodsGetter) coreclient.PodsGetter {
	return contextPodsGetter{PodsGetter: getter, ctx: ctx}
}

type contextPodsGetter struct {
	coreclient.PodsGetter
	ctx context.Context
}

func (g contextPodsGetter) Pods(namespace string) coreclient.PodInterface {
	return contextPodInterface{PodInterface: g.PodsGetter.Pods(namespace), ctx: g.ctx}
}

type contextPodInterface struct {
	coreclient.PodInterface
	ctx context.Context
}

func (p contextPodInterface) Get(_ context.Context, name string, opts metav1.GetOptions) (*corev1.Pod, error) {
	return p.PodInterface.Get(p.ctx, name, opts)
}
