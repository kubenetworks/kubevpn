package resourceadapter

import (
	"context"
	"errors"
	"strings"

	"k8s.io/client-go/kubernetes"

	"github.com/wencaiwulue/kubevpn/v2/pkg/cluster/manager"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// TrafficManagerAdapter deletes the shared cluster resources for one manager
// namespace. Creation remains with the existing connection setup flow.
type TrafficManagerAdapter struct {
	Clientset kubernetes.Interface
}

func (TrafficManagerAdapter) Ensure(context.Context, *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return lifecycle.Observation{}, errors.New("traffic manager creation requires connection setup")
}

func (a TrafficManagerAdapter) Delete(ctx context.Context, record *lifecycle.ResourceRecord) error {
	if a.Clientset == nil {
		return errors.New("traffic manager kubernetes client is required")
	}
	namespace := record.ObjectRef.Namespace
	if namespace == "" {
		namespace, _, _ = strings.Cut(record.Key.ID, "/")
	}
	if namespace == "" {
		return errors.New("traffic manager namespace is required")
	}
	return manager.CleanupTrafficManagerResources(ctx, a.Clientset, namespace)
}

func (TrafficManagerAdapter) Observe(_ context.Context, record *lifecycle.ResourceRecord) (lifecycle.Observation, error) {
	return storedObservation(record), nil
}

var _ lifecycle.Adapter = TrafficManagerAdapter{}
