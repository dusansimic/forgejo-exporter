package forgejotest

import (
	"context"
	"fmt"
	"time"
)

// PollInterval is the time between two checks of Eventually.
const PollInterval = 250 * time.Millisecond

// Eventually calls check until it returns no error. It gives up after the
// timeout and returns the last error.
func Eventually(ctx context.Context, timeout time.Duration, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(PollInterval)
	defer ticker.Stop()
	var last error
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		// At the deadline a request fails only because the time ends. The error
		// before that one tells what was wrong.
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not true after %v: %w", timeout, last)
		case <-ticker.C:
		}
	}
}
