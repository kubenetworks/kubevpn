package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const processReferenceLockEnvironment = "KUBEVPN_PROCESS_REFERENCE_LOCKS"

type processReferenceLock struct {
	id            string
	path          string
	file          *os.File
	pid           int
	startTime     int64
	unlockOnClose bool
}

func acquireProcessReferenceLock(dir, id string, pid int, startTime int64) (*processReferenceLock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, id+".lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = lockProcessReferenceFile(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &processReferenceLock{id: id, path: path, file: file, pid: pid, startTime: startTime, unlockOnClose: true}, nil
}

func (l *processReferenceLock) close(remove bool) error {
	if l == nil || l.file == nil {
		return nil
	}
	var unlockErr error
	if l.unlockOnClose {
		unlockErr = unlockProcessReferenceFile(l.file)
	}
	closeErr := l.file.Close()
	l.file = nil
	var removeErr error
	if remove {
		if removeErr = os.Remove(l.path); errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
	}
	return errors.Join(unlockErr, closeErr, removeErr)
}

// processReferenceLockHeld checks a record's lock from a new open description.
// A held lock proves a live execution participant even when its parent is dead.
func processReferenceLockHeld(recordPath string) (bool, error) {
	path := strings.TrimSuffix(recordPath, ".json") + ".lock"
	file, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("open process reference lock: %w", err)
	}
	lockErr := lockProcessReferenceFile(file)
	if isProcessReferenceLockHeld(lockErr) {
		_ = file.Close()
		return true, nil
	}
	if lockErr != nil {
		_ = file.Close()
		return false, lockErr
	}
	return false, errors.Join(unlockProcessReferenceFile(file), file.Close())
}

var inheritedProcessLocks = struct {
	sync.Mutex
	locks map[*processReferenceLock]struct{}
}{locks: map[*processReferenceLock]struct{}{}}

func registerInheritedProcessLocks(locks []*processReferenceLock) {
	inheritedProcessLocks.Lock()
	defer inheritedProcessLocks.Unlock()
	for _, lock := range locks {
		inheritedProcessLocks.locks[lock] = struct{}{}
	}
}

func unregisterInheritedProcessLocks(locks []*processReferenceLock) {
	inheritedProcessLocks.Lock()
	defer inheritedProcessLocks.Unlock()
	for _, lock := range locks {
		delete(inheritedProcessLocks.locks, lock)
	}
}

func appendProcessEnvironment(environment []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, prefix+value)
}

func currentInheritedProcessLocks() []*processReferenceLock {
	inheritedProcessLocks.Lock()
	defer inheritedProcessLocks.Unlock()
	locks := make([]*processReferenceLock, 0, len(inheritedProcessLocks.locks))
	for lock := range inheritedProcessLocks.locks {
		locks = append(locks, lock)
	}
	return locks
}
