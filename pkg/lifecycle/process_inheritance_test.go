package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

const processInheritanceRole = "KUBEVPN_TEST_PROCESS_INHERITANCE_ROLE"

func TestFinalReviewProcessInheritanceHelper(t *testing.T) {
	role := os.Getenv(processInheritanceRole)
	if role == "" {
		return
	}
	dir := os.Getenv("KUBEVPN_TEST_PROCESS_INHERITANCE_DIR")
	path := filepath.Join(dir, "credential")
	switch role {
	case "parent":
		parent := StartProcess(ResourceKey{Kind: KindProcessSession, ID: "alias-parent"}, dir)
		if err := parent.AddFileReference(path); err != nil {
			os.Exit(2)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestFinalReviewProcessInheritanceHelper$")
		child.Env = append(os.Environ(), processInheritanceRole+"=child")
		if err := parent.ApplyToCommand(child); err != nil {
			os.Exit(2)
		}
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		childHandle, identityErr := process.NewProcess(int32(child.Process.Pid))
		if identityErr != nil {
			os.Exit(2)
		}
		childStart, identityErr := childHandle.CreateTime()
		if identityErr != nil {
			os.Exit(2)
		}
		identity, identityErr := json.Marshal(processReferenceRecord{PID: child.Process.Pid, StartTime: childStart})
		if identityErr != nil {
			os.Exit(2)
		}
		identityPath := filepath.Join(dir, "child.pid")
		if identityErr = os.WriteFile(identityPath+".tmp", identity, 0o600); identityErr != nil {
			os.Exit(2)
		}
		if identityErr = os.Rename(identityPath+".tmp", identityPath); identityErr != nil {
			os.Exit(2)
		}
		for {
			time.Sleep(time.Second)
		}
	case "child":
		for {
			if _, err := os.Stat(filepath.Join(dir, "allow-inherit")); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		inherited, err := InheritProcessFileReferences(dir)
		if err != nil || inherited == nil {
			if err != nil {
				_ = os.WriteFile(filepath.Join(dir, "child-error"), []byte(err.Error()), 0o600)
			}
			os.Exit(2)
		}
		if err = os.WriteFile(filepath.Join(dir, "inherited"), nil, 0o600); err != nil {
			os.Exit(2)
		}
		for {
			if _, err = os.Stat(filepath.Join(dir, "release")); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err = inherited.Close(context.Background()); err != nil {
			os.Exit(2)
		}
		_ = os.WriteFile(filepath.Join(dir, "child-done"), nil, 0o600)
		os.Exit(0)
	}
}

func TestFinalReviewChildReferenceSurvivesAliasParentDeath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credential")
	if err := os.WriteFile(path, []byte("credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(os.Args[0], "-test.run=^TestFinalReviewProcessInheritanceHelper$")
	parent.Env = append(os.Environ(),
		processInheritanceRole+"=parent",
		"KUBEVPN_TEST_PROCESS_INHERITANCE_DIR="+dir,
	)
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = parent.Process.Kill()
		_ = os.WriteFile(filepath.Join(dir, "allow-inherit"), nil, 0o600)
		_ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
	})
	waitFinalReviewFile(t, filepath.Join(dir, "child.pid"))
	identity, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	var childIdentity processReferenceRecord
	if err = json.Unmarshal(identity, &childIdentity); err != nil {
		t.Fatal(err)
	}
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = parent.Process.Wait()

	// Force reaping after parent death but before the child is allowed to publish.
	references, err := ProcessFileReferences(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := references[path]; !ok {
		t.Fatalf("early parent death allowed reaping of a live child's credential: %v", references)
	}
	if err = os.WriteFile(filepath.Join(dir, "allow-inherit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFinalReviewFile(t, filepath.Join(dir, "inherited"))
	references, err = ProcessFileReferences(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := references[path]; !ok {
		t.Fatalf("live child lost inherited credential after parent death: %v", references)
	}
	if err = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFinalReviewProcessExit(t, dir, childIdentity)
	references, err = ProcessFileReferences(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(references) != 0 {
		t.Fatalf("released child reference did not converge: %v", references)
	}
}

func waitFinalReviewProcessExit(t *testing.T, dir string, record processReferenceRecord) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		live, err := processReferenceLive(record)
		if err != nil {
			t.Fatal(err)
		}
		if !live {
			if _, err = os.Stat(filepath.Join(dir, "child-done")); err != nil {
				diagnostic, _ := os.ReadFile(filepath.Join(dir, "child-error"))
				t.Fatalf("child exited without completing Close: %v: %s", err, diagnostic)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	diagnostic, _ := os.ReadFile(filepath.Join(dir, "child-error"))
	t.Fatalf("timed out waiting for child process %d to exit: %s", record.PID, diagnostic)
}

func waitFinalReviewFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	diagnostic, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "child-error"))
	t.Fatalf("timed out waiting for %s: %s", path, diagnostic)
}
