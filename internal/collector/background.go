package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// staleIntervals is the number of intervals without success after which old
	// gauges go away.
	staleIntervals = 3
	// maxStartDelay limits the random wait before the first pass.
	maxStartDelay = 5 * time.Second
)

// Background is a collector that gets its data on a timer. Its Collect gives the
// data of the earlier passes.
type Background interface {
	prometheus.Collector
	// Name is the value of the "collector" label.
	Name() string
	// Interval is the time between the starts of two passes.
	Interval() time.Duration
	// Pass gets the data. RunBackground never calls it two times at once.
	Pass(ctx context.Context) error
}

// StartDelay gives a random wait before the first pass, so that all collectors
// and all exporters do not ask Forgejo at the same moment.
func StartDelay(interval time.Duration) time.Duration {
	limit := min(interval/4, maxStartDelay)
	if limit <= 0 {
		return 0
	}
	return rand.N(limit) //nolint:gosec // Jitter needs no secure random numbers.
}

// RunBackground runs a pass of each collector on its timer and records the
// results in status. It returns after ctx ends and all passes end.
func RunBackground(
	ctx context.Context, logger *slog.Logger, status *Status,
	startDelay func(time.Duration) time.Duration, collectors ...Background,
) {
	var wg sync.WaitGroup
	for _, c := range collectors {
		wg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(startDelay(c.Interval())):
			}
			ticker := time.NewTicker(c.Interval())
			defer ticker.Stop()
			for ctx.Err() == nil {
				runPass(ctx, logger, status, c)
				select {
				case <-ctx.Done():
				case <-ticker.C:
				}
			}
		})
	}
	wg.Wait()
}

func runPass(ctx context.Context, logger *slog.Logger, status *Status, c Background) {
	start := time.Now()
	err := guard(func() error { return c.Pass(ctx) })
	// A pass that the shutdown stopped did not fail.
	if ctx.Err() != nil {
		return
	}
	status.Observe(c.Name(), time.Since(start), err)
	switch {
	case err == nil:
	case errors.Is(err, ErrFeatureOff):
		// The collector wrote one warning when it found this.
		logger.Debug("collector has no data", "collector", c.Name(), "err", err)
	default:
		logger.Warn("collector failed", "collector", c.Name(), "err", err)
	}
}

// guard turns a panic into an error, so that one defect does not stop the
// exporter.
func guard(f func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("panic: %v\n%s", value, debug.Stack())
		}
	}()
	return f()
}
