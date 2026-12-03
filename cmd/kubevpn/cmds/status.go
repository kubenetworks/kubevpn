package cmds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/liggitt/tabwriter"
	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/printers"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"
	"sigs.k8s.io/yaml"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/rpc"
	"github.com/wencaiwulue/kubevpn/v2/pkg/handler"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	pkgssh "github.com/wencaiwulue/kubevpn/v2/pkg/ssh"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

const (
	FormatJson      = "json"
	FormatYaml      = "yaml"
	FormatTable     = "table"
	FormatTableWide = "wide"
)

func CmdStatus(f cmdutil.Factory) *cobra.Command {
	var aliasName string
	var localFile string
	var remoteAddr string
	var format string
	cmd := &cobra.Command{
		Use:   "status",
		Args:  cobra.NoArgs,
		Short: i18n.T("Show connect status and list proxy/sync resource"),
		Long: templates.LongDesc(i18n.T(`
		Show connect status and list proxy/sync resource

		Show connect status and list proxy or sync resource, you can check connect status by filed status and netif.
		if netif is empty, means tun device closed, so it's unhealthy, it will also show route info, if proxy workloads, 
		not only show myself proxy resource, another route info will also display.
		`)),
		Example: templates.Examples(i18n.T(`
        # show status for connect status and list proxy/sync resource 
        kubevpn status

		# query status by alias config name dev_new 
        kubevpn status --alias dev_new

		# query status with output json format
		kubevpn status -o json

		# query status with output yaml format
		kubevpn status -o yaml

		# wide output adds the managed SOCKS5 proxy column (address + egress/cluster mode)
		kubevpn status -o wide
		`)),
		RunE: func(cmd *cobra.Command, args []string) error {
			var connectionIDs []string
			if aliasName != "" {
				configs, err := ParseAndGet(localFile, remoteAddr, aliasName)
				if err != nil {
					return err
				}
				for _, conf := range configs {
					connectionID, err := GetConnectionIDByConfig(cmd, conf)
					if err != nil {
						return err
					}
					connectionIDs = append(connectionIDs, connectionID)
				}
			}

			resp, err := queryReadOnlyStatus(cmd, connectionIDs)
			if err != nil {
				return err
			}
			output, err := genOutput(resp, format)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprint(cmd.OutOrStdout(), output)
			return nil
		},
	}
	cmd.Flags().StringVar(&aliasName, "alias", "", "Alias name, query connect status by alias config name")
	cmd.Flags().StringVarP(&localFile, "kubevpnconfig", "f", util.If(os.Getenv("KUBEVPNCONFIG") != "", os.Getenv("KUBEVPNCONFIG"), config.GetConfigFile()), "Path to the kubevpnconfig file to use for CLI requests.")
	cmd.Flags().StringVarP(&remoteAddr, "remote", "r", "", "Remote config file, eg: https://raw.githubusercontent.com/kubenetworks/kubevpn/master/pkg/config/config.yaml")
	cmd.Flags().StringVarP(&format, "output", "o", FormatTable, fmt.Sprintf("Output format. One of: (%s, %s, %s, %s)", FormatJson, FormatYaml, FormatTable, FormatTableWide))
	return cmd
}

var readOnlyDaemonClient = daemon.GetReadOnlyClient

var readOnlySnapshot = func() (lifecycle.State, error) {
	provider := lifecyclestore.ReadOnlySnapshotProvider{
		PrimaryPath: config.GetLifecycleStorePath(),
		LegacyPath:  config.GetDBPath(),
	}
	return provider.Snapshot()
}

func queryReadOnlyStatus(cmd *cobra.Command, connectionIDs []string) (*rpc.StatusResponse, error) {
	cli, err := readOnlyDaemonClient(false)
	if err != nil {
		if !isReadOnlyOfflineAcquisition(err) {
			return nil, err
		}
		return readOnlyStatusResponse(connectionIDs)
	}
	resp, rpcErr := cli.Status(cmd.Context(), &rpc.StatusRequest{ConnectionIDs: connectionIDs})
	if rpcErr != nil {
		return nil, rpcErr
	}
	return resp, nil
}

