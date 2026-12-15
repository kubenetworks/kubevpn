package manager

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestCreateOutboundPod_ReuseReconcilesManagerDebugIntent(t *testing.T) {
	for _, direction := range []struct {
		name          string
		existingDebug bool
		requestDebug  bool
		wantArgs      []string
	}{
		{name: "server to debug", existingDebug: false, requestDebug: true, wantArgs: []string{"server", "--debug"}},
		{name: "debug to server", existingDebug: true, requestDebug: false, wantArgs: []string{"server"}},
	} {
		for _, path := range []struct {
			name                string
			emptyInitialPodList bool
		}{
			{name: "running pod fast path"},
			{name: "post-wait deployment fast path", emptyInitialPodList: true},
		} {
			t.Run(direction.name+"/"+path.name, func(t *testing.T) {
				const namespace = "reuse-ns"
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				deploy := genDeploySpec(namespace, "registry.example/manager:keep", "pull-secret", direction.existingDebug)
				deploy.Labels = map[string]string{"custom": "preserve"}
				deploy.Spec.Template.Annotations["custom"] = "preserve"
				deploy.Spec.Template.Spec.Containers[0].Env = []v1.EnvVar{{Name: "PRESERVE", Value: "this"}}
				deploy.Spec.Template.Spec.Containers = append(deploy.Spec.Template.Spec.Containers, v1.Container{Name: "metrics", Image: "registry.example/metrics:keep"})
				before := deploy.DeepCopy()

				readyPod := v1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      config.ConfigMapPodTrafficManager + "-ready",
						Namespace: namespace,
						Labels:    map[string]string{"app": config.ConfigMapPodTrafficManager},
					},
					Status: v1.PodStatus{
						Phase:      v1.PodRunning,
						Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
						ContainerStatuses: []v1.ContainerStatus{
							{Name: config.ContainerTrafficManager, Ready: true},
							{Name: "metrics", Ready: true},
						},
					},
				}
				clientset := fake.NewSimpleClientset(deploy, &readyPod)
				var deploymentUpdates atomic.Int32
				var readinessLists atomic.Int32
				var podLists atomic.Int32
				clientset.PrependReactor("update", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
					deploymentUpdates.Add(1)
					return false, nil, nil
				})
				clientset.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					call := podLists.Add(1)
					if deploymentUpdates.Load() != 0 {
						readinessLists.Add(1)
					}
					if path.emptyInitialPodList && call <= 2 {
						return true, &v1.PodList{}, nil
					}
					return true, &v1.PodList{Items: []v1.Pod{readyPod}}, nil
				})

				created, err := createOutboundPod(ctx, clientset, namespace, "ignored-on-reuse", "ignored-on-reuse", direction.requestDebug)
				if err != nil {
					t.Fatalf("createOutboundPod returned error: %v", err)
				}
				if created {
					t.Fatal("existing manager must be reused, not recreated")
				}

				after, err := clientset.AppsV1().Deployments(namespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				want := before.DeepCopy()
				for i := range want.Spec.Template.Spec.Containers {
					if want.Spec.Template.Spec.Containers[i].Name == config.ContainerTrafficManager {
						want.Spec.Template.Spec.Containers[i].Args = direction.wantArgs
					}
				}
				if diff := cmp.Diff(want, after); diff != "" {
					t.Fatalf("reuse changed fields other than manager args (-want +got):\n%s", diff)
				}
				if got := deploymentUpdates.Load(); got != 1 {
					t.Fatalf("deployment updates = %d, want exactly one args-only update", got)
				}
				if got := readinessLists.Load(); got == 0 {
					t.Fatal("args update returned without exercising the pod readiness wait")
				}
			})
		}
	}
}
