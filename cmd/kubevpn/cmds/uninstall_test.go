package cmds

import "testing"

func TestResolveUninstallNamespaceIgnoresLegacyName(t *testing.T) {
	for _, namespace := range []string{"default", "kubevpn", "team-a"} {
		if got := resolveUninstallNamespace(namespace, []string{"kubevpn"}); got != namespace {
			t.Errorf("legacy name changed namespace %q to %q", namespace, got)
		}
		if got := resolveUninstallNamespace(namespace, nil); got != namespace {
			t.Errorf("empty args changed namespace %q to %q", namespace, got)
		}
	}
}
