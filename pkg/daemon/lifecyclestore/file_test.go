package lifecyclestore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestFileStoreAtomicUpdateAndSnapshotIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resources.yaml")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	err = store.Update(func(s *lifecycle.State) error {
		s.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
		s.CurrentConnectionID = "conn-a"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%o", info.Mode().Perm())
	}
	snapshot := store.Snapshot()
	delete(snapshot.Resources, key)
	if store.Snapshot().Resources[key] == nil {
		t.Fatal("snapshot aliases store state")
	}
}

func TestFinalReviewFileStoreRejectsNilCallbackWithoutPublication(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "resources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(nil); err == nil {
		t.Fatal("nil update callback was accepted")
	}
	if got := len(store.Snapshot().Resources); got != 0 {
		t.Fatalf("nil callback published %d resources", got)
	}
}

func TestFileStoreRenameFailureKeepsPreviousState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resources.yaml")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "conn-a"}
	if err := store.Update(func(s *lifecycle.State) error {
		s.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oldDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	oldRename := renameFile
	renameFile = func(string, string) error { return errors.New("injected rename") }
	defer func() { renameFile = oldRename }()
	err = store.Update(func(s *lifecycle.State) error {
		s.CurrentConnectionID = "changed"
		return nil
	})
	if err == nil || store.Snapshot().CurrentConnectionID != "" {
		t.Fatalf("partial update: %v %q", err, store.Snapshot().CurrentConnectionID)
	}
	newDisk, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(newDisk, oldDisk) {
		t.Fatal("rename failure changed on-disk state")
	}
}

func TestFinalReviewFileStoreRejectsCallbackAndValidationWithoutPublication(t *testing.T) {
	callbackErr := errors.New("callback rejected update")
	for _, test := range []struct {
		name   string
		update func(*lifecycle.State) error
	}{
		{name: "callback", update: func(*lifecycle.State) error { return callbackErr }},
		{name: "validation", update: func(state *lifecycle.State) error {
			key := lifecycle.ResourceKey{Kind: lifecycle.KindRoute, ID: "invalid"}
			missing := lifecycle.ResourceKey{Kind: lifecycle.KindDataPlane, ID: "missing"}
			state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Owner: &missing, Phase: lifecycle.PhaseActive}
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := Open(filepath.Join(t.TempDir(), "resources.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			before := store.Snapshot()
			err = store.Update(test.update)
			if err == nil {
				t.Fatal("invalid update was published")
			}
			if test.name == "callback" && !errors.Is(err, callbackErr) {
				t.Fatalf("callback error = %v", err)
			}
			if !reflect.DeepEqual(store.Snapshot(), before) {
				t.Fatal("rejected update changed in-memory state")
			}
			entries, readErr := os.ReadDir(filepath.Dir(store.path))
			if errors.Is(readErr, os.ErrNotExist) {
				readErr = nil
			}
			if readErr != nil || len(entries) != 0 {
				t.Fatalf("rejected update published files: %v, %v", entries, readErr)
			}
		})
	}
}

func TestFinalReviewFileStoreWriteBoundariesNeverPublishFailure(t *testing.T) {
	for _, boundary := range []string{"mkdir", "create", "chmod", "write", "sync", "close", "rename"} {
		t.Run(boundary, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "resources.yaml")
			store, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "existing"}
			if err = store.Update(func(state *lifecycle.State) error {
				state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			beforeState := store.Snapshot()
			beforeDisk, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			fault := errors.New("injected " + boundary + " failure")
			defaults := fileStoreOperations
			operations := defaults
			oldRename := renameFile
			switch boundary {
			case "mkdir":
				operations.mkdirAll = func(string, os.FileMode) error { return fault }
			case "create":
				operations.createTemp = func(string, string) (*os.File, error) { return nil, fault }
			case "chmod":
				operations.chmod = func(*os.File, os.FileMode) error { return fault }
			case "write":
				operations.write = func(*os.File, []byte) (int, error) { return 0, fault }
			case "sync":
				operations.sync = func(*os.File) error { return fault }
			case "close":
				operations.close = func(file *os.File) error { return errors.Join(file.Close(), fault) }
			case "rename":
				renameFile = func(string, string) error { return fault }
			}
			fileStoreOperations = operations
			t.Cleanup(func() { fileStoreOperations = defaults; renameFile = oldRename })
			err = store.Update(func(state *lifecycle.State) error {
				state.CurrentConnectionID = key.ID
				return nil
			})
			fileStoreOperations = defaults
			renameFile = oldRename
			if !errors.Is(err, fault) {
				t.Fatalf("%s error = %v, want injected cause", boundary, err)
			}
			if !reflect.DeepEqual(store.Snapshot(), beforeState) {
				t.Fatalf("%s failure changed in-memory state", boundary)
			}
			afterDisk, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(afterDisk, beforeDisk) {
				t.Fatalf("%s failure changed disk state: %v", boundary, readErr)
			}
		})
	}
}

func TestFinalReviewFileStoreOutputIsDeterministic(t *testing.T) {
	state := lifecycle.NewState()
	for _, id := range []string{"z-last", "a-first"} {
		key := lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: id}
		state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive}
	}
	first := filepath.Join(t.TempDir(), "first.yaml")
	second := filepath.Join(t.TempDir(), "second.yaml")
	if err := writeStateFile(first, state); err != nil {
		t.Fatal(err)
	}
	if err := writeStateFile(second, state); err != nil {
		t.Fatal(err)
	}
	firstBytes, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	secondBytes, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatalf("same state produced different output:\n%s\n%s", firstBytes, secondBytes)
	}
}
