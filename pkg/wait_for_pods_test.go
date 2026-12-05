//go:build !windows

package pkg_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWaitForPodsScript(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "build", "ci", "wait_for_pods.sh")

	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		kubectl := filepath.Join(dir, "kubectl")
		if err = os.WriteFile(kubectl, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("successful wait failed: %v\n%s", err, output)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		dir := t.TempDir()
		kubectl := filepath.Join(dir, "kubectl")
		if err = os.WriteFile(kubectl, []byte("#!/bin/sh\nprintf 'not ready\\n'\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(),
			"PATH="+dir+":"+os.Getenv("PATH"),
			"POD_WAIT_DEADLINE_SECONDS=1",
			"POD_WAIT_INTERVAL_SECONDS=1",
		)
		output, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatal("deadline wait unexpectedly succeeded")
		}
		if !strings.Contains(string(output), "pods did not become ready within 1s") {
			t.Fatalf("missing bounded diagnostic: %s", output)
		}
	})
}
