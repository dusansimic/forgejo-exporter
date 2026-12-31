package forgejo

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

const versionBody = `{"version":"17.0.5+gitea-1.22.0"}`

// sequence replies with the statuses in order, then with 200.
func sequence(calls *atomic.Int64, statuses ...int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if n := int(calls.Add(1)); n <= len(statuses) {
			w.WriteHeader(statuses[n-1])
			return
		}
		_, _ = io.WriteString(w, versionBody)
	}
}

func TestRetryStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		statuses  []int
		wantCalls int64
		wantErr   bool
	}{
		{name: "429 then good", statuses: []int{429}, wantCalls: 2},
		{name: "500 and 503 then good", statuses: []int{500, 503}, wantCalls: 3},
		{name: "always 502", statuses: []int{502, 502, 502, 502}, wantCalls: maxAttempts, wantErr: true},
		{name: "no retry after 400", statuses: []int{400}, wantCalls: 1, wantErr: true},
		{name: "no retry after 401", statuses: []int{401}, wantCalls: 1, wantErr: true},
		{name: "no retry after 403", statuses: []int{403}, wantCalls: 1, wantErr: true},
		{name: "no retry after 404", statuses: []int{404}, wantCalls: 1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			c := newTestClient(t, "", sequence(&calls, tt.statuses...))

			_, err := c.Version(t.Context())
			if (err != nil) != tt.wantErr {
				t.Errorf("Version = %v", err)
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("%d requests, want %d", got, tt.wantCalls)
			}
		})
	}
}

func TestStatusHelpers(t *testing.T) {
	t.Parallel()

	for status, is := range map[int]func(error) bool{
		401: IsUnauthorized, 403: IsForbidden, 404: IsNotFound,
	} {
		var calls atomic.Int64
		c := newTestClient(t, "", sequence(&calls, status))
		_, err := c.Version(t.Context())
		if !is(err) {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	header := func(value string) http.Header {
		h := http.Header{}
		h.Set("Retry-After", value)
		return h
	}

	// The delay doubles and has a random part.
	for attempt, base := range map[int]time.Duration{1: baseDelay, 2: 2 * baseDelay} {
		for range 100 {
			if d := retryDelay(attempt, http.Header{}, now); d < base/2 || d >= base {
				t.Fatalf("attempt %d: delay %v, want %v to %v", attempt, d, base/2, base)
			}
		}
	}
	for value, want := range map[string]time.Duration{
		"7": 7 * time.Second,
		now.Add(9 * time.Second).Format(http.TimeFormat): 9 * time.Second,
		"3600":                maxRetryAfter,
		"9223372036854775807": maxRetryAfter,
	} {
		if d := retryDelay(1, header(value), now); d != want {
			t.Errorf("Retry-After %q: delay %v, want %v", value, d, want)
		}
	}
	for _, value := range []string{"", "soon", "-5", now.Add(-time.Hour).Format(http.TimeFormat)} {
		if d := retryDelay(1, header(value), now); d >= baseDelay {
			t.Errorf("Retry-After %q: delay %v", value, d)
		}
	}
}

// The client waits for the time that the server asks for.
func TestRetryAfterIsUsed(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, versionBody)
	})
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}

	if _, err := c.Version(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 4*time.Second {
		t.Errorf("waits %v, want 4s", waits)
	}
}

func TestSleep(t *testing.T) {
	t.Parallel()

	if err := sleep(t.Context(), time.Nanosecond); err != nil {
		t.Errorf("sleep = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep = %v", err)
	}
}

func TestRetryStaysInContext(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	c.sleep = func(context.Context, time.Duration) error {
		t.Error("the client waits for longer than the context lives")
		return nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, err := c.Version(ctx)
	if !hasStatus(err, http.StatusTooManyRequests) || calls.Load() != 1 {
		t.Errorf("Version = %v after %d requests", err, calls.Load())
	}
}

// A context that ends during the wait stops the retries.
func TestRetryCanceledDuringWait(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newTestClient(t, "", sequence(&calls, 500, 500, 500))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return sleep(ctx, d)
	}

	if _, err := c.Version(ctx); !hasStatus(err, http.StatusInternalServerError) || calls.Load() != 1 {
		t.Errorf("Version = %v after %d requests", err, calls.Load())
	}
}

