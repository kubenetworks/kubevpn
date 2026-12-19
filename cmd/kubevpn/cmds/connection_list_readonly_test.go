package cmds

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
)

func TestConnectionListCreatesNoDaemonArtifacts(t *testing.T) {
	const helperEnv = "KUBEVPN_TEST_CONNECTION_LIST_READONLY"
	if os.Getenv(helperEnv) == "1" {
		cmd := cmdConnectionList(nil)
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("connection list failed: %v", err)
		}
		return
	}

	home := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestConnectionListCreatesNoDaemonArtifacts$")
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "KUBECONFIG="+filepath.Join(home, "missing-kubeconfig"), helperEnv+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated connection list failed: %v\n%s", err, output)
	}
	daemonDir := filepath.Join(home, config.HOME, config.Daemon)
	for _, name := range []string{
		config.PidPath, config.SudoPidPath, config.SockPath, config.SudoSockPath,
		config.SockPath + ".lock", config.SudoSockPath + ".lock",
		config.SockPath + ".startup.lock", config.SudoSockPath + ".startup.lock",
		"resources.yaml", config.DBFile, config.DBFile + ".v1.backup",
	} {
		if _, err := os.Stat(filepath.Join(daemonDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("connection list created daemon artifact %s: %v", name, err)
		}
	}
	logDir := filepath.Join(home, config.HOME, config.Log)
	for _, name := range []string{
		config.UserLogFile, config.SudoLogFile,
		"user_daemon.startup.log", "root_daemon.startup.log",
	} {
		if _, err := os.Stat(filepath.Join(logDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("connection list created daemon log %s: %v", name, err)
		}
	}
}
