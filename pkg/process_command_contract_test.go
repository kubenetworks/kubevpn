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

func TestInternalLifecycleCommandNames(t *testing.T) {
	names := rootCommandNames(t)
	for _, name := range []string{"helm-init", "ssh-start"} {
		if !names[name] {
			t.Errorf("command %q is not registered", name)
		}
	}
	for _, name := range []string{"once", "ssh-daemon"} {
		if names[name] {
			t.Errorf("old command %q is still registered", name)
		}
	}
}

func TestTunnelCommandRegistered(t *testing.T) {
	if !rootCommandNames(t)["tunnel"] {
		t.Fatal("tunnel command is not registered")
	}
}

func TestUnifiedServerCommandSurface(t *testing.T) {
	names := rootCommandNames(t)
	if !names["server"] || !names["tunnel"] {
		t.Fatalf("server/tunnel must both be registered: %v", names)
	}
	for _, name := range []string{"xds", "dns"} {
		if names[name] {
			t.Errorf("standalone command %q is still registered", name)
		}
	}
}
