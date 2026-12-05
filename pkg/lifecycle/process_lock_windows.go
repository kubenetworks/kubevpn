//go:build windows

package lifecycle

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

func lockProcessReferenceFile(file *os.File) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
}

func unlockProcessReferenceFile(file *os.File) error {
	err := windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_NOT_LOCKED) {
		return nil
	}
	return err
}

func isProcessReferenceLockHeld(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// Windows LockFileEx ownership is process-scoped rather than transferred with an
// inherited handle. Before reaping a dead parent, preserve its references while
// any process in its descendant tree is present in the system snapshot.
func processHasLiveParticipant(record processReferenceRecord) (bool, error) {
	if record.PID <= 0 {
		return false, errors.New("invalid parent process identity")
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(snapshot)
	children := map[uint32][]uint32{}
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		children[entry.ParentProcessID] = append(children[entry.ParentProcessID], entry.ProcessID)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return false, err
	}
	queue := []uint32{uint32(record.PID)}
	visited := map[uint32]struct{}{uint32(record.PID): {}}
	for len(queue) != 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range children[parent] {
			if _, ok := visited[child]; ok {
				continue
			}
			visited[child] = struct{}{}
			queue = append(queue, child)
			// A descendant in the snapshot was alive at the observation boundary;
			// preserving an extra cycle after a later exit is safe convergence.
			return true, nil
		}
	}
	return false, nil
}

// Inherited Windows handles must be closed, not unlocked by a child process that
// never owned the process-scoped lock. The owning ProcessSession unlocks once.
func inheritedProcessLockUnlockOnClose() bool { return false }

func addInheritedProcessLock(command *exec.Cmd, file *os.File) (string, error) {
	if err := windows.SetHandleInformation(windows.Handle(file.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return "", err
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.AdditionalInheritedHandles = append(command.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(file.Fd()))
	return strconv.FormatUint(uint64(file.Fd()), 10), nil
}
