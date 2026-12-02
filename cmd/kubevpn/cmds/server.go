package cmds

import (
	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// CmdServer temporarily preserves the pre-vnext behavior until the unified
// traffic-manager runtime is available.
func CmdServer(f cmdutil.Factory) *cobra.Command {
	cmd := CmdTunnel(f)
	cmd.Use = "server"
	return cmd
}
