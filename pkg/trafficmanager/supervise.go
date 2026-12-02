package trafficmanager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
)

type componentRunner struct {
	name Component
	run  func(context.Context) error
}

func supervise(ctx context.Context, logger *log.Entry, components []componentRunner, h *componentHealth, timeout time.Duration) error {
	g, groupCtx := errgroup.WithContext(ctx)
	stopping := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			h.NotServing()
			close(stopping)
		})
	}
	stopAfterFunc := context.AfterFunc(ctx, stop)
	defer stopAfterFunc()
	for _, component := range components {
		component := component
		g.Go(func() error {
			defer stop()
			err := component.run(groupCtx)
			if groupCtx.Err() != nil && (err == nil || errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) || errors.Is(err, grpc.ErrServerStopped)) {
				return nil
			}
			if err == nil {
				return fmt.Errorf("%s server exited unexpectedly", component.name)
			}
			return fmt.Errorf("%s server: %w", component.name, err)
		})
	}
	done := make(chan error, 1)
	go func() { done <- g.Wait() }()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			return nil
		}
		return err
	case <-stopping:
	}
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			return nil
		}
		return err
	case <-timer.C:
		logger.Errorf("traffic manager shutdown timed out: %v", context.DeadlineExceeded)
		return fmt.Errorf("traffic manager shutdown: %w", context.DeadlineExceeded)
	}
}
