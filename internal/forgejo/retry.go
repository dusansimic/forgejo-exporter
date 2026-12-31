package forgejo

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

const (
	// maxAttempts is the first request and the retries.
	maxAttempts = 3
	baseDelay   = 500 * time.Millisecond
	// maxRetryAfter limits the wait that a server can ask for.
	maxRetryAfter = 30 * time.Second
)

type noRetryKey struct{}

// WithoutRetry makes all requests with this context try only one time. Use it on
// the live path: a scrape has only a few seconds, and Prometheus asks again soon.
//
// A context that must keep this setting needs to come from ctx, for example
// through context.WithoutCancel, and not from context.Background.
func WithoutRetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, noRetryKey{}, true)
}

func retries(ctx context.Context) bool {
	return ctx.Value(noRetryKey{}) == nil
}

// retryableStatus reports whether a later request can have a different result.
func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// retryDelay is the wait before the next attempt. It doubles with each attempt.
// The random part stops all requests from coming back at the same time.
func retryDelay(attempt int, header http.Header, now time.Time) time.Duration {
	backoff := baseDelay << (attempt - 1)
	delay := backoff/2 + rand.N(backoff/2) //nolint:gosec // Jitter needs no secure random numbers.
	return max(delay, min(retryAfter(header, now), maxRetryAfter))
}

// retryAfter reads the Retry-After header, which has seconds or a date.
func retryAfter(header http.Header, now time.Time) time.Duration {
	value := header.Get("Retry-After")
	if seconds, err := strconv.Atoi(value); err == nil {
		// A very large number must not overflow the Duration.
		return time.Duration(min(seconds, int(maxRetryAfter/time.Second))) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return date.Sub(now)
	}
	return 0
}

// sleep waits for d, or less if ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // send drops this error.
	case <-timer.C:
		return nil
	}
}
