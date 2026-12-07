//go:build !unix && !windows

package lifecycle

func processReferencePlatformNotRunning(error) bool {
	return false
}
