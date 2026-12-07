package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/process"
)

// processReferenceRecord is deliberately file-backed rather than part of the
// daemon Store. One private record tracks all files for one foreground process.
type processReferenceRecord struct {
	ID        string   `json:"ID"`
	Paths     []string `json:"Paths"`
	PID       int      `json:"PID"`
	StartTime int64    `json:"StartTime"`
}

// ProcessFileReferences reads live foreground-process reference records. Missing
// directories and records removed by a concurrent Close are success; malformed
// records fail closed so their paths cannot be treated as unreferenced.
func ProcessFileReferences(dir string) (map[string]struct{}, error) {
	references := map[string]struct{}{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return references, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read process reference directory: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(dir, name)
		info, statErr := os.Lstat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			errs = append(errs, fmt.Errorf("inspect process reference %s: %w", path, statErr))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, readErr := os.ReadFile(path)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			errs = append(errs, fmt.Errorf("read process reference %s: %w", path, readErr))
			continue
		}
		var record processReferenceRecord
		if unmarshalErr := json.Unmarshal(data, &record); unmarshalErr != nil {
			errs = append(errs, fmt.Errorf("decode process reference %s: %w", path, unmarshalErr))
			continue
		}
		if record.ID == "" || record.ID+".json" != name {
			errs = append(errs, fmt.Errorf("decode process reference %s: mismatched process identity", path))
			continue
		}
		live, liveErr := processReferenceLive(record)
		if !live && liveErr == nil {
			var held bool
			held, liveErr = processReferenceLockHeld(path)
			if held {
				live = true
			}
		}
		if !live && liveErr == nil {
			live, liveErr = processHasLiveParticipant(record)
		}
		if liveErr != nil {
			// Identity or lock uncertainty must preserve both the record and paths.
			live = true
			errs = append(errs, fmt.Errorf("validate process reference %s: %w", path, liveErr))
		}
		if !live {
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("reap process reference %s: %w", path, removeErr))
			} else {
				_ = os.Remove(strings.TrimSuffix(path, ".json") + ".lock")
			}
			continue
		}
		for _, referencedPath := range record.Paths {
			if referencedPath != "" {
				references[filepath.Clean(referencedPath)] = struct{}{}
			}
		}
	}
	return references, errors.Join(errs...)
}

func processReferenceNotRunning(err error) bool {
	return errors.Is(err, process.ErrorProcessNotRunning) || errors.Is(err, os.ErrNotExist) || processReferencePlatformNotRunning(err)
}

