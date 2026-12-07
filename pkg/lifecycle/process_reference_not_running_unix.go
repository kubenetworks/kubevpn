//go:build unix

package lifecycle

import (
	"errors"

	"golang.org/x/sys/unix"
)

func processReferencePlatformNotRunning(err error) bool {
	return errors.Is(err, unix.ESRCH)
}
