package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
		if liveErr != nil {
			errs = append(errs, fmt.Errorf("validate process reference %s: %w", path, liveErr))
		}
		if !live {
			if liveErr == nil {
				if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					errs = append(errs, fmt.Errorf("reap process reference %s: %w", path, removeErr))
				}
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

func processReferenceLive(record processReferenceRecord) (bool, error) {
	if record.PID <= 0 || record.StartTime <= 0 {
		return false, errors.New("missing process PID or start time")
	}
	handle, err := process.NewProcess(int32(record.PID))
	if errors.Is(err, process.ErrorProcessNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	running, err := handle.IsRunning()
	if errors.Is(err, process.ErrorProcessNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !running {
		return false, nil
	}
	start, err := handle.CreateTime()
	if errors.Is(err, process.ErrorProcessNotRunning) {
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