func processReferenceLive(record processReferenceRecord) (bool, error) {
	if record.PID <= 0 || record.StartTime <= 0 {
		return false, errors.New("missing process PID or start time")
	}
	handle, err := process.NewProcess(int32(record.PID))
	if processReferenceNotRunning(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	running, err := handle.IsRunning()
	if processReferenceNotRunning(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !running {
		return false, nil
	}
	start, err := handle.CreateTime()
	if processReferenceNotRunning(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return start == record.StartTime, nil
}

func currentProcessReferenceIdentity() (int, int64, error) {
	pid := os.Getpid()
	handle, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, 0, err
	}
	start, err := handle.CreateTime()
	if err != nil {
		return 0, 0, err
	}
	return pid, start, nil
}

// InheritProcessFileReferences creates a child-owned copy of the validated
// foreground reference whose PID is this process's actual parent. A parent that
// has already exited is safe to inherit from because the original record carries
// its start-time identity; live PID reuse can only add protection, never remove it.
const processReferenceDirectoryEnvironment = "KUBEVPN_PROCESS_REFERENCE_DIRECTORY"

func InheritProcessFileReferences(referenceDir string) (*ProcessSession, error) {
	raw := os.Getenv(processReferenceLockEnvironment)
	if raw == "" {
		return nil, nil
	}
	if inheritedDir := os.Getenv(processReferenceDirectoryEnvironment); inheritedDir == "" || filepath.Clean(inheritedDir) != filepath.Clean(referenceDir) {
		return nil, errors.New("inherited process reference directory is missing or inconsistent")
	}
	var locks []*processReferenceLock
	var inherited []string
	closeLocks := func() {
		for _, lock := range locks {
			_ = lock.close(false)
		}
	}
	for _, descriptor := range strings.Split(raw, ";") {
		parts := strings.Split(descriptor, "=")
		if len(parts) != 4 || uuid.Validate(parts[0]) != nil {
			closeLocks()
			return nil, errors.New("invalid inherited process reference descriptor")
		}
		id := parts[0]
		fd, parseErr := strconv.Atoi(parts[1])
		pid, pidErr := strconv.Atoi(parts[2])
		start, startErr := strconv.ParseInt(parts[3], 10, 64)
		if parseErr != nil || pidErr != nil || startErr != nil || fd <= 0 || pid <= 0 || start <= 0 {
			closeLocks()
			return nil, errors.New("invalid inherited process reference identity or handle")
		}
		lock := &processReferenceLock{id: id, path: filepath.Join(referenceDir, id+".lock"), pid: pid, startTime: start, unlockOnClose: inheritedProcessLockUnlockOnClose()}
		lock.file = os.NewFile(uintptr(fd), lock.path)
		if lock.file == nil {
			closeLocks()
			return nil, errors.New("inherited process reference handle is unavailable")
		}
		inheritedInfo, inheritedErr := lock.file.Stat()
		lockInfo, lockErr := os.Stat(lock.path)
		if inheritedErr != nil || lockErr != nil || !os.SameFile(inheritedInfo, lockInfo) {
			_ = lock.close(false)
			closeLocks()
			return nil, errors.New("inherited descriptor does not identify the process reference lock")
		}
		locks = append(locks, lock)

		recordPath := filepath.Join(referenceDir, id+".json")
		data, readErr := os.ReadFile(recordPath)
		if readErr != nil {
			closeLocks()
			return nil, fmt.Errorf("read inherited process reference: %w", readErr)
		}
		var record processReferenceRecord
		if err := json.Unmarshal(data, &record); err != nil {
			closeLocks()
			return nil, fmt.Errorf("decode inherited process reference: %w", err)
		}
		if record.ID != id || record.PID != pid || record.StartTime != start {
			closeLocks()
			return nil, errors.New("inherited process identity does not match the alias parent")
		}
		if _, err := processReferenceLive(record); err != nil {
			closeLocks()
			return nil, fmt.Errorf("validate inherited process identity: %w", err)
		}
		inherited = append(inherited, record.Paths...)
	}
	if len(locks) == 0 {
		return nil, nil
	}
	child := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "inherited-alias-child"}, referenceDir)
	child.inherited = locks
	registerInheritedProcessLocks(locks)
	seen := map[string]struct{}{}
	for _, path := range inherited {
		path = filepath.Clean(path)
		if path == "." {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		if err := child.AddFileReference(path); err != nil {
			_ = child.Close(context.Background())
			return nil, fmt.Errorf("inherit process file reference: %w", err)
		}
	}
	return child, nil
}

func writeProcessReferenceRecord(path string, record processReferenceRecord) (err error) {
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create process reference directory: %w", err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode process reference: %w", err)
	}
	file, err := os.CreateTemp(dir, ".process-reference-*")
	if err != nil {
		return fmt.Errorf("create process reference: %w", err)
	}
	tempPath := file.Name()
	defer func() {
		_ = file.Close()
		_ = os.Remove(tempPath)
	}()
	if err = file.Chmod(0o600); err != nil {
		return fmt.Errorf("secure process reference: %w", err)
	}
	if _, err = file.Write(data); err != nil {
		return fmt.Errorf("write process reference: %w", err)
	}
	if err = file.Sync(); err != nil {
		return fmt.Errorf("sync process reference: %w", err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close process reference: %w", err)
	}
	if err = os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish process reference: %w", err)
	}
	return nil
}
