package action

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileAtomically_RenameFailurePreservesPreviousFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	const previous = "previous-complete-state"
	if err := os.WriteFile(path, []byte(previous), 0600); err != nil {
		t.Fatalf("write previous state: %v", err)
	}
	originalRename := renameFile
	renameFile = func(string, string) error { return errors.New("injected rename failure") }
	t.Cleanup(func() { renameFile = originalRename })

	err := writeFileAtomically(path, []byte("partial-new-state"), 0600)
	if err == nil || !strings.Contains(err.Error(), "injected rename failure") {
		t.Fatalf("expected injected rename failure, got %v", err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil || string(data) != previous {
		t.Fatalf("previous state was not preserved: data=%q, err=%v", data, readErr)
	}
	matches, globErr := filepath.Glob(filepath.Join(dir, ".db.tmp-*"))
	if globErr != nil {
		t.Fatalf("find temporary files: %v", globErr)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files remain after failure: %v", matches)
	}
}
