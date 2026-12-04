package lifecycle

import (
	"context"
	"errors"
	"sync"
)

// ProcessSession owns cleanup for resources whose lifetime is one foreground process.
// It does not persist process-scoped resources in the daemon Store.
type ProcessSession struct {
	key      ResourceKey
	mu       sync.Mutex
	closed   bool
	cleanups []func(context.Context) error
}

// StartProcess creates an empty process-scoped cleanup session.
func StartProcess(key ResourceKey) *ProcessSession {
	return &ProcessSession{key: key}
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
	return errors.Join(errs...)
}
