package lifecycle

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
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
		_ = os.WriteFile(filepath.Join(dir, "child.pid"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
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
	waitFinalReviewFile(t, filepath.Join(dir, "child-done"))
	references, err = ProcessFileReferences(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(references) != 0 {
		t.Fatalf("released child reference did not converge: %v", references)
	}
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