func isReadOnlyOfflineAcquisition(err error) bool {
	return errors.Is(err, config.ErrDaemonNotRunning) || status.Code(err) == codes.Unavailable
}

func readOnlyStatusResponse(connectionIDs []string) (*rpc.StatusResponse, error) {
	state, err := readOnlySnapshot()
	if errors.Is(err, os.ErrNotExist) {
		return &rpc.StatusResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	selected := make(map[string]struct{}, len(connectionIDs))
	for _, id := range connectionIDs {
		selected[id] = struct{}{}
	}
	response := &rpc.StatusResponse{CurrentConnectionID: state.CurrentConnectionID}
	for _, key := range state.SortedKeys() {
		if key.Kind != lifecycle.KindConnection {
			continue
		}
		if len(selected) != 0 {
			if _, ok := selected[key.ID]; !ok {
				continue
			}
		}
		record := state.Resources[key]
		if record == nil {
			continue
		}
		status, err := offlineConnectionStatus(record)
		if err != nil {
			return nil, err
		}
		response.List = append(response.List, status)
	}
	return response, nil
}

func offlineConnectionStatus(record *lifecycle.ResourceRecord) (*rpc.Status, error) {
	var payload lifecyclestore.ConnectionPayload
	if len(record.DomainRef.Payload) != 0 {
		if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
			return nil, fmt.Errorf("decode connection %s: %w", record.Key.String(), err)
		}
	}
	connectionID := payload.ConnectionID
	if connectionID == "" {
		connectionID = record.Key.ID
	}
	return &rpc.Status{
		ConnectionID:   connectionID,
		Kubeconfig:     payload.OriginKubeconfigPath,
		Namespace:      payload.WorkloadNamespace,
		Status:         "daemon-not-running",
		LifecyclePhase: string(record.Phase),
		Health:         string(lifecycle.HealthUnknown),
		LastError:      record.LastError,
		ResourceRefs:   offlineResourceRefs(record),
	}, nil
}

