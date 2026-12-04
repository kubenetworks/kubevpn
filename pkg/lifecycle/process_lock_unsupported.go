//go:build !unix && !windows

package lifecycle

import (
	"errors"
	"os"
	"os/exec"
)

var errProcessLockUnsupported = errors.New("atomic process-reference inheritance is unsupported on this platform")

func lockProcessReferenceFile(*os.File) error   { return errProcessLockUnsupported }
func unlockProcessReferenceFile(*os.File) error { return nil }
func isProcessReferenceLockHeld(error) bool     { return false }
func processHasLiveParticipant(processReferenceRecord) (bool, error) {
	return false, errProcessLockUnsupported
}
func inheritedProcessLockUnlockOnClose() bool { return false }
func addInheritedProcessLock(*exec.Cmd, *os.File) (string, error) {
	return "", errProcessLockUnsupported
}
