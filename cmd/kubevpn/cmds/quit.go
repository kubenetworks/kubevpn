package cmds

import (
	"context"
	"errors"
	"os"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

func CmdQuit(f cmdutil.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quit",
		Args:  cobra.NoArgs,
		Short: i18n.T("Quit kubevpn daemon grpc server"),
		Long: templates.LongDesc(i18n.T(`
			Disconnect from cluster, leave proxy resources, quit daemon grpc server and cleanup dns/hosts
			`)),
		Example: templates.Examples(i18n.T(`
	        # before quit kubevpn, it will leave proxy resources to origin and disconnect from cluster
	        kubevpn quit
			`)),
		RunE: func(cmd *cobra.Command, args []string) error {
			// User-daemon cleanup needs the sudo data plane for leave-all, so quit it first.
			// Always attempt both daemons and report partial failure instead of false success.
			err := quitDaemons(cmd.Context(), quit)
			util.CleanExtensionLib()
			if err != nil {
				return err
			}
			printSuccess(os.Stdout, "Exited")
			return nil
		},
	}
	handler.AddDebugFlag(cmd.Flags())
	return cmd
}

func quitDaemons(ctx context.Context, quitFunc func(context.Context, bool) error) error {
	userErr := quitFunc(ctx, false)
	sudoErr := quitFunc(ctx, true)
	return errors.Join(userErr, sudoErr)
}

func normalizeQuitError(err error) error {
	if err == nil {
		return nil
	}
	if status.Code(err) != codes.Unavailable {
		return err
	}
	// A joined cleanup error can inherit Unavailable through gRPC's error
	// inspection. Normalize each branch so transport shutdown never erases a
	// real cleanup failure.
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		normalized := make([]error, 0, len(joined.Unwrap()))
		for _, child := range joined.Unwrap() {
			if childErr := normalizeQuitError(child); childErr != nil {
				normalized = append(normalized, childErr)
			}
		}
		return errors.Join(normalized...)
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok && wrapped.Unwrap() != nil {
		return normalizeQuitError(wrapped.Unwrap())
	}
	// A quit daemon may exit before closing its response stream. An already
	// unreachable daemon also satisfies the requested terminal state.
	return nil
}

func quit(ctx context.Context, isSudo bool) error {
	cleanupCtx, cancel := detachedCleanupContext(ctx)
	defer cancel()
	cli, err := daemon.GetClient(isSudo)
	if err != nil {
		return err
	}
	_, err = runRPCStream[rpc.QuitRequest, rpc.QuitResponse](cleanupCtx, func(streamCtx context.Context) (grpc.ClientStream, error) {
		return cli.Quit(streamCtx)
	}, &rpc.QuitRequest{Level: plog.GetLogLevel()}, os.Stdout)
	return normalizeQuitError(err)
}
