//go:build windows

package lifecycle

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWindowsUnlockIsIdempotentWithoutHidingOtherErrors(t *testing.T) {
	file, err := os.OpenFile(filepath.Join(t.TempDir(), "reference.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err = lockProcessReferenceFile(file); err != nil {
		t.Fatal(err)
	}
	if err = unlockProcessReferenceFile(file); err != nil {
		t.Fatal(err)
	}
	if err = unlockProcessReferenceFile(file); err != nil {
		t.Fatalf("second unlock returned ERROR_NOT_LOCKED: %v", err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	if err = unlockProcessReferenceFile(file); err == nil {
		t.Fatal("closed-handle unlock error was hidden")
	}
}

func TestWindowsParticipantHelper(t *testing.T) {
	if os.Getenv("KUBEVPN_TEST_WINDOWS_PARTICIPANT") != "1" {
		return
	}
	_, _ = io.ReadAll(os.Stdin)
}

func TestWindowsProcessParticipantSnapshotFindsLiveChild(t *testing.T) {
	stdinReader, stdinWriter := io.Pipe()
	child := exec.Command(os.Args[0], "-test.run=^TestWindowsParticipantHelper$")
	child.Env = append(os.Environ(), "KUBEVPN_TEST_WINDOWS_PARTICIPANT=1")
	child.Stdin = stdinReader
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid, start, err := currentProcessReferenceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	record := processReferenceRecord{PID: pid, StartTime: start}
	live, err := processHasLiveParticipant(record)
	if err != nil || !live {
		t.Fatalf("live child was not found in process snapshot: live=%t err=%v", live, err)
	}
	_ = stdinWriter.Close()
	if err = child.Wait(); err != nil {
		t.Fatal(err)
	}
	live, err = processHasLiveParticipant(record)
	if err != nil || live {
		t.Fatalf("exited child remained a live participant: live=%t err=%v", live, err)
	}
}
