package util

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	plog "github.com/wencaiwulue/kubevpn/v2/pkg/log"
)

// syncBuffer is a bytes.Buffer safe for concurrent Write and String access.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// RunLogsWaitRunning streams Docker container logs until the startup slogan appears or the context is cancelled.
func RunLogsWaitRunning(ctx context.Context, name string) error {
	cancel, cancelFunc := context.WithCancel(ctx)
	defer cancelFunc()

	args := []string{"logs", name, "--since", "0m", "--details", "--follow"}
	cmd := exec.CommandContext(cancel, "docker", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// Demux docker's multiplexed log stream to stdout (for the user) and to buf
	// (for slogan detection). buf is read concurrently by the ticker below.
	buf := &syncBuffer{}
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = stdcopy.StdCopy(io.MultiWriter(os.Stdout, buf), os.Stderr, stdout)
	}()

	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-cancel.Done():
			return nil
		case <-copyDone:
			return nil
		case <-t.C:
			if strings.Contains(buf.String(), config.Slogan) {
				return nil
			}
		}
	}
}

// RunLogsSinceNow prints Docker container logs from the current moment, optionally following new output.
func RunLogsSinceNow(name string, follow bool) error {
	args := []string{"logs", name, "--since", "0m", "--details"}
	if follow {
		args = append(args, "--follow")
	}
	output, _ := exec.Command("docker", args...).CombinedOutput()
	_, err := stdcopy.StdCopy(os.Stdout, os.Stderr, bytes.NewReader(output))
	return err
}

// classifyDockerError tags a docker CLI failure with a sentinel based on its output,
// so the CLI surfaces a specific exit code. output is the captured combined/stderr text.
func classifyDockerError(err error, output []byte) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(string(output))
	trimmed := strings.TrimSpace(string(output))
	switch {
	case strings.Contains(lower, "cannot connect to the docker daemon"),
		strings.Contains(lower, "is the docker daemon running"):
		return fmt.Errorf("%s: %w: %w", trimmed, err, config.ErrDockerDaemonNotRunning)
	case strings.Contains(lower, "unable to find image"),
		strings.Contains(lower, "manifest unknown"),
		strings.Contains(lower, "pull access denied"),
		strings.Contains(lower, "repository does not exist"):
		return fmt.Errorf("%s: %w: %w", trimmed, err, config.ErrDockerImagePull)
	default:
		return fmt.Errorf("%s: %w: %w", trimmed, err, config.ErrDockerRun)
	}
}

// CreateNetwork
// docker create kubevpn-traffic-manager --labels owner=config.ConfigMapPodTrafficManager --subnet 198.19.0.0/16 --gateway 198.19.0.100
func CreateNetwork(ctx context.Context, name string) (string, error) {
	args := []string{
		"network",
		"inspect",
		name,
	}
	_, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err == nil {
		return name, nil
	}

	args = []string{
		"network",
		"create",
		name,
		"--label", "owner=" + name,
		"--subnet", config.DockerCIDR.String(),
		"--gateway", config.DockerRouterIP.String(),
		"--driver", "bridge",
		"--scope", "local",
	}

	id, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", classifyDockerError(err, id)
	}

	return string(id), nil
}

// RunContainer executes a Docker command with the given args, connecting stdin/stdout/stderr to the terminal.
func RunContainer(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	// Capture stderr alongside streaming it live, so a failure can be classified
	// (Docker daemon down / image pull / run) without losing real-time output.
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderrBuf)

	plog.G(ctx).Debugf("Run container with cmd: %v", cmd.Args)
	err := cmd.Start()
	if err != nil {
		plog.G(ctx).Errorf("Failed to run container with cmd: %v: %v", cmd.Args, err)
		return classifyDockerError(err, stderrBuf.Bytes())
	}
	if err = cmd.Wait(); err != nil {
		return classifyDockerError(err, stderrBuf.Bytes())
	}
	return nil
}

var inspectContainer = ContainerInspect

// WaitDockerContainerRunning polls until the named Docker container reaches the running state or exits.
func WaitDockerContainerRunning(ctx context.Context, name string) error {
	plog.G(ctx).Infof("Wait container %s to be running...", name)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		inspect, err := inspectContainer(ctx, name)
		if err != nil {
			return err
		}
		if inspect.State != nil && (inspect.State.Status == "exited" || inspect.State.Status == "dead" || inspect.State.Dead) {
			return fmt.Errorf("container status: %s", inspect.State.Status)
		}
		if inspect.State != nil && inspect.State.Running {
			plog.G(ctx).Infof("Container %s is running now", name)
			return nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// ContainerInspect returns the Docker inspect result for the named container.
func ContainerInspect(ctx context.Context, name string) (types.ContainerJSON, error) {
	output, err := exec.CommandContext(ctx, "docker", "inspect", name).CombinedOutput()
	if err != nil {
		_ = RunLogsSinceNow(name, false)
		return types.ContainerJSON{}, err
	}
	var inspect []types.ContainerJSON
	rdr := bytes.NewReader(output)
	err = json.NewDecoder(rdr).Decode(&inspect)
	if err != nil {
		return types.ContainerJSON{}, err
	}
	if len(inspect) == 0 {
		return types.ContainerJSON{}, err
	}
	return inspect[0], nil
}

// NetworkInspect returns the Docker network inspect result for the named network.
func NetworkInspect(ctx context.Context, name string) (network.Inspect, error) {
	output, err := exec.CommandContext(ctx, "docker", "network", "inspect", name).CombinedOutput()
	if err != nil {
		_ = RunLogsSinceNow(name, false)
		return network.Inspect{}, classifyDockerError(err, output)
	}
	var inspect []network.Inspect
	rdr := bytes.NewReader(output)
	err = json.NewDecoder(rdr).Decode(&inspect)
	if err != nil {
		return network.Inspect{}, err
	}
	if len(inspect) == 0 {
		return network.Inspect{}, err
	}
	return inspect[0], nil
}

// NetworkRemove removes the named Docker network, ignoring "not found" errors.
func NetworkRemove(ctx context.Context, name string) error {
	output, err := exec.CommandContext(ctx, "docker", "network", "remove", name).CombinedOutput()
	if err != nil && strings.Contains(string(output), "not found") {
		return nil
	}
	return classifyDockerError(err, output)
}

// NetworkDisconnect
// docker network disconnect --force
func NetworkDisconnect(ctx context.Context, containerName string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, "docker", "network", "disconnect", "--force", config.ConfigMapPodTrafficManager, containerName).CombinedOutput()
	if err != nil && strings.Contains(string(output), "not found") {
		return output, nil
	}
	return output, err
}

// ContainerRemove
// docker rm --force
func ContainerRemove(ctx context.Context, containerName string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, "docker", "rm", "--force", containerName).CombinedOutput()
	if err != nil && strings.Contains(string(output), "not found") {
		return output, nil
	}
	return output, err
}

// ContainerKill sends SIGTERM to the named Docker container.
func ContainerKill(ctx context.Context, name *string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, "docker", "kill", *name, "--signal", "SIGTERM").CombinedOutput()
	if err != nil && strings.Contains(string(output), "not found") {
		return output, nil
	}
	return output, err
}
