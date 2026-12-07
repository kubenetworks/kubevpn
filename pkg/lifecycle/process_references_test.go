package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/process"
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
	recordCount := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".json" {
			recordCount++
		}
	}
	if recordCount != 1 {
		t.Fatalf("process reference records=%d, want one per-process file", recordCount)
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

func TestProcessReferenceHelperProcess(t *testing.T) {
	if os.Getenv("KUBEVPN_PROCESS_REFERENCE_HELPER") == "1" {
		// The parent holds StdinPipe open until it records this process's identity.
		_, _ = os.Stdin.Read(make([]byte, 1))
		os.Exit(0)
	}
}

func TestProcessReferenceLiveExitedChild(t *testing.T) {
	record := runExitedProcessReferenceHelper(t)

	live, err := processReferenceLive(record)
	if err != nil {
		t.Fatalf("exited child identity returned an error: %v", err)
	}
	if live {
		t.Fatalf("exited child identity is live: %+v", record)
	}
}

func TestProcessReferenceNotRunningError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "gopsutil sentinel", err: process.ErrorProcessNotRunning, want: true},
		{name: "missing process", err: os.ErrNotExist, want: true},
		{name: "missing proc stat", err: &os.PathError{Op: "open", Path: "/proc/123/stat", Err: os.ErrNotExist}, want: true},
		{name: "permission denied", err: &os.PathError{Op: "open", Path: "/proc/123/stat", Err: os.ErrPermission}, want: false},
		{name: "malformed identity", err: errors.New("insufficient process identity data"), want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := processReferenceNotRunning(test.err); got != test.want {
				t.Fatalf("processReferenceNotRunning(%v)=%t, want %t", test.err, got, test.want)
			}
		})
	}
}

func TestFinalReviewProcessReferencesValidateIdentityAndLiveness(t *testing.T) {
	dir := t.TempDir()
	activeID := uuid.NewString()
	activePath := filepath.Join(t.TempDir(), "active-config")
	writeFinalReviewProcessReference(t, dir, activeID, os.Getpid(), finalReviewProcessStart(t, os.Getpid()), activePath)

	staleIdentity := runExitedProcessReferenceHelper(t)
	staleID := uuid.NewString()
	stalePath := filepath.Join(t.TempDir(), "stale-config")
	staleRecord := filepath.Join(dir, staleID+".json")
	writeFinalReviewProcessReference(t, dir, staleID, staleIdentity.PID, staleIdentity.StartTime, stalePath)

	references, err := ProcessFileReferences(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := references[activePath]; !ok {
		t.Fatalf("active process reference was reaped: %v", references)
	}
	if _, ok := references[stalePath]; ok {
		t.Fatalf("killed process still protects credentials: %v", references)
	}
	if _, err = os.Lstat(filepath.Join(dir, activeID+".json")); err != nil {
		t.Fatalf("active reference record missing: %v", err)
	}
	if _, err = os.Lstat(staleRecord); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale reference record was not reaped: %v", err)
	}
}

func runExitedProcessReferenceHelper(t *testing.T) processReferenceRecord {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestProcessReferenceHelperProcess$")
	command.Env = append(os.Environ(), "KUBEVPN_PROCESS_REFERENCE_HELPER=1")
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = command.Start(); err != nil {
		_ = stdin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})

	record := processReferenceRecord{PID: command.Process.Pid, StartTime: finalReviewProcessStart(t, command.Process.Pid)}
	if err = stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err = command.Wait(); err != nil {
		t.Fatal(err)
	}
	return record
}

func finalReviewProcessStart(t *testing.T, pid int) int64 {
	t.Helper()
	handle, err := process.NewProcess(int32(pid))
	if err != nil {
		t.Fatal(err)
	}
	start, err := handle.CreateTime()
	if err != nil {
		t.Fatal(err)
	}
	return start
}

func writeFinalReviewProcessReference(t *testing.T, dir string, id string, pid int, start int64, path string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"ID": id, "Paths": []string{path}, "PID": pid, "StartTime": start})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, id+".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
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
