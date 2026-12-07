//go:build windows

package lifecycle

import (
	"errors"

	"golang.org/x/sys/windows"
)

func processReferencePlatformNotRunning(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
}
