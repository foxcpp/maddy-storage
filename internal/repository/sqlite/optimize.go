package sqlite

import (
	"context"
	"time"

	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

// periodicOptimize runs a maintenance function on a timer until stopped.
//
// A nil pointer is safe to use: stop does nothing. This lets DB carry the
// handle without a nil check at every Close.
type periodicOptimize struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// startPeriodicOptimize runs fn every period in a background goroutine that
// exits when the returned handle is stopped.
//
// The first run is left to the caller, which already runs the same maintenance
// once while opening the database; this only covers the recurring case.
func startPeriodicOptimize(period time.Duration, fn func(context.Context) error) *periodicOptimize {
	ctx, cancel := context.WithCancel(context.Background())
	p := &periodicOptimize{cancel: cancel, done: make(chan struct{})}

	go func() {
		defer close(p.done)

		ticker := time.NewTicker(period)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := fn(ctx); err != nil && ctx.Err() == nil {
					contextlib.Logger(ctx).Warn("periodic PRAGMA optimize failed", zap.Error(err))
				}
			}
		}
	}()

	return p
}

// stop terminates the goroutine and waits for it to exit, so that Close cannot
// race with an in-flight "PRAGMA optimize" against a closing *sql.DB.
func (p *periodicOptimize) stop() {
	if p == nil || p.cancel == nil {
		return
	}
	p.cancel()
	<-p.done
	p.cancel = nil
}
