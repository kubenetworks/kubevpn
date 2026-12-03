package lifecyclestore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%o", info.Mode().Perm())
	}
	snapshot := store.Snapshot()
	delete(snapshot.Resources, key)
	if store.Snapshot().Resources[key] == nil {
		t.Fatal("snapshot aliases store state")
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