func offlineResourceRefs(record *lifecycle.ResourceRecord) map[string]string {
	refs := make(map[string]string)
	if record.Key.Kind != "" {
		refs["Kind"] = string(record.Key.Kind)
	}
	if record.Key.ID != "" {
		refs["ID"] = record.Key.ID
	}
	if record.ObjectRef.Namespace != "" {
		refs["Namespace"] = record.ObjectRef.Namespace
	}
	if record.ObjectRef.Name != "" {
		refs["Name"] = record.ObjectRef.Name
	}
	if record.ObjectRef.UID != "" {
		refs["UID"] = record.ObjectRef.UID
	}
	if record.ObjectRef.Path != "" {
		refs["Path"] = record.ObjectRef.Path
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

func genOutput(status *rpc.StatusResponse, format string) (string, error) {
	switch format {
	case FormatJson:
		if len(status.List) == 0 {
			return "", nil
		}
		marshal, err := json.Marshal(status)
		if err != nil {
			return "", err
		}
		return string(marshal), nil

	case FormatYaml:
		if len(status.List) == 0 {
			return "", nil
		}
		marshal, err := yaml.Marshal(status)
		if err != nil {
			return "", err
		}
		return string(marshal), nil
	case FormatTableWide:
		var sb = new(bytes.Buffer)
		w := printers.GetNewTabWriter(sb)
		genConnectWideMsg(w, status.CurrentConnectionID, status.List)
		genProxyMsg(w, status.List)
		genSyncMsg(w, status.List)
		_ = w.Flush()
		return sb.String(), nil
	default:
		var sb = new(bytes.Buffer)
		w := printers.GetNewTabWriter(sb)
		genConnectMsg(w, status.CurrentConnectionID, status.List)
		genProxyMsg(w, status.List)
		genSyncMsg(w, status.List)
		_ = w.Flush()
		return sb.String(), nil
	}
}

func genConnectMsg(w *tabwriter.Writer, currentConnectionID string, status []*rpc.Status) {
	_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", "CURRENT", "CONNECTION ID", "CLUSTER", "KUBECONFIG", "NAMESPACE", "STATUS", "NETIF")
	for _, c := range status {
		current := util.If[string](c.ConnectionID == currentConnectionID, "*", "")
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", current, c.ConnectionID, c.Cluster, shortenPath(c.Kubeconfig), c.Namespace, c.Status, c.Netif)
	}
}

func genConnectWideMsg(w *tabwriter.Writer, currentConnectionID string, status []*rpc.Status) {
	_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", "CURRENT", "CONNECTION ID", "CLUSTER", "KUBECONFIG", "NAMESPACE", "STATUS", "NETIF", "IP", "SOCKS")
	for _, c := range status {
		current := util.If[string](c.ConnectionID == currentConnectionID, "*", "")
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", current, c.ConnectionID, c.Cluster, shortenPath(c.Kubeconfig), c.Namespace, c.Status, c.Netif, c.IPv4, socksColumn(c))
	}
}

// socksColumn renders the managed SOCKS5 proxy column for `status -o wide`:
// "<addr> (egress|cluster)" when a proxy is running, "-" otherwise.
func socksColumn(c *rpc.Status) string {
	if c.SocksListenAddr == "" {
		return "-"
	}
	mode := "cluster"
	if c.SocksEgress {
		mode = "egress"
	}
	return fmt.Sprintf("%s (%s)", c.SocksListenAddr, mode)
}

func shortenPath(absPath string) string {
	// on windows
	// cmd.exe not recognize '~', eg: cd ~, will error
	// powershell.exe can recognize '~'
	if util.IsWindows() {
		return absPath
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return absPath
	}
	relativePath, err := filepath.Rel(homeDir, absPath)
	if err != nil {
		return absPath
	}
	if strings.HasPrefix(relativePath, "..") {
		return absPath
	}
	return filepath.Join("~", relativePath)
}

func genProxyMsg(w *tabwriter.Writer, list []*rpc.Status) {
	var needsPrint bool
	for _, status := range list {
		if len(status.ProxyList) != 0 {
			needsPrint = true
			break
		}
	}
	if !needsPrint {
		return
	}

	_, _ = fmt.Fprintf(w, "\n")
	w.SetRememberedWidths(nil)
	_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", strings.Repeat(" ", len("CURRENT")), "CONNECTION ID", "NAMESPACE", "NAME", "HEADERS", "PORTS", "CURRENT PC")
	for _, c := range list {
		for _, proxy := range c.ProxyList {
			for _, rule := range proxy.RuleList {
				var headers []string
				for k, v := range rule.Headers {
					headers = append(headers, fmt.Sprintf("%s=%s", k, v))
				}
				if len(headers) == 0 {
					headers = []string{"*"}
				}
				var portmap []string
				for k, v := range rule.PortMap {
					portmap = append(portmap, fmt.Sprintf("%d->%d", k, v))
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%v\n",
					"",
					c.ConnectionID,
					proxy.Namespace,
					proxy.Workload,
					strings.Join(headers, ","),
					strings.Join(portmap, ","),
					rule.CurrentDevice,
				)
			}
		}
	}
}

func genSyncMsg(w *tabwriter.Writer, list []*rpc.Status) {
	var needsPrint bool
	for _, status := range list {
		if len(status.SyncList) != 0 {
			needsPrint = true
			break
		}
	}
	if !needsPrint {
		return
	}

	_, _ = fmt.Fprintf(w, "\n")
	w.SetRememberedWidths(nil)
	_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", strings.Repeat(" ", len("CURRENT")), "CONNECTION ID", "NAMESPACE", "NAME", "HEADERS", "TO NAME", "SYNCTHING GUI")
	for _, c := range list {
		for _, sync := range c.SyncList {
			sources := strings.Split(sync.Workload, ",")
			for i, rule := range sync.RuleList {
				workload := sync.Workload
				if len(sources) == len(sync.RuleList) {
					workload = sources[i]
				}
				var headers []string
				for k, v := range rule.Headers {
					headers = append(headers, fmt.Sprintf("%s=%s", k, v))
				}
				if len(headers) == 0 {
					headers = []string{"*"}
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					"",
					c.ConnectionID,
					sync.Namespace,
					workload,
					strings.Join(headers, ","),
					rule.DstWorkload,
					sync.SyncthingGUIAddr,
				)
			}
		}
	}
}

func GetConnectionIDByConfig(cmd *cobra.Command, config Config) (string, error) {
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	var sshConf = &pkgssh.SshConfig{}
	pkgssh.AddSshFlags(flags, sshConf)
	handler.AddExtraRoute(flags, &handler.ExtraRouteInfo{})
	configFlags := genericclioptions.NewConfigFlags(true)
	configFlags.AddFlags(flags)
	var kubeconfigJson string
	AddKubeconfigJsonFlag(flags, &kubeconfigJson)
	matchVersionFlags := cmdutil.NewMatchVersionFlags(&warp{ConfigFlags: configFlags, KubeconfigJson: kubeconfigJson})
	matchVersionFlags.AddFlags(flags)
	f := cmdutil.NewFactory(matchVersionFlags)

	for _, command := range cmd.Parent().Commands() {
		command.Flags().VisitAll(func(f *flag.Flag) {
			if flags.Lookup(f.Name) == nil && flags.ShorthandLookup(f.Shorthand) == nil {
				flags.AddFlag(f)
			}
		})
	}

	err := flags.ParseAll(config.Flags, func(flag *flag.Flag, value string) error {
		_ = flags.Set(flag.Name, value)
		return nil
	})
	kubeConfigBytes, ns, err := util.ConvertToKubeConfigBytes(f)
	if err != nil {
		return "", err
	}
	// The kubeconfig here feeds only an in-process Factory, so resolve to bytes
	// (SSH still establishes the tunnel) and skip the temp file entirely.
	var resolvedBytes []byte
	if !sshConf.IsEmpty() {
		resolvedBytes, err = pkgssh.SshJumpBytes(cmd.Context(), sshConf, kubeConfigBytes, false)
	} else {
		resolvedBytes = kubeConfigBytes
	}
	if err != nil {
		return "", err
	}
	var c = &handler.ConnectOptions{}
	err = c.InitClient(util.InitFactoryByBytes(resolvedBytes, ns))
	if err != nil {
		return "", err
	}
	id, err := util.GetConnectionID(cmd.Context(), c.GetClientset().CoreV1().Namespaces(), ns)
	if err != nil {
		return "", err
	}
	return id, nil
}

func ParseArgs(cmd *cobra.Command, conf *Config) error {
	var str string
	for i := 0; i < len(conf.Flags); i++ {
		kubeconfigJson, err := parseKubeconfigJson(cmd, []string{conf.Flags[i]})
		if err != nil {
			return err
		}
		if kubeconfigJson != "" {
			str = kubeconfigJson
			conf.Flags = append(conf.Flags[:i], conf.Flags[i+1:]...)
			i--
		}
	}

	if str == "" {
		return nil
	}

	file, err := util.ConvertToTempKubeconfigFile([]byte(str), filepath.Join(config.GetTempPath(), conf.Name))
	if err != nil {
		return err
	}
	conf.Flags = append(conf.Flags, fmt.Sprintf("%s=%s", "--kubeconfig", file))
	return nil
}

func parseKubeconfigJson(cmd *cobra.Command, args []string) (string, error) {
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	var sshConf = &pkgssh.SshConfig{}
	pkgssh.AddSshFlags(flags, sshConf)
	handler.AddExtraRoute(flags, &handler.ExtraRouteInfo{})
	configFlags := genericclioptions.NewConfigFlags(true)
	configFlags.AddFlags(flags)
	var kubeconfigJson string
	AddKubeconfigJsonFlag(flags, &kubeconfigJson)
	matchVersionFlags := cmdutil.NewMatchVersionFlags(&warp{ConfigFlags: configFlags})
	matchVersionFlags.AddFlags(flags)

	for _, command := range cmd.Parent().Commands() {
		command.Flags().VisitAll(func(f *flag.Flag) {
			if flags.Lookup(f.Name) == nil && flags.ShorthandLookup(f.Shorthand) == nil {
				flags.AddFlag(f)
			}
		})
	}

	err := flags.ParseAll(args, func(flag *flag.Flag, value string) error {
		_ = flags.Set(flag.Name, value)
		return nil
	})
	return kubeconfigJson, err
}
