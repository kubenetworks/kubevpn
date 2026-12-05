package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// ProcessSession owns cleanup for resources whose lifetime is one foreground process.
// It does not persist process-scoped resources in the daemon Store.
type ProcessSession struct {
	key           ResourceKey
	referenceID   string
	referencePath string
	references    []string
	processID     int
	processStart  int64
	identityErr   error
	lock          *processReferenceLock
	lockErr       error
	inherited     []*processReferenceLock
	mu            sync.Mutex
	closed        bool
	cleanups      []func(context.Context) error
}

// StartProcess creates an empty process-scoped cleanup session. When a reference
// directory is supplied, file references are published there instead of the Store.
func StartProcess(key ResourceKey, referenceDir ...string) *ProcessSession {
	session := &ProcessSession{key: key}
	session.processID, session.processStart, session.identityErr = currentProcessReferenceIdentity()
	if len(referenceDir) != 0 && referenceDir[0] != "" {
		session.referenceID = uuid.NewString()
		session.referencePath = filepath.Join(referenceDir[0], session.referenceID+".json")
		session.lock, session.lockErr = acquireProcessReferenceLock(referenceDir[0], session.referenceID, session.processID, session.processStart)
	}
	return session
}

// ApplyToCommand configures inherited execution-participant locks. The lock file
// descriptor/handle is transferred atomically with process creation, so parent
// death cannot open a gap before the child publishes its own reference.
func (p *ProcessSession) ApplyToCommand(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("child command is nil")
	}
	if p.lockErr != nil {
		return p.lockErr
	}
	locks := currentInheritedProcessLocks()
	if p.lock != nil {
		locks = append(locks, p.lock)
	}
	if len(locks) == 0 {
		return nil
	}
	environment := cmd.Env
	if environment == nil {
		environment = os.Environ()
	}
	var descriptors []string
	for _, lock := range locks {
		descriptor, err := addInheritedProcessLock(cmd, lock.file)
		if err != nil {
			return fmt.Errorf("inherit process reference lock: %w", err)
		}
		descriptors = append(descriptors, fmt.Sprintf("%s=%s=%d=%d", lock.id, descriptor, lock.pid, lock.startTime))
	}
	environment = appendProcessEnvironment(environment, processReferenceLockEnvironment, strings.Join(descriptors, ";"))
	cmd.Env = appendProcessEnvironment(environment, processReferenceDirectoryEnvironment, filepath.Dir(locks[0].path))
	return nil
}

// AddCleanup registers fn to run in reverse registration order during Close.
// If the session is already closed, fn runs immediately with a fresh context so
// a concurrently acquired resource is never silently leaked.
func (p *ProcessSession) AddCleanup(fn func(context.Context) error) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return fn(context.Background())
	}
	p.cleanups = append(p.cleanups, fn)
	p.mu.Unlock()
	return nil
}

// AddFileReference publishes an intended or existing file path before a reaper
// can consider it unreferenced. Updates are atomically renamed as one 0600 record.
func (p *ProcessSession) AddFileReference(path string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("process session is closed")
	}
	if p.referencePath == "" {
		return errors.New("process reference directory is not configured")
	}
	path = filepath.Clean(path)
	if path == "." {
		return errors.New("process file reference path is empty")
	}
	if slices.Contains(p.references, path) {
		return nil
	}
	next := append(slices.Clone(p.references), path)
	if p.identityErr != nil {
		return fmt.Errorf("identify process reference owner: %w", p.identityErr)
	}
	if p.lockErr != nil {
		return fmt.Errorf("lock process reference owner: %w", p.lockErr)
	}
	record := processReferenceRecord{ID: p.referenceID, Paths: next, PID: p.processID, StartTime: p.processStart}
	if err := writeProcessReferenceRecord(p.referencePath, record); err != nil {
		return err
	}
	p.references = next
	return nil
}

// Close runs every registered cleanup once in reverse registration order and
// joins all cleanup errors. Later calls are no-ops.
func (p *ProcessSession) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	cleanups := append([]func(context.Context) error(nil), p.cleanups...)
	p.cleanups = nil
	p.mu.Unlock()

	var errs []error
	for i := len(cleanups) - 1; i >= 0; i-- {
		if err := cleanups[i](ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if p.referencePath != "" {
		if err := os.Remove(p.referencePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove process reference: %w", err))
		}
	}
	if p.lock != nil {
		errs = append(errs, p.lock.close(true))
	}
	if len(p.inherited) != 0 {
		unregisterInheritedProcessLocks(p.inherited)
		for _, lock := range p.inherited {
			errs = append(errs, lock.close(false))
		}
		p.inherited = nil
	}
	return errors.Join(errs...)
}
