package cmds

import (
	"context"
	"errors"

	"github.com/docker/cli/cli/command"
	"github.com/spf13/cobra"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/completion"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
	"github.com/wencaiwulue/kubevpn/v2/pkg/run"
	pkgssh "github.com/wencaiwulue/kubevpn/v2/pkg/ssh"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util/regctl"
)

func CmdRun(f cmdutil.Factory) *cobra.Command {
	var options = &run.Options{
		NoProxy:        false,
		ExtraRouteInfo: handler.ExtraRouteInfo{},
	}
	var sshConf = &pkgssh.SshConfig{}
	var transferImage bool
	var imagePullSecretName string
	var managerNamespace string
	cmd := &cobra.Command{
		Use:   "run TYPE/NAME [-c CONTAINER] [flags] -- [args...]",
		Short: i18n.T("Run kubernetes workloads in local Docker container"),
		Long: templates.LongDesc(i18n.T(`
		Run kubernetes workloads in local Docker container with same volume、env、and network

		## What did it do:
		- Download volume which MountPath point to, mount to docker container
		- Connect to cluster network, set network to docker container
		- Get all environment with command (env), set env to docker container
		`)),
		Example: templates.Examples(i18n.T(`
        # Run workloads
		- run deployment
		  kubevpn run deployment/productpage

		# Run workloads with mesh, traffic with header foo=bar, will hit local PC, otherwise no effect
		kubevpn run deployment/productpage --headers foo=bar

        # Run workloads without proxy traffic
		kubevpn run deployment/productpage --no-proxy

		# Run workloads which api-server behind of bastion host or ssh jump host
		kubevpn run deployment/productpage --ssh-addr 192.168.1.100:22 --ssh-username root --ssh-keyfile ~/.ssh/ssh.pem

		# It also supports ProxyJump, like
		┌──────┐     ┌──────┐     ┌──────┐     ┌──────┐                 ┌────────────┐
		│  pc  ├────►│ ssh1 ├────►│ ssh2 ├────►│ ssh3 ├─────►... ─────► │ api-server │
		└──────┘     └──────┘     └──────┘     └──────┘                 └────────────┘
		kubevpn run deployment/productpage --ssh-alias <alias>

		# Switch to terminal mode; send stdin to 'bash' and sends stdout/stderror from 'bash' back to the client
        kubevpn run deployment/authors -n default --kubeconfig ~/.kube/config --ssh-alias dev --entrypoint /bin/bash
		  or
        kubevpn run deployment/authors -n default --kubeconfig ~/.kube/config --ssh-alias dev --entrypoint /bin/bash

		# Support ssh auth GSSAPI
        kubevpn run deployment/authors -n default --ssh-addr <HOST:PORT> --ssh-username <USERNAME> --gssapi-keytab /path/to/keytab --entrypoint /bin/bash
        kubevpn run deployment/authors -n default --ssh-addr <HOST:PORT> --ssh-username <USERNAME> --gssapi-cache /path/to/cache --entrypoint /bin/bash
        kubevpn run deployment/authors -n default --ssh-addr <HOST:PORT> --ssh-username <USERNAME> --gssapi-password <PASSWORD> --entrypoint /bin/bash
		`)),
		ValidArgsFunction:     completion.ResourceTypeAndNameCompletionFunc(f),
		Args:                  cobra.MatchAll(cobra.OnlyValidArgs, cobra.MinimumNArgs(1)),
		DisableFlagsInUseLine: true,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			err := cmd.Flags().Parse(args[1:])
			if err != nil {
				return err
			}
			cmd.SetContext(plog.WithLogger(cmd.Context(), plog.NewClientLogger()))
			err = daemon.StartupDaemon(cmd.Context())
			if err != nil {
				return err
			}
			if transferImage {
				err = regctl.TransferImageWithRegctl(cmd.Context(), config.OriginImage, config.Image)
			}
			if err != nil {
				return err
			}
			if sshConf.IsEmpty() {
				return nil
			}
			bytes, _, err := util.ConvertToKubeConfigBytes(f)
			if err != nil {
				return err
			}
			return pkgssh.SshJumpAndSetEnv(cmd.Context(), sshConf, bytes, false)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			options.Workload = args[0]
			if len(args) > 1 {
				options.ContainerOptions.Args = args[1:]
			}

			if err := options.InitClient(f); err != nil {
				return err
			}

			conf, hostConfig, err := run.Parse(cmd.Flags(), options.ContainerOptions)
			if err != nil {
				return err
			}

			return runWithProcessCleanup(cmd.Context(), options, func() error {
				return options.Main(cmd.Context(), sshConf, conf, hostConfig, imagePullSecretName, managerNamespace)
			})
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().StringToStringVarP(&options.Headers, "headers", "H", map[string]string{}, "Traffic with special headers with reverse it to local PC, you should startup your service after reverse workloads successfully, If not special, redirect all traffic to local PC, format is k=v, like: k1=v1,k2=v2")
	cmd.Flags().BoolVar(&options.NoProxy, "no-proxy", false, "Do not publish node-agent traffic forwarding for this workload; only run the local container")
	cmdutil.AddContainerVarFlags(cmd, &options.ContainerName, options.ContainerName)
	cmdutil.CheckErr(cmd.RegisterFlagCompletionFunc("container", completion.ContainerCompletionFunc(f)))
	cmd.Flags().StringVar((*string)(&options.ConnectMode), "connect-mode", string(run.ConnectModeHost), "Connect to kubernetes network in container or in host, eg: ["+string(run.ConnectModeContainer)+"|"+string(run.ConnectModeHost)+"]")
	handler.AddCommonFlags(cmd.Flags(), &transferImage, &imagePullSecretName)
	cmd.Flags().StringVar(&managerNamespace, "manager-namespace", "", "The namespace where the traffic manager is to be found. Only works in cluster mode (install kubevpn server by helm)")

	// diy docker options
	cmd.Flags().StringVar(&options.DevImage, "dev-image", "", "Use to startup docker container, Default is pod image")
	// -- origin docker options -- start
	options.ContainerOptions = run.AddFlags(cmd.Flags())
	cmd.Flags().StringVar(&options.RunOptions.Pull, "pull", run.PullImageMissing, `Pull image before running ("`+run.PullImageAlways+`"|"`+run.PullImageMissing+`"|"`+run.PullImageNever+`")`)
	command.AddPlatformFlag(cmd.Flags(), &options.RunOptions.Platform)
	// -- origin docker options -- end
	handler.AddExtraRoute(cmd.Flags(), &options.ExtraRouteInfo)
	pkgssh.AddSshFlags(cmd.Flags(), sshConf)
	return cmd
}

// runWithProcessCleanup adapts the existing rollback list to one process cleanup.
// Rollback order and each rollback's --rm/leave/disconnect policy remain unchanged.
func runWithProcessCleanup(ctx context.Context, options *run.Options, runMain func() error) (runErr error) {
	process := lifecycle.StartProcess(lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "run"})
	defer func() {
		cleanupCtx, cancel := detachedCleanupContext(ctx)
		defer cancel()
		cleanupErr := process.Close(cleanupCtx)
		// SIGINT owns exit code 130. Cleanup failures are logged by the rollback
		// adapter but must not replace the interrupt's successful command result.
		if cleanupErr != nil && ctx.Err() == nil {
			runErr = errors.Join(runErr, cleanupErr)
		}
	}()

	if err := process.AddCleanup(func(cleanupCtx context.Context) error {
		var errs []error
		for _, function := range options.GetRollbackFuncList() {
			if function == nil {
				continue
			}
			if err := function(); err != nil {
				plog.G(cleanupCtx).Errorf("Rollback failed, error: %s", err.Error())
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}); err != nil {
		return err
	}
	return runMain()
}
