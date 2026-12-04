//go:build unix

package lifecycle

import (
	"errors"
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/unix"
)

func lockProcessReferenceFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

func unlockProcessReferenceFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

func isProcessReferenceLockHeld(err error) bool {
	return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN)
}

func addInheritedProcessLock(command *exec.Cmd, file *os.File) (string, error) {
	command.ExtraFiles = append(command.ExtraFiles, file)
	return strconv.Itoa(len(command.ExtraFiles) + 2), nil
}
