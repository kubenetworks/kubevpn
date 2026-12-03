package syncworkload

import (
	"context"
	"encoding/json"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/kubectl/pkg/cmd/util/podcmd"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// GeneratedPodLabels returns the complete label set applied to sync pods and
// used by readiness/IP-tracker selectors. Source controller labels are excluded.
func GeneratedPodLabels(originName, cloneName string) map[string]string {
	return map[string]string{
		config.ManageBy:   config.ConfigMapPodTrafficManager,
		"owner-ref":       cloneName,
		"origin-workload": originName,
	}
}

// syncPodSpec bundles the parameters needed by prepareSyncPodSpec to modify
// a pod template for syncthing-based file sync.
type syncPodSpec struct {
	spec   *v1.PodTemplateSpec
	u      *unstructured.Unstructured
	image  string
	path   []string
	labels map[string]string
}

// prepareSyncPodSpec modifies the pod template spec for the sync resource by adding
// annotations, labels, volumes, and containers needed for syncthing-based file sync.
func (d *Config) prepareSyncPodSpec(ctx context.Context, s syncPodSpec) error {
	spec := s.spec
	spec.SetLabels(s.labels)

	syncDataDirName := config.VolumeSyncthing
	spec.Spec.Volumes = append(spec.Spec.Volumes, v1.Volume{
		Name: syncDataDirName,
		VolumeSource: v1.VolumeSource{
			EmptyDir: &v1.EmptyDirVolumeSource{},
		},
	})

	containers := spec.Spec.Containers
	{
		container, err := podcmd.FindOrDefaultContainerByName(&v1.Pod{Spec: v1.PodSpec{Containers: containers}}, d.TargetContainer, false, plog.G(ctx).Logger.Out)
		if err != nil {
			return err
		}
		if d.TargetImage != "" {
			container.Image = d.TargetImage
		}
		if d.LocalDir != "" {
			container.Command = []string{"tail", "-f", "/dev/null"}
			container.Args = []string{}
			container.VolumeMounts = append(container.VolumeMounts, v1.VolumeMount{
				Name:      syncDataDirName,
				ReadOnly:  false,
				MountPath: d.RemoteDir,
			})
			container.LivenessProbe = nil
			container.ReadinessProbe = nil
			container.StartupProbe = nil
		}
	}
	if spec.Spec.SecurityContext == nil {
		spec.Spec.SecurityContext = &v1.PodSecurityContext{}
	}
	containerSync := genSyncthingContainer(d.RemoteDir, syncDataDirName, s.image)
	spec.Spec.Containers = append(containers, *containerSync)

	marshal, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	m := make(map[string]any)
	err = json.Unmarshal(marshal, &m)
	if err != nil {
		return err
	}
	if err = unstructured.SetNestedField(s.u.Object, m, s.path...); err != nil {
		return err
	}
	return nil
}
