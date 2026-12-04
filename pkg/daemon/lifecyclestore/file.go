package lifecyclestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
	"sigs.k8s.io/yaml"
)

type diskState struct {
	SchemaVersion       int
	CurrentConnectionID string
	Resources           []lifecycle.ResourceRecord
	StoreRevision       uint64
}

type FileStore struct {
	mu    sync.RWMutex
	path  string
	state lifecycle.State
}

var renameFile = os.Rename

// fileStoreOperations contains only same-process filesystem seams. Production
// uses os.File directly; focused tests inject each failure boundary.
var fileStoreOperations = struct {
	mkdirAll   func(string, os.FileMode) error
	createTemp func(string, string) (*os.File, error)
	chmod      func(*os.File, os.FileMode) error
	write      func(*os.File, []byte) (int, error)
	sync       func(*os.File) error
	close      func(*os.File) error
}{
	mkdirAll: os.MkdirAll, createTemp: os.CreateTemp,
	chmod: func(f *os.File, mode os.FileMode) error { return f.Chmod(mode) },
	write: func(f *os.File, data []byte) (int, error) { return f.Write(data) },
	sync:  func(f *os.File) error { return f.Sync() },
	close: func(f *os.File) error { return f.Close() },
}

func Open(path string) (*FileStore, error) {
	state, err := Read(path)
	if errors.Is(err, os.ErrNotExist) {
		state = lifecycle.NewState()
	} else if err != nil {
		return nil, err
	}
	return &FileStore{path: path, state: state}, nil
}

func Read(path string) (lifecycle.State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return lifecycle.State{}, err
	}
	if len(data) == 0 {
		return lifecycle.State{}, errors.New("lifecycle store is empty")
	}
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return lifecycle.State{}, err
	}
	var disk diskState
	if err := json.Unmarshal(jsonData, &disk); err != nil {
		return lifecycle.State{}, err
	}
	state := lifecycle.NewState()
	state.SchemaVersion = disk.SchemaVersion
	state.CurrentConnectionID = disk.CurrentConnectionID
	state.StoreRevision = disk.StoreRevision
	for i := range disk.Resources {
		r := disk.Resources[i]
		if _, exists := state.Resources[r.Key]; exists {
			return lifecycle.State{}, fmt.Errorf("duplicate resource %s", r.Key.String())
		}
		state.Resources[r.Key] = &r
	}
	if err := lifecycle.ValidateState(state); err != nil {
		return lifecycle.State{}, err
	}
	return state, nil
}

func (f *FileStore) Snapshot() lifecycle.State {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.state.Clone()
}

func (f *FileStore) Update(fn func(*lifecycle.State) error) error {
	if fn == nil {
		return errors.New("lifecycle store update callback is nil")
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	next := f.state.Clone()
	if err := fn(&next); err != nil {
		return err
	}
	next.StoreRevision = f.state.StoreRevision + 1
	if err := lifecycle.ValidateState(next); err != nil {
		return err
	}
	if err := writeStateFile(f.path, next); err != nil {
		return err
	}
	f.state = next
	return nil
}

func writeStateFile(path string, state lifecycle.State) error {
	disk := diskState{
		SchemaVersion:       state.SchemaVersion,
		CurrentConnectionID: state.CurrentConnectionID,
		StoreRevision:       state.StoreRevision,
	}
	for _, key := range state.SortedKeys() {
		disk.Resources = append(disk.Resources, *state.Resources[key])
	}
	data, err := json.Marshal(disk)
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

func atomicWrite(path string, data []byte) error {
	if err := fileStoreOperations.mkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := fileStoreOperations.createTemp(filepath.Dir(path), ".resources-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	if err := fileStoreOperations.chmod(file, 0600); err != nil {
		file.Close()
		return err
	}
	if _, err := fileStoreOperations.write(file, data); err != nil {
		file.Close()
		return err
	}
	if err := fileStoreOperations.sync(file); err != nil {
		file.Close()
		return err
	}
	if err := fileStoreOperations.close(file); err != nil {
		return err
	}
	return renameFile(temp, path)
}
