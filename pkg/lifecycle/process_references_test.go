package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
)

func TestProcessSessionFileReferencesAreAtomicPrivateAndReleased(t *testing.T) {
	dir := t.TempDir()
	session := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "alias"}, dir)
	first := filepath.Join(t.TempDir(), "first-config")
	second := filepath.Join(t.TempDir(), "second-config")

	if err := session.AddFileReference(first); err != nil {
		t.Fatal(err)
	}
	assertProcessReferencePaths(t, dir, first)
	if err := session.AddFileReference(second); err != nil {
		t.Fatal(err)
	}
	if err := session.AddFileReference(second); err != nil {
		t.Fatal(err)
	}
	assertProcessReferencePaths(t, dir, first, second)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("process reference files=%d, want one per-process file", len(entries))
	}
	name := entries[0].Name()
	if id, parseErr := uuid.Parse(name[:len(name)-len(".json")]); parseErr != nil || id == uuid.Nil {
		t.Fatalf("reference filename %q is not a UUID", name)
	}
	info, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("reference mode=%o, want 600", got)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	var record processReferenceRecord
	if err = json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.ID == "" || len(record.Paths) != 2 {
		t.Fatalf("reference record=%+v, want two paths", record)
	}

	if err = session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertProcessReferencePaths(t, dir)
	if _, err = os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("process reference survived Close: %v", err)
	}
	if err = session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestProcessSessionReferenceSurvivesCleanupUntilCloseFinishes(t *testing.T) {
	dir := t.TempDir()
	session := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "cleanup-order"}, dir)
	path := filepath.Join(t.TempDir(), "config")
	if err := session.AddFileReference(path); err != nil {
		t.Fatal(err)
	}
	if err := session.AddCleanup(func(context.Context) error {
		assertProcessReferencePaths(t, dir, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertProcessReferencePaths(t, dir)
}

func assertProcessReferencePaths(t *testing.T, dir string, paths ...string) {
	t.Helper()
	references, err := ProcessFileReferences(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(references) != len(paths) {
		t.Fatalf("references=%v, want %v", references, paths)
	}
	for _, path := range paths {
		if _, ok := references[filepath.Clean(path)]; !ok {
			t.Errorf("path %q is not referenced: %v", path, references)
		}
	}
}