func TestWithoutRetry(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newTestClient(t, "", sequence(&calls, 503))
	ctx, cancel := context.WithTimeout(WithoutRetry(t.Context()), time.Minute)
	defer cancel()
	if _, err := c.Version(ctx); err == nil || calls.Load() != 1 {
		t.Errorf("Version = %v after %d requests", err, calls.Load())
	}
}

// roundTripFunc makes a transport from a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRetryNetworkError(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newClient(t, Options{BaseURL: "http://forgejo.invalid", Transport: roundTripFunc(
		func(*http.Request) (*http.Response, error) {
			if calls.Add(1) < maxAttempts {
				return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(versionBody))}, nil
		})})

	if _, err := c.Version(t.Context()); err != nil || calls.Load() != maxAttempts {
		t.Errorf("Version = %v after %d requests", err, calls.Load())
	}
}

// A connection that closes in the middle of the body is a network error.
func TestRetryShortBody(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, `{"version":`)
			return
		}
		_, _ = io.WriteString(w, versionBody)
	})

	if _, err := c.Version(t.Context()); err != nil || calls.Load() != 2 {
		t.Errorf("Version = %v after %d requests", err, calls.Load())
	}
}

// tokenServer accepts only one token.
func tokenServer(t *testing.T, calls *atomic.Int64, good func() string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "token "+good() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, versionBody)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

const newToken = "fedcba9876543210fedcba9876543210fedcba98"

func TestTokenReload(t *testing.T) {
	t.Parallel()

	var calls, reloads atomic.Int64
	url := tokenServer(t, &calls, func() string { return newToken })
	c := newClient(t, Options{BaseURL: url, Token: testToken, ReloadToken: func() (string, error) {
		reloads.Add(1)
		return newToken, nil
	}})

	// The reload is not a wait, so it also works on the live path.
	if _, err := c.Version(WithoutRetry(t.Context())); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || reloads.Load() != 1 {
		t.Errorf("%d requests and %d reloads", calls.Load(), reloads.Load())
	}
	// The client keeps the new token.
	if _, err := c.Version(t.Context()); err != nil || calls.Load() != 3 {
		t.Errorf("Version = %v after %d requests", err, calls.Load())
	}
}

func TestTokenReloadOneTime(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		reload    func() (string, error)
		wantCalls int64
		wantErr   string
	}{
		{name: "same token", reload: func() (string, error) { return testToken, nil }, wantCalls: 2, wantErr: "401"},
		{name: "no file", reload: func() (string, error) { return "", os.ErrNotExist }, wantCalls: 1, wantErr: "read the token again"},
		{name: "no reload", wantCalls: 1, wantErr: "401"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			url := tokenServer(t, &calls, func() string { return newToken })
			c := newClient(t, Options{BaseURL: url, Token: testToken, ReloadToken: tt.reload})

			_, err := c.Version(t.Context())
			if !IsUnauthorized(err) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Version = %v", err)
			}
			if calls.Load() != tt.wantCalls {
				t.Errorf("%d requests, want %d", calls.Load(), tt.wantCalls)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("the error contains the token: %v", err)
			}
		})
	}
}

// Requests at the same time read the token file one time.
func TestTokenReloadShared(t *testing.T) {
	t.Parallel()

	const n = 4
	var reloads, rejected atomic.Int64
	all := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "token "+testToken {
			// Reply only when all requests use the old token.
			if rejected.Add(1) == n {
				close(all)
			}
			<-all
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, versionBody)
	}))
	t.Cleanup(server.Close)
	c := newClient(t, Options{BaseURL: server.URL, Token: testToken, Concurrency: n, ReloadToken: func() (string, error) {
		reloads.Add(1)
		return newToken, nil
	}})

	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := c.Version(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if reloads.Load() != 1 {
		t.Errorf("%d reloads, want 1", reloads.Load())
	}
}

