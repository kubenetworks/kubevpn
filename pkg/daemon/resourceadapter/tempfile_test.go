package resourceadapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wencaiwulue/kubevpn/v2/pkg/daemon/lifecyclestore"
	"github.com/wencaiwulue/kubevpn/v2/pkg/lifecycle"
)

func TestTempFileReaperHonorsReferencesAndAge(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	referenced := writeReaperTempFile(t, dir, "referenced", now.Add(-48*time.Hour))
	fresh := writeReaperTempFile(t, dir, "fresh", now.Add(-time.Hour))
	stale := writeReaperTempFile(t, dir, "stale", now.Add(-48*time.Hour))
	reaper := TempFileReaper{Dir: dir, References: map[string]struct{}{referenced: {}}, MaxAge: 24 * time.Hour}

	if err := reaper.Sweep(context.Background(), now, false); err != nil {
		t.Fatal(err)
	}
	assertReaperFileExists(t, referenced)
	assertReaperFileExists(t, fresh)
	assertReaperFileMissing(t, stale)

	if err := reaper.Sweep(context.Background(), now, true); err != nil {
		t.Fatal(err)
	}
	assertReaperFileExists(t, referenced)
	assertReaperFileMissing(t, fresh)
}

func TestTempFileReaperSkipsSymlinksAndSubdirectories(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	stale := now.Add(-48 * time.Hour)
	nestedDir := filepath.Join(dir, "nested")
	if err := os.Mkdir(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nested := writeReaperTempFile(t, nestedDir, "nested-config", stale)
	target := writeReaperTempFile(t, t.TempDir(), "external-target", stale)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	reaper := TempFileReaper{Dir: dir, MaxAge: 24 * time.Hour}
	if err := reaper.Sweep(context.Background(), now, true); err != nil {
		t.Fatal(err)
	}
	assertReaperFileExists(t, nested)
	assertReaperFileExists(t, target)
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink was removed: %v", err)
	}
}

func TestTempFileReferencesComeFromLivePayloads(t *testing.T) {
	dir := t.TempDir()
	connectionPath := filepath.Join(dir, "connection")
	tempPath := filepath.Join(dir, "temp")
	processPath := filepath.Join(dir, "process")
	removedPath := filepath.Join(dir, "removed")
	connectionPayload, err := json.Marshal(lifecyclestore.ConnectionPayload{OriginKubeconfigPath: connectionPath})
	if err != nil {
		t.Fatal(err)
	}
	tempPayload, err := json.Marshal(struct {
		Path string `json:"Path"`
	}{Path: tempPath})
	if err != nil {
		t.Fatal(err)
	}
	state := lifecycle.NewState()
	for _, record := range []*lifecycle.ResourceRecord{
		{Key: lifecycle.ResourceKey{Kind: lifecycle.KindConnection, ID: "live"}, Phase: lifecycle.PhaseCleanupPending, DomainRef: lifecycle.DomainRef{Payload: connectionPayload}},
		{Key: lifecycle.ResourceKey{Kind: lifecycle.KindTempKubeconfig, ID: "temp"}, Phase: lifecycle.PhaseActive, DomainRef: lifecycle.DomainRef{Payload: tempPayload}},
		{Key: lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "process"}, Phase: lifecycle.PhaseActive, ObjectRef: lifecycle.ObjectRef{Path: processPath}},
		{Key: lifecycle.ResourceKey{Kind: lifecycle.KindTempKubeconfig, ID: "removed"}, Phase: lifecycle.PhaseRemoved, ObjectRef: lifecycle.ObjectRef{Path: removedPath}},
	} {
		state.Resources[record.Key] = record
	}

	references, err := TempFileReferences(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{connectionPath, tempPath, processPath} {
		if _, ok := references[filepath.Clean(path)]; !ok {
			t.Errorf("live path %q is not referenced: %v", path, references)
		}
	}
	if _, ok := references[filepath.Clean(removedPath)]; ok {
		t.Errorf("removed path %q is still referenced", removedPath)
	}
}

func TestTempFileReferencesRejectMalformedLivePayload(t *testing.T) {
	state := lifecycle.NewState()
	key := lifecycle.ResourceKey{Kind: lifecycle.KindTempKubeconfig, ID: "broken"}
	state.Resources[key] = &lifecycle.ResourceRecord{Key: key, Phase: lifecycle.PhaseActive, DomainRef: lifecycle.DomainRef{Payload: json.RawMessage("{")}}

	_, err := TempFileReferences(state)
	if err == nil {
		t.Fatal("malformed live payload must fail closed")
	}
}

func TestTempFileReferencesReadLiveProcessFiles(t *testing.T) {
	dir := t.TempDir()
	processDir := t.TempDir()
	path := filepath.Join(dir, "alias-config")
	session := lifecycle.StartProcess(lifecycle.ResourceKey{Kind: lifecycle.KindProcessSession, ID: "alias"}, processDir)
	if err := session.AddFileReference(path); err != nil {
		t.Fatal(err)
	}

	references, err := TempFileReferences(lifecycle.NewState(), processDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := references[filepath.Clean(path)]; !ok {
		t.Fatalf("live process file is not referenced: %v", references)
	}
	if err = session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	references, err = TempFileReferences(lifecycle.NewState(), processDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := references[filepath.Clean(path)]; ok {
		t.Fatal("closed process file reference was not released")
	}
}

func TestTempFileReaperMissingDirectoryIsSuccess(t *testing.T) {
	reaper := TempFileReaper{Dir: filepath.Join(t.TempDir(), "missing"), MaxAge: 24 * time.Hour}
	if err := reaper.Sweep(context.Background(), time.Now(), false); err != nil {
		t.Fatalf("missing directory must be ignored: %v", err)
	}
}

func writeReaperTempFile(t *testing.T, dir, name string, modified time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertReaperFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func assertReaperFileMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed: %v", path, err)
	}
}
