//go:build !windows

package pkg_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWaitForPodsScript(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "build", "ci", "wait_for_pods.sh")

	t.Run("success uses default attempt interval", func(t *testing.T) {
		t.Setenv("POD_WAIT_DEADLINE_SECONDS", "1")
		t.Setenv("POD_WAIT_INTERVAL_SECONDS", "1")
		t.Setenv("POD_DIAGNOSTIC_TIMEOUT_SECONDS", "1")
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/sh
printf '%s\n' "$*" >> "${KUBECTL_LOG:?}"
exit 0
`)
		log := filepath.Join(dir, "kubectl.log")
		output, err := runWaitForPodsScript(t, script, dir, "KUBECTL_LOG="+log)
		if err != nil {
			t.Fatalf("successful wait failed: %v\n%s", err, output)
		}
		assertKubectlLog(t, log, []string{
			"wait --for=condition=Ready pods --all --timeout=30s",
		})
	})

	t.Run("with-timeout runs a single command", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/sh
printf '%s\n' "$*" >> "${KUBECTL_LOG:?}"
exit 0
`)
		log := filepath.Join(dir, "kubectl.log")
		output, err := runWaitForPodsScriptCommand(t, script, dir,
			[]string{"--with-timeout", "7", "kubectl", "get", "pods", "-A"},
			"KUBECTL_LOG="+log,
		)
		if err != nil {
			t.Fatalf("single command with a watchdog failed: %v\n%s", err, output)
		}
		assertKubectlLog(t, log, []string{"get pods -A"})
	})

	t.Run("with-timeout returns 124 after a trapped TERM", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, hungWaitFake("0"))
		output, err := runWaitForPodsScriptCommand(t, script, dir,
			[]string{"--with-timeout", "1", "kubectl", "wait", "pods", "--all"},
		)
		requireExitCode(t, err, 124, output)
	})

	t.Run("mktemp failure is explicit", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, "#!/bin/sh\nexit 0\n")
		if err := os.WriteFile(filepath.Join(dir, "mktemp"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		output, err := runWaitForPodsScriptCommand(t, script, dir,
			[]string{"--with-timeout", "1", "kubectl", "get", "pods"},
		)
		requireExitCode(t, err, 125, output)
		if !strings.Contains(output, "mktemp") {
			t.Fatalf("missing temporary-directory diagnostic: %s", output)
		}
	})

	t.Run("marker creation failure is explicit", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, hungWaitFake("0"))
		// Returning a regular file makes <timeout_dir>/timed-out unwritable for
		// unprivileged users and root (the ut-tun suite runs under sudo).
		fakeMktemp := `#!/bin/sh
file=$(/usr/bin/mktemp "${TMPDIR:-/tmp}/kubevpn-wait.XXXXXXXXXX") || exit 1
printf '%s\n' "$file"
`
		if err := os.WriteFile(filepath.Join(dir, "mktemp"), []byte(fakeMktemp), 0o755); err != nil {
			t.Fatal(err)
		}
		output, err := runWaitForPodsScriptCommand(t, script, dir,
			[]string{"--with-timeout", "1", "kubectl", "wait", "pods", "--all"},
		)
		requireExitCode(t, err, 125, output)
		if !strings.Contains(output, "timeout marker") {
			t.Fatalf("missing timeout-marker diagnostic: %s", output)
		}
	})

	t.Run("deadline emits diagnostics and caps attempt timeout", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/sh
printf '%s\n' "$*" >> "${KUBECTL_LOG:?}"
case "$1" in
wait)
  printf 'not ready\n'
  exit 1
  ;;
get)
  printf 'pod status\n'
  ;;
describe)
  printf 'pod descriptions\n'
  ;;
