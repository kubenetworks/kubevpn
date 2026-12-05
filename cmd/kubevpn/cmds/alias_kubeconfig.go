package cmds

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"github.com/wencaiwulue/kubevpn/v2/pkg/util"
)

const aliasInlineKubeconfigFlag = "--kubeconfig-json"

func parseAliasKubeconfig(conf Config) ([]byte, []string, error) {
	if !validAliasKubeconfigName(conf.Name) {
		return nil, nil, fmt.Errorf("alias %q: name must be a non-empty base name without path separators", conf.Name)
	}

	remaining := make([]string, 0, len(conf.Flags))
	var inline []byte
	var inlineSeen, pathSeen bool
	for i := 0; i < len(conf.Flags); i++ {
		arg := conf.Flags[i]
		if arg == "--" {
			remaining = append(remaining, conf.Flags[i:]...)
			break
		}
		switch {
		case arg == "--kubeconfig" || strings.HasPrefix(arg, "--kubeconfig="):
			pathSeen = true
			remaining = append(remaining, arg)
		case arg == aliasInlineKubeconfigFlag:
			if inlineSeen {
				return nil, nil, fmt.Errorf("alias %q: only one inline kubeconfig is allowed", conf.Name)
			}
			inlineSeen = true
			if i+1 >= len(conf.Flags) {
				return nil, nil, fmt.Errorf("alias %q: --kubeconfig-json requires a value", conf.Name)
			}
			i++
			inline = []byte(conf.Flags[i])
		case strings.HasPrefix(arg, aliasInlineKubeconfigFlag+"="):
			if inlineSeen {
				return nil, nil, fmt.Errorf("alias %q: only one inline kubeconfig is allowed", conf.Name)
			}
			inlineSeen = true
			inline = []byte(strings.TrimPrefix(arg, aliasInlineKubeconfigFlag+"="))
		default:
			remaining = append(remaining, arg)
		}
	}

	if pathSeen && inlineSeen {
		return nil, nil, fmt.Errorf("alias %q: kubeconfig path and inline kubeconfig are mutually exclusive", conf.Name)
	}
	if !inlineSeen {
		return nil, remaining, nil
	}
	if len(strings.TrimSpace(string(inline))) == 0 {
		return nil, nil, fmt.Errorf("alias %q: inline kubeconfig must not be empty", conf.Name)
	}
	if _, err := clientcmd.Load(inline); err != nil {
		return nil, nil, fmt.Errorf("alias %q: invalid inline kubeconfig", conf.Name)
	}
	return inline, remaining, nil
}

func materializeAliasKubeconfig(conf Config, processes ...*lifecycle.ProcessSession) (Config, error) {
	inline, remaining, err := parseAliasKubeconfig(conf)
	if err != nil {
		return Config{}, err
	}
	conf.Flags = remaining
	if len(inline) == 0 {
		return conf, nil
	}
	path := filepath.Join(config.GetTempPath(), conf.Name)
	if len(processes) != 0 && processes[0] != nil {
		if err = processes[0].AddFileReference(path); err != nil {
			return Config{}, fmt.Errorf("alias %q: track kubeconfig: %w", conf.Name, err)
		}
	}
	path, err = util.ConvertToTempKubeconfigFile(inline, path)
	if err != nil {
		return Config{}, fmt.Errorf("alias %q: materialize kubeconfig: %w", conf.Name, err)
	}
	kubeconfigArg := "--kubeconfig=" + path
	if separator := slices.Index(conf.Flags, "--"); separator >= 0 {
		conf.Flags = slices.Insert(conf.Flags, separator, kubeconfigArg)
	} else {
		conf.Flags = append(conf.Flags, kubeconfigArg)
	}
	return conf, nil
}

func validAliasKubeconfigName(name string) bool {
	return name != "" && name != "." && name != ".." && name == filepath.Base(name) && !strings.ContainsAny(name, `/\\`)
}
