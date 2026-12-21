// Package supervisor keeps long-running background services alive: a service
// that panics or returns an error is logged (with stack) and restarted with
// exponential backoff until its context is cancelled.
package supervisor

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/goydb/goydb/pkg/port"
)

// Service is a long-running process. Serve blocks until ctx is cancelled
// (returning nil or ctx.Err()) or until it fails.
type Service interface {
	Serve(ctx context.Context) error
}

// ServiceFunc adapts a function to Service.
type ServiceFunc func(ctx context.Context) error

func (f ServiceFunc) Serve(ctx context.Context) error { return f(ctx) }

const (
	minBackoff = 500 * time.Millisecond
	maxBackoff = 30 * time.Second
	// a run lasting this long resets the backoff
	healthyAfter = time.Minute
)

// Supervise runs svc until ctx is done, restarting it after every failure or
// panic. Note: only Go panics are recoverable; fatal runtime faults (e.g.
// SIGSEGV on unmapped memory) still terminate the process.
func Supervise(ctx context.Context, logger port.Logger, name string, svc Service) {
	backoff := minBackoff
	for ctx.Err() == nil {
		start := time.Now()
		err := serve(ctx, logger, name, svc)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Errorf(ctx, "service failed, restarting", "service", name, "error", err, "backoff", backoff.String())
		} else {
			logger.Warnf(ctx, "service exited unexpectedly, restarting", "service", name, "backoff", backoff.String())
		}
		if time.Since(start) > healthyAfter {
			backoff = minBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func serve(ctx context.Context, logger port.Logger, name string, svc Service) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.Errorf(ctx, "service panicked", "service", name, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return svc.Serve(ctx)
}

// Go starts Supervise in a new goroutine.
func Go(ctx context.Context, logger port.Logger, name string, svc Service) {
	go Supervise(ctx, logger, name, svc)
}