esac
exit 0
`)
		log := filepath.Join(dir, "kubectl.log")
		output, err := runWaitForPodsScript(t, script, dir,
			"KUBECTL_LOG="+log,
			"POD_WAIT_DEADLINE_SECONDS=4",
			"POD_WAIT_INTERVAL_SECONDS=30",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		requireExitCode(t, err, 1, output)
		for _, want := range []string{
			"pods did not become ready within 4s",
			"not ready",
			"pod status",
			"pod descriptions",
		} {
			if !strings.Contains(output, want) {
				t.Errorf("output does not contain %q:\n%s", want, output)
			}
		}
		calls := readKubectlLog(t, log)
		if len(calls) < 3 {
			t.Fatalf("kubectl calls = %q, want a capped wait and diagnostics", calls)
		}
		if calls[0] != "wait --for=condition=Ready pods --all --timeout=4s" {
			t.Errorf("first kubectl call = %q, want attempt capped to 4s", calls[0])
		}
		for _, call := range calls[1 : len(calls)-2] {
			switch call {
			case "wait --for=condition=Ready pods --all --timeout=1s",
				"wait --for=condition=Ready pods --all --timeout=2s",
				"wait --for=condition=Ready pods --all --timeout=3s":
			default:
				t.Errorf("later kubectl call was not capped to remaining time: %q", call)
			}
		}
		if calls[len(calls)-2] != "get pods -A -o wide" || calls[len(calls)-1] != "describe pods -A" {
			t.Errorf("diagnostic calls = %q, want get then describe", calls[len(calls)-2:])
		}
	})

	t.Run("retries after a failed wait", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/sh
if [ "$1" != "wait" ]; then
  exit 0
fi
printf '%s\n' "$*" >> "${KUBECTL_LOG:?}"
count=0
if [ -f "${KUBECTL_STATE:?}" ]; then
  count=$(/bin/cat "$KUBECTL_STATE")
fi
count=$((count + 1))
printf '%s' "$count" > "$KUBECTL_STATE"
if [ "$count" -eq 1 ]; then
  exit 1
fi
exit 0
`)
		log := filepath.Join(dir, "kubectl.log")
		state := filepath.Join(dir, "kubectl.state")
		output, err := runWaitForPodsScript(t, script, dir,
			"KUBECTL_LOG="+log,
			"KUBECTL_STATE="+state,
			"POD_WAIT_DEADLINE_SECONDS=10",
			"POD_WAIT_INTERVAL_SECONDS=3",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		if err != nil {
			t.Fatalf("retry after a failed wait did not succeed: %v\n%s", err, output)
		}
		assertKubectlLog(t, log, []string{
			"wait --for=condition=Ready pods --all --timeout=3s",
			"wait --for=condition=Ready pods --all --timeout=3s",
		})
	})

	t.Run("watchdog bounds a hung wait", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, hungWaitFake("1"))
		output, err := runWaitForPodsScript(t, script, dir,
			"POD_WAIT_DEADLINE_SECONDS=1",
			"POD_WAIT_INTERVAL_SECONDS=30",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		requireExitCode(t, err, 1, output)
		if !strings.Contains(output, "pods did not become ready within 1s") {
			t.Fatalf("missing bounded diagnostic: %s", output)
		}
	})

	t.Run("watchdog timeout before the deadline is not ready", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/bash
printf '%s\n' "$*" >> "${KUBECTL_LOG:?}"
case "$1" in
wait)
  trap 'exit 0' TERM
  while :; do
    sleep 0.05
  done
  ;;
get)
  printf 'pod status\n'
  ;;
describe)
  printf 'pod descriptions\n'
  ;;
