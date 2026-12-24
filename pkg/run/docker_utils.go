package run

import (
	"strings"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
)

func randomSuffix() string {
	return strings.ReplaceAll(uuid.New().String(), "-", "")[:5]
}

// containerSecurityOpts returns the common Docker security flags
// shared by both VPN connect containers and dev workload containers.
func containerSecurityOpts() []string {
	return []string{
		"--cap-add", "SYS_PTRACE",
		"--cap-add", "SYS_ADMIN",
		"--security-opt", "apparmor=unconfined",
		"--security-opt", "seccomp=unconfined",
	}
}

// Pull constants
const (
	PullImageAlways  = "always"
	PullImageMissing = "missing" // Default (matches previous behavior)
	PullImageNever   = "never"
)

func ConvertK8sImagePullPolicyToDocker(policy corev1.PullPolicy) string {
	switch policy {
	case corev1.PullAlways:
		return PullImageAlways
	case corev1.PullNever:
		return PullImageNever
	default:
		return PullImageMissing
	}
}

func convertToDockerArgs(runConfig *RunConfig) []string {
	result := append([]string{"docker", "run"}, runConfig.options...)
	// docker takes the value of --entrypoint as one executable, not as a command
	// line, so the rest of the command has to go in front of the args.
	var command []string
	if len(runConfig.command) != 0 {
		result = append(result, "--entrypoint", runConfig.command[0])
		command = runConfig.command[1:]
	}
	result = append(result, runConfig.image)
	result = append(result, command...)
	result = append(result, runConfig.args...)
	return result
}
