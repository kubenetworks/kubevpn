package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"k8s.io/client-go/kubernetes"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/resourceadapter"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

// Uninstall handles the Uninstall RPC, removing the target connection graph and
// the shared KubeVPN server-side resources from the specified namespace.
func (svr *Server) Uninstall(resp rpc.Daemon_UninstallServer) (err error) {
	req, err := resp.Recv()
	if err != nil {
		return err
	}
	_, ctx := svr.initStreamLogger(resp, req.Level, func(msg string) error {
		return resp.Send(&rpc.UninstallResponse{Message: msg})
	})
	kubeconfigBytes, err := resolveKubeconfigBytes(ctx, req.SshJump, req.KubeconfigBytes, false)
	if err != nil {
		return err
	}
	factory := util.InitFactoryByBytes(kubeconfigBytes, req.Namespace)
	clientset, err := factory.KubernetesClientSet()
	if err != nil {
		return err
	}
	return svr.uninstall(ctx, "", clientset, req.Namespace)
}

// uninstall attempts both teardown stages even when the first one fails. The
// optional clientset is request-scoped in production; lifecycle integration
// tests pass nil to use their fully wired adapter registry.
func (svr *Server) uninstall(ctx context.Context, connectionID string, clientset kubernetes.Interface, namespace string) error {
	plog.StepStart(ctx, "Uninstalling traffic manager")
	resources, resourceErr := svr.lifecycleResources()
	var errs []error
	if resourceErr != nil {
		errs = append(errs, resourceErr)
	} else {
		if clientset != nil {
			adapters := svr.lifecycleAdapters()
			adapters[lifecycle.KindTrafficManager] = resourceadapter.TrafficManagerAdapter{Clientset: clientset}
			resources = lifecycle.NewManager(svr.resourceStore, adapters)
		}
		if connectionID == "" {
			connectionID = svr.connectionIDForManagerNamespace(resources.Snapshot(), namespace)
		}
		if connectionID != "" {
			key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: connectionID}
			record := resources.Snapshot().Resources[key]
			var deleteErr error
			switch {
			case record != nil && record.Phase != lifecycle.PhaseRemoved:
				deleteErr = resources.Delete(ctx, key)
			default:
				connection, _ := svr.registry.find(connectionID)
				deleteErr = cleanupConnection(ctx, connection)
			}
			if deleteErr != nil {
				errs = append(errs, fmt.Errorf("delete connection %s: %w", connectionID, deleteErr))
			} else {
				svr.finishConnectionGraphRemoval(connectionID)
				if selectErr := svr.selectCurrentAfterDelete(connectionID); selectErr != nil {
					errs = append(errs, selectErr)
				}
			}
		}
	}

	managerKey := lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: namespace + "/" + config.ConfigMapPodTrafficManager}
	var managerRecord *lifecycle.ResourceRecord
	if resources != nil {
		managerRecord = resources.Snapshot().Resources[managerKey]
	}
	var managerErr error
	if managerRecord != nil && managerRecord.Phase != lifecycle.PhaseRemoved {
		managerErr = resources.Delete(ctx, managerKey)
	} else {
		// An uninstall must still delete resources created outside the current Store
		// or left over from an older installation.
		managerErr = (resourceadapter.TrafficManagerAdapter{Clientset: clientset}).Delete(ctx, &lifecycle.ResourceRecord{
			Key: managerKey, ObjectRef: lifecycle.ObjectRef{Namespace: namespace, Name: config.ConfigMapPodTrafficManager},
		})
	}
	if managerErr != nil {
		if clientset != nil && managerRecord != nil && managerRecord.Phase != lifecycle.PhaseRemoved {
			// A Store transition failure must not prevent the independent cluster
			// deletion. Retrying the idempotent adapter also preserves both causes.
			managerErr = errors.Join(managerErr, (resourceadapter.TrafficManagerAdapter{Clientset: clientset}).Delete(ctx, managerRecord))
		}
		errs = append(errs, fmt.Errorf("delete traffic manager %s: %w", managerKey.String(), managerErr))
	}
	if clientset != nil {
		_ = cleanupLocalContainer(ctx)
	}
	if joined := errors.Join(errs...); joined != nil {
		return errors.Join(config.ErrCleanupFailed, joined)
	}
	plog.StepDone(ctx, "Uninstalled traffic manager from namespace %q", namespace)
	return nil
}

func (svr *Server) connectionIDForManagerNamespace(snapshot lifecycle.State, namespace string) string {
	connections, _ := svr.registry.snapshot()
	for _, connection := range connections.Sort() {
		if connection.GetManagerNamespace() == namespace {
			return connection.GetConnectionID()
		}
	}
	for _, key := range snapshot.SortedKeys() {
		record := snapshot.Resources[key]
		if key.Kind != lifecycle.KindConnection || record.Phase != lifecycle.PhaseActive {
			continue
		}
		var payload lifecyclestore.ConnectionPayload
		if json.Unmarshal(record.DomainRef.Payload, &payload) == nil && payload.ManagerNamespace == namespace {
			return key.ID
		}
	}
	return ""
}

// Uninstall removes shared traffic-manager resources without requiring an
// active connection. The RPC method above additionally removes the target graph.
func Uninstall(ctx context.Context, clientset kubernetes.Interface, ns string) error {
	plog.StepStart(ctx, "Uninstalling traffic manager")
	record := &lifecycle.ResourceRecord{
		Key:       lifecycle.ResourceKey{Kind: lifecycle.KindTrafficManager, ID: ns + "/" + config.ConfigMapPodTrafficManager},
		ObjectRef: lifecycle.ObjectRef{Namespace: ns, Name: config.ConfigMapPodTrafficManager},
	}
	err := (resourceadapter.TrafficManagerAdapter{Clientset: clientset}).Delete(ctx, record)
	_ = cleanupLocalContainer(ctx)
	if err != nil {
		return err
	}
	plog.StepDone(ctx, "Uninstalled traffic manager from namespace %q", ns)
	return nil
}

func cleanupLocalContainer(ctx context.Context) error {
	inspect, err := util.NetworkInspect(ctx, config.ConfigMapPodTrafficManager)
	if err != nil {
		return err
	}
	if len(inspect.Containers) == 0 {
		err = util.NetworkRemove(ctx, config.ConfigMapPodTrafficManager)
	}
	return err
}