esac
exit 0
`)
		log := filepath.Join(dir, "kubectl.log")
		output, err := runWaitForPodsScript(t, script, dir,
			"KUBECTL_LOG="+log,
			"POD_WAIT_DEADLINE_SECONDS=5",
			"POD_WAIT_INTERVAL_SECONDS=1",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		requireExitCode(t, err, 1, output)
		assertKubectlLog(t, log, []string{
			"wait --for=condition=Ready pods --all --timeout=1s",
			"wait --for=condition=Ready pods --all --timeout=1s",
			"get pods -A -o wide",
			"describe pods -A",
		})
	})

	t.Run("watchdog kills a wait that ignores TERM", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/bash
case "$1" in
wait)
  trap '' TERM
  while :; do
    sleep 0.05
  done
  ;;
get)
  printf 'pod status\n'
  ;;
describe)
  printf 'pod descriptions\n'
  ;;
esac
exit 0
`)
		output, err := runWaitForPodsScript(t, script, dir,
			"POD_WAIT_DEADLINE_SECONDS=1",
			"POD_WAIT_INTERVAL_SECONDS=30",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		requireExitCode(t, err, 1, output)
		if !strings.Contains(output, "pods did not become ready within 1s") {
			t.Fatalf("missing bounded diagnostic: %s", output)
		}
	})

	t.Run("success at the deadline is rejected", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, hungWaitFake("0"))
		output, err := runWaitForPodsScript(t, script, dir,
			"POD_WAIT_DEADLINE_SECONDS=1",
			"POD_WAIT_INTERVAL_SECONDS=30",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		requireExitCode(t, err, 1, output)
		for _, want := range []string{
			"pods did not become ready within 1s",
			"pod status",
			"pod descriptions",
		} {
			if !strings.Contains(output, want) {
				t.Errorf("output does not contain %q:\n%s", want, output)
			}
		}
	})

	t.Run("watchdog bounds hung diagnostics", func(t *testing.T) {
		dir := t.TempDir()
		writeFakeKubectl(t, dir, `#!/bin/bash
case "$1" in
wait)
  exit 1
  ;;
get|describe)
  printf '%s\n' "$1" >> "${KUBECTL_LOG:?}"
  trap 'exit 0' TERM
  while :; do
    sleep 0.05
  done
  ;;
esac
exit 0
`)
		log := filepath.Join(dir, "kubectl.log")
		output, err := runWaitForPodsScript(t, script, dir,
			"KUBECTL_LOG="+log,
			"POD_WAIT_DEADLINE_SECONDS=1",
			"POD_WAIT_INTERVAL_SECONDS=1",
			"POD_DIAGNOSTIC_TIMEOUT_SECONDS=1",
		)
		requireExitCode(t, err, 1, output)
		assertKubectlLog(t, log, []string{"get", "describe"})
	})

	t.Run("invalid environment", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  string
			want string
		}{
			{name: "zero deadline", env: "POD_WAIT_DEADLINE_SECONDS=0", want: "POD_WAIT_DEADLINE_SECONDS"},
			{name: "negative deadline", env: "POD_WAIT_DEADLINE_SECONDS=-1", want: "POD_WAIT_DEADLINE_SECONDS"},
			{name: "overflowing deadline", env: "POD_WAIT_DEADLINE_SECONDS=999999999999999999999", want: "POD_WAIT_DEADLINE_SECONDS"},
			{name: "32 bit overflowing deadline", env: "POD_WAIT_DEADLINE_SECONDS=2147483648", want: "POD_WAIT_DEADLINE_SECONDS"},
			{name: "zero interval", env: "POD_WAIT_INTERVAL_SECONDS=0", want: "POD_WAIT_INTERVAL_SECONDS"},
			{name: "non numeric interval", env: "POD_WAIT_INTERVAL_SECONDS=invalid", want: "POD_WAIT_INTERVAL_SECONDS"},
			{name: "invalid diagnostic timeout", env: "POD_DIAGNOSTIC_TIMEOUT_SECONDS=invalid", want: "POD_DIAGNOSTIC_TIMEOUT_SECONDS"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				writeFakeKubectl(t, dir, "#!/bin/sh\nexit 0\n")
				output, err := runWaitForPodsScript(t, script, dir, tc.env)
				requireExitCode(t, err, 1, output)
				if !strings.Contains(output, tc.want) || !strings.Contains(output, "positive integer") {
					t.Fatalf("invalid value diagnostic is unclear: %s", output)
				}
			})
		}
	})
}

func runWaitForPodsScript(t *testing.T, script, dir string, env ...string) (string, error) {
	t.Helper()
	return runWaitForPodsScriptCommand(t, script, dir, nil, env...)
}

func runWaitForPodsScriptCommand(t *testing.T, script, dir string, args []string, env ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	commandArgs := append([]string{script}, args...)
	cmd := exec.CommandContext(ctx, "bash", commandArgs...)
	// Kill the whole script process group on test timeout. Killing only bash can
	// leave a fake kubectl holding the output pipes open and hang CombinedOutput.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	for _, value := range os.Environ() {
		if strings.HasPrefix(value, "POD_WAIT_DEADLINE_SECONDS=") ||
			strings.HasPrefix(value, "POD_WAIT_INTERVAL_SECONDS=") ||
			strings.HasPrefix(value, "POD_DIAGNOSTIC_TIMEOUT_SECONDS=") {
			continue
		}
		cmd.Env = append(cmd.Env, value)
	}
	cmd.Env = append(cmd.Env, "PATH="+dir+":"+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("script exceeded its test watchdog: %v\n%s", ctx.Err(), output)
	}
	return string(output), err
}

func writeFakeKubectl(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func requireExitCode(t *testing.T, err error, want int, output string) {
	t.Helper()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != want {
		t.Fatalf("exit code = %v, want %d (error: %v)\n%s", exitErr, want, err, output)
	}
}

func readKubectlLog(t *testing.T, path string) []string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if trimmed := strings.TrimSpace(string(content)); trimmed != "" {
		return strings.Split(trimmed, "\n")
	}
	return nil
}

func assertKubectlLog(t *testing.T, path string, want []string) {
	t.Helper()
	got := readKubectlLog(t, path)
	if len(got) != len(want) {
		t.Fatalf("kubectl calls = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("kubectl call %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func hungWaitFake(trapStatus string) string {
	return `#!/bin/bash
case "$1" in
wait)
  trap 'exit ` + trapStatus + `' TERM
  while :; do
    sleep 0.05
  done
  ;;
get)
  printf 'pod status\n'
  ;;
describe)
  printf 'pod descriptions\n'
  ;;
esac
exit 0
`
}
