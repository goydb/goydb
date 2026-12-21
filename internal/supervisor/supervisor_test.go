package supervisor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

type nopLogger struct{}

func (nopLogger) Debugf(context.Context, string, ...interface{}) {}
func (nopLogger) Infof(context.Context, string, ...interface{})  {}
func (nopLogger) Warnf(context.Context, string, ...interface{})  {}
func (nopLogger) Errorf(context.Context, string, ...interface{}) {}
func (l nopLogger) With(...interface{}) port.Logger              { return l }
func (nopLogger) Level() model.LogLevel                          { var l model.LogLevel; return l }
func (nopLogger) SetLevel(model.LogLevel) {}

func TestRestartsAfterPanicAndError(t *testing.T) {
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Supervise(ctx, nopLogger{}, "t", ServiceFunc(func(ctx context.Context) error {
			switch n.Add(1) {
			case 1:
				panic("boom")
			case 2:
				return errors.New("fail")
			}
			cancel()
			return nil
		}))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not finish")
	}
	if n.Load() != 3 {
		t.Fatalf("want 3 runs, got %d", n.Load())
	}
}
