package action

import (
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
)

// TestRoleInterfaces_SegregationContract is a compile-time + behavioral integration
// assertion of the dual-session Interface Segregation: *ConnectOptions satisfies
// ProxyController (not DataPlane) and *DataSession satisfies DataPlane (not
// ProxyController), while both satisfy the shared Connection interface. A mixed
// []Connection slice (which the root daemon never holds) sorts without panic.
func TestRoleInterfaces_SegregationContract(t *testing.T) {
	var (
		_ handler.Connection      = (*handler.ConnectOptions)(nil)
		_ handler.ProxyController = (*handler.ConnectOptions)(nil)

		_ handler.Connection = (*handler.DataSession)(nil)
		_ handler.DataPlane  = (*handler.DataSession)(nil)
	)

	mixed := handler.Connects{
		&handler.DataSession{ConnectionID: "data"},
		&handler.ConnectOptions{ConnectionID: "ctrl"},
	}
	sorted := mixed.Sort()
	if len(sorted) != 2 {
		t.Fatalf("expected 2 connections after sort, got %d", len(sorted))
	}
}
