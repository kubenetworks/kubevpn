package pkg_test

import (
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/wencaiwulue/kubevpn/v2/cmd/kubevpn/cmds"
)

func TestDisconnectArgumentContract(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		all       bool
		wantError bool
	}{
		{name: "id", args: []string{"abc"}, wantError: false},
		{name: "all", all: true, wantError: false},
		{name: "missing", wantError: true},
		{name: "both", args: []string{"abc"}, all: true, wantError: true},
		{name: "too many", args: []string{"a", "b"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := cmds.CmdDisconnect(nil)
			if err := cmd.Flags().Set("all", strconv.FormatBool(tc.all)); err != nil {
				t.Fatal(err)
			}
			if cmd.Args == nil {
				t.Fatal("disconnect has no Args validator")
			}
			err := cmd.Args(cmd, tc.args)
			if (err != nil) != tc.wantError {
				t.Fatalf("Args error=%v wantError=%v", err, tc.wantError)
			}
		})
	}
}

func TestUnsyncArgumentContract(t *testing.T) {
	cmd := cmds.CmdUnsync(nil)
	if cmd.Args == nil {
		t.Fatal("unsync has no Args validator")
	}
	if err := cmd.Args(cmd, nil); err == nil {
		t.Fatal("empty workloads must fail")
	}
	if err := cmd.Args(cmd, []string{"deployment/authors"}); err != nil {
		t.Fatalf("valid workload: %v", err)
	}
}

func TestUninstallArgumentContract(t *testing.T) {
	cmd := cmds.CmdUninstall(nil)
	for _, args := range [][]string{nil, {"kubevpn"}} {
		if err := cmd.Args(cmd, args); err != nil {
			t.Errorf("valid manager namespace args %v: %v", args, err)
		}
	}
	if err := cmd.Args(cmd, []string{"one", "two"}); err == nil {
		t.Fatal("uninstall accepted multiple manager namespaces")
	}
}

func TestNoPositionalArgumentContract(t *testing.T) {
	var f cmdutil.Factory
	commands := map[string]*cobra.Command{
		"server": cmds.CmdServer(f), "tunnel": cmds.CmdTunnel(f),
		"connect": cmds.CmdConnect(f), "status": cmds.CmdStatus(f),
		"logs": cmds.CmdLogs(f), "quit": cmds.CmdQuit(f),
		"upgrade": cmds.CmdUpgrade(f), "version": cmds.CmdVersion(f),
		"mcp": cmds.CmdMCP(f), "ssh": cmds.CmdSSH(f),
		"proxy-out": cmds.CmdProxyOut(f),
		"helm-init": cmds.CmdHelmInit(f), "ssh-start": cmds.CmdSSHStart(f),
		"daemon": cmds.CmdDaemon(f), "syncthing": cmds.CmdSyncthing(f),
		"options": cmds.CmdOptions(f), "node-agent": cmds.CmdNodeAgent(),
	}
	for name, cmd := range commands {
		if cmd.Args == nil {
			t.Errorf("%s has no Args validator", name)
			continue
		}
		if err := cmd.Args(cmd, []string{"unexpected"}); err == nil {
			t.Errorf("%s accepted an unexpected positional argument", name)
		}
	}
}