// A server can send the token back, and Go puts text of the server into errors.
func TestNoTokenInErrors(t *testing.T) {
	t.Parallel()

	replies := map[string]http.HandlerFunc{
		"echo in a broken status line": func(w http.ResponseWriter, r *http.Request) {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("cannot take the connection")
				return
			}
			conn, buf, err := hijacker.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = buf.WriteString(strings.TrimPrefix(r.Header.Get("Authorization"), "token ") + "\r\n\r\n")
			_ = buf.Flush()
			_ = conn.Close()
		},
		"echo in the version": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"version":"`+r.Header.Get("Authorization")+`"}`)
		},
		"echo in an error body": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		},
		"echo in bad JSON": func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		},
	}

	for name, handler := range replies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newTestClient(t, "", handler)
			_, err := c.Version(t.Context())
			if err == nil {
				t.Fatal("want an error")
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("the error contains the token: %v", err)
			}
		})
	}
}

func TestConcurrencyLimit(t *testing.T) {
	t.Parallel()

	const limit, requests = 3, 12
	var (
		mu              sync.Mutex
		active, highest int
	)
	count := func(change int) {
		mu.Lock()
		defer mu.Unlock()
		active += change
		highest = max(highest, active)
	}
	arrived := make(chan struct{}, requests)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count(1)
		arrived <- struct{}{}
		<-release
		count(-1)
		_, _ = io.WriteString(w, versionBody)
	}))
	t.Cleanup(server.Close)
	c := newClient(t, Options{BaseURL: server.URL, Concurrency: limit})

	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			if _, err := c.Version(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	for range limit {
		<-arrived
	}
	// All places are in use. A request with a context that ends gives up.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Version(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Version = %v, want a deadline error", err)
	}
	close(release)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if highest != limit {
		t.Errorf("%d requests at the same time, want %d", highest, limit)
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, versionBody)
	})
	c.maxBody = int64(len(versionBody))
	if _, err := c.Version(t.Context()); err != nil {
		t.Errorf("a body with exactly the limit: %v", err)
	}
	c.maxBody--
	calls.Store(0)
	_, err := c.Version(t.Context())
	if !errors.Is(err, ErrBodyTooLarge) || calls.Load() != 1 {
		t.Errorf("Version = %v after %d requests, want ErrBodyTooLarge", err, calls.Load())
	}
}

func TestMetrics(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, "/git", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/actions/runs/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, versionBody)
	})
	for range 2 {
		if _, err := c.Version(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Run(t.Context(), "secret-owner", "secret-repo", 7); !IsNotFound(err) {
		t.Fatal(err)
	}
	c.maxBody = 1
	if _, err := c.Version(t.Context()); err == nil {
		t.Fatal("want an error")
	}
	unreachable := newClient(t, Options{BaseURL: "http://127.0.0.1:1"})
	_, _ = unreachable.Version(WithoutRetry(t.Context()))

	want := `
# HELP forgejo_exporter_api_requests_total Requests to the Forgejo API. The code is the HTTP status, or "error" if there is no complete reply.
# TYPE forgejo_exporter_api_requests_total counter
forgejo_exporter_api_requests_total{code="200",endpoint="/api/v1/version"} 3
forgejo_exporter_api_requests_total{code="404",endpoint="/api/v1/repos/{owner}/{repo}/actions/runs/{run_id}"} 1
`
	const name = "forgejo_exporter_api_requests_total"
	if err := testutil.CollectAndCompare(c.Metrics(), strings.NewReader(want), name); err != nil {
		t.Error(err)
	}
	if n := testutil.CollectAndCount(c.Metrics(), "forgejo_exporter_api_request_duration_seconds"); n != 2 {
		t.Errorf("%d duration series, want 2", n)
	}
	want = `
# HELP forgejo_exporter_api_requests_total Requests to the Forgejo API. The code is the HTTP status, or "error" if there is no complete reply.
# TYPE forgejo_exporter_api_requests_total counter
forgejo_exporter_api_requests_total{code="error",endpoint="/api/v1/version"} 1
`
	if err := testutil.CollectAndCompare(unreachable.Metrics(), strings.NewReader(want), name); err != nil {
		t.Error(err)
	}
	problems, err := testutil.CollectAndLint(c.Metrics())
	if err != nil || len(problems) != 0 {
		t.Errorf("lint: %v, %v", problems, err)
	}
}
