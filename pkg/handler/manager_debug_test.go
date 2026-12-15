package handler

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestCreateOutboundPod_ManagerDebugIntent(t *testing.T) {
	for _, tt := range []struct {
		name  string
		debug bool
		want  []string
	}{
		{name: "default non-debug", debug: false, want: []string{"server"}},
		{name: "explicit debug", debug: true, want: []string{"server", "--debug"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			const namespace = "test-ns"
			clientset := fake.NewSimpleClientset(&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
			var podListCalls atomic.Int32
			clientset.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if podListCalls.Add(1) == 1 {
					return true, &v1.PodList{}, nil
				}
				return true, &v1.PodList{Items: []v1.Pod{{
					ObjectMeta: metav1.ObjectMeta{
						Name: config.ConfigMapPodTrafficManager + "-ready", Namespace: namespace,
						Labels: map[string]string{"app": config.ConfigMapPodTrafficManager},
					},
					Status: v1.PodStatus{
						Phase:             v1.PodRunning,
						Conditions:        []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
						ContainerStatuses: []v1.ContainerStatus{{Name: config.ContainerTrafficManager, Ready: true}},
					},
				}}}, nil
			})
			connect := &ConnectOptions{
				SessionBase:       SessionBase{K8sClient: K8sClient{clientset: clientset}},
				ManagerNamespace:  namespace,
				WorkloadNamespace: namespace,
				Image:             "test-image",
				ManagerDebug:      tt.debug,
			}
			if err := connect.CreateOutboundPod(ctx); err != nil {
				t.Fatal(err)
			}
			deploy, err := clientset.AppsV1().Deployments(namespace).Get(ctx, config.ConfigMapPodTrafficManager, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			containers := deploy.Spec.Template.Spec.Containers
			if len(containers) != 1 || !slices.Equal(containers[0].Args, tt.want) {
				t.Fatalf("manager containers = %+v, want args %v", containers, tt.want)
			}
		})
	}
}
