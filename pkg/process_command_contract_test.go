package pkg_test

import (
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/cmd/kubevpn/cmds"
)

func rootCommandNames(t *testing.T) map[string]bool {
	t.Helper()
	root := cmds.NewKubeVPNCommand()
	names := make(map[string]bool)
	for _, cmd := range root.Commands() {
		names[cmd.Name()] = true
	}
	return names
}

func TestLegacyAgentCommandsRemoved(t *testing.T) {
	names := rootCommandNames(t)
	for _, name := range []string{"agent", "agent-envoy-config"} {
		if names[name] {
			t.Errorf("legacy command %q is still registered", name)
		}
	}
}
