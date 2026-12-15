package manager

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestGrpcProbes(t *testing.T) {
	liveness, readiness, startup := grpcProbes(9002)
	for name, probe := range map[string]*v1.Probe{"liveness": liveness, "readiness": readiness, "startup": startup} {
		if probe == nil || probe.GRPC == nil {
			t.Fatalf("%s: expected gRPC handler", name)
		}
		if probe.GRPC.Port != 9002 || probe.TCPSocket != nil {
			t.Errorf("%s: expected gRPC port 9002 only, got %+v", name, probe)
		}
	}
	if liveness.InitialDelaySeconds != 5 || liveness.PeriodSeconds != 15 || liveness.FailureThreshold != 3 {
		t.Errorf("liveness timing: delay=%d period=%d failures=%d", liveness.InitialDelaySeconds, liveness.PeriodSeconds, liveness.FailureThreshold)
	}
	if readiness.InitialDelaySeconds != 3 || readiness.PeriodSeconds != 10 || readiness.FailureThreshold != 3 {
		t.Errorf("readiness timing: delay=%d period=%d failures=%d", readiness.InitialDelaySeconds, readiness.PeriodSeconds, readiness.FailureThreshold)
	}
	if startup.InitialDelaySeconds != 1 || startup.PeriodSeconds != 2 || startup.FailureThreshold != 15 {
		t.Errorf("startup timing: delay=%d period=%d failures=%d", startup.InitialDelaySeconds, startup.PeriodSeconds, startup.FailureThreshold)
	}
}

func TestGenDeploySpec_ManagerDebugArgs(t *testing.T) {
	originalDebug := config.Debug
	t.Cleanup(func() { config.Debug = originalDebug })

	tests := []struct {
		name  string
		debug bool
		want  []string
	}{
		{name: "default non-debug", debug: false, want: []string{"server"}},
		{name: "explicit debug", debug: true, want: []string{"server", "--debug"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.Debug = tt.debug
			deploy := genDeploySpec("ns", "img:latest", "")
			containers := deploy.Spec.Template.Spec.Containers
			if len(containers) != 1 {
				t.Fatalf("expected one manager container, got %d", len(containers))
			}
			manager := containers[0]
			if manager.Name != config.ContainerTrafficManager {
				t.Fatalf("expected manager container, got %q", manager.Name)
			}
			if !slices.Equal(manager.Args, tt.want) {
				t.Errorf("manager args = %v, want %v", manager.Args, tt.want)
			}
		})
	}
}

func TestGenDeploySpec_ImagePullSecret(t *testing.T) {
	deploy := genDeploySpec("ns", "img:latest", "my-secret")
	secrets := deploy.Spec.Template.Spec.ImagePullSecrets
	if len(secrets) != 1 || secrets[0].Name != "my-secret" {
		t.Errorf("expected imagePullSecret 'my-secret', got %v", secrets)
	}
}

func TestGenDeploySpec_RecreateStrategy(t *testing.T) {
	deploy := genDeploySpec("ns", "img:latest", "")
	if deploy.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("expected Recreate strategy, got %q", deploy.Spec.Strategy.Type)
	}
}

func TestGenDeploySpec_NoImagePullSecret(t *testing.T) {
	deploy := genDeploySpec("ns", "img:latest", "")
	if len(deploy.Spec.Template.Spec.ImagePullSecrets) != 0 {
		t.Errorf("expected no imagePullSecrets, got %v", deploy.Spec.Template.Spec.ImagePullSecrets)
	}
}

func TestGenDeploySpec_ProbesSet(t *testing.T) {
	deploy := genDeploySpec("ns", "img:latest", "")
	containers := deploy.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("expected one manager container, got %d", len(containers))
	}
	manager := containers[0]
	for name, probe := range map[string]*v1.Probe{"liveness": manager.LivenessProbe, "readiness": manager.ReadinessProbe, "startup": manager.StartupProbe} {
		if probe == nil || probe.GRPC == nil || probe.GRPC.Port != 9002 || probe.TCPSocket != nil {
			t.Errorf("%s probe must use aggregate gRPC 9002: %+v", name, probe)
		}
	}
}
