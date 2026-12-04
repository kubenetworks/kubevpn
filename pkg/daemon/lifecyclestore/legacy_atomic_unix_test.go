//go:build !windows

package lifecyclestore

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFinalReviewLegacyBackupPublishesOnlyAfterCompleteCopy(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.fifo")
	if err := syscall.Mkfifo(source, 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "legacy.v1.backup")
	done := make(chan error, 1)
	go func() { done <- copyPrivateFile(source, destination) }()
	writer, err := os.OpenFile(source, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	publishedEarly := false
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(destination); statErr == nil {
			publishedEarly = true
			break
		} else if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal(statErr)
		}
		time.Sleep(time.Millisecond)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if publishedEarly {
		t.Fatal("legacy backup destination was visible before the source copy completed")
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "partial" {
		t.Fatalf("backup content = %q", content)
	}
}

func TestFinalReviewLegacyBackupPreservesPartialExistingBackup(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "resources.yaml")
	destination := source + ".v1.backup"
	if err := os.WriteFile(source, []byte("complete source"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("partial old backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyPrivateFile(source, destination); err == nil {
		t.Fatal("mismatched existing backup was unexpectedly accepted")
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "partial old backup" {
		t.Fatalf("existing partial backup was overwritten: %q", content)
	}
}
