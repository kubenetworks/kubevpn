package resourceadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/config"
	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

// TempFileReaper removes unreferenced regular files directly in Dir. Startup
// uses the age limit; quit can force removal of every unreferenced file.
type TempFileReaper struct {
	Dir        string
	References map[string]struct{}
	MaxAge     time.Duration
}

// Sweep never follows symlinks or recursively removes directories. A file that
// disappears during the sweep is already cleaned; all other failures are joined.
func (r TempFileReaper) Sweep(ctx context.Context, now time.Time, forceUnreferenced bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(r.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read temporary directory: %w", err)
	}

	var errs []error
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		path := filepath.Join(r.Dir, entry.Name())
		info, statErr := os.Lstat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			errs = append(errs, fmt.Errorf("inspect temporary file %s: %w", path, statErr))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if _, referenced := r.References[filepath.Clean(path)]; referenced {
			continue
		}
		if !forceUnreferenced && now.Sub(info.ModTime()) < r.MaxAge {
			continue
		}
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove temporary file %s: %w", path, removeErr))
		}
	}
	return errors.Join(errs...)
}

// TempFileReferences collects paths owned by live lifecycle records. Malformed
// payloads fail closed so a missing reference cannot authorize deletion.
func TempFileReferences(state lifecycle.State, processReferenceDir ...string) (map[string]struct{}, error) {
	references := map[string]struct{}{}
	var errs []error
	add := func(path string) {
		if path != "" {
			references[filepath.Clean(path)] = struct{}{}
		}
	}
	referenceDir := config.GetProcessReferencePath()
	if len(processReferenceDir) != 0 {
		referenceDir = processReferenceDir[0]
	}
	processReferences, err := lifecycle.ProcessFileReferences(referenceDir)
	if err != nil {
		errs = append(errs, err)
	}
	for path := range processReferences {
		add(path)
	}
	for _, key := range state.SortedKeys() {
		record := state.Resources[key]
		if record == nil || record.Phase == lifecycle.PhaseRemoved {
			continue
		}
		switch key.Kind {
		case lifecycle.KindConnection:
			add(record.ObjectRef.Path)
			if len(record.DomainRef.Payload) == 0 {
				continue
			}
			var payload lifecyclestore.ConnectionPayload
			if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
				errs = append(errs, fmt.Errorf("decode connection temporary-file references %s: %w", key.String(), err))
				continue
			}
			add(payload.OriginKubeconfigPath)
		case lifecycle.KindTempKubeconfig, lifecycle.KindProcessSession:
			add(record.ObjectRef.Path)
			if len(record.DomainRef.Payload) == 0 {
				continue
			}
			var payload struct {
				Path string `json:"Path"`
			}
			if err := json.Unmarshal(record.DomainRef.Payload, &payload); err != nil {
				errs = append(errs, fmt.Errorf("decode temporary-file reference %s: %w", key.String(), err))
				continue
			}
			add(payload.Path)
		}
	}
	return references, errors.Join(errs...)
}
