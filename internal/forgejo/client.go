// Package forgejo is a small client for the parts of the Forgejo API that the
// exporter reads.
//
// All requests of a Client share one limit for parallel requests. A request that
// waits for a free place waits behind the requests that came before it. Thus
// background work must not start more requests at the same time than that limit,
// or the live requests of a scrape wait too long.
//
// The client tries a request again after a network error, a status 429 or a
// status 5xx. WithoutRetry turns this off for the live path.
package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// DefaultTimeout is the time limit for one request.
	DefaultTimeout = 10 * time.Second
	// DefaultConcurrency is the limit for parallel requests.
	DefaultConcurrency = 4

	// maxBodySize protects the exporter from a reply that does not end. A page
	// of 50 runs is normally about 425 KiB, but the event payloads in it can be
	// much larger.
	maxBodySize = 64 << 20
	// maxDrainSize is how much of a reply that has no use the client reads, to
	// use the connection again.
	maxDrainSize = 64 << 10
)

// ErrBodyTooLarge is the error for a reply that is larger than the client reads.
var ErrBodyTooLarge = errors.New("the reply is larger than the limit")

// Options configures a Client.
type Options struct {
	// BaseURL is the address of the Forgejo instance. It can contain a sub-path.
	BaseURL string
	// Token is an API token. The client never puts it in an error.
	Token string
	// ReloadToken reads the token again after a status 401, so that a new token
	// works without a restart. It can be nil.
	ReloadToken func() (string, error)
	// UserAgent is the value of the User-Agent header.
	UserAgent string
	// Timeout is the time limit for one request. Zero means DefaultTimeout.
	Timeout time.Duration
	// Concurrency is the limit for parallel requests. Zero means
	// DefaultConcurrency.
	Concurrency int
	// Transport sends the requests. Nil means a copy of http.DefaultTransport.
	Transport http.RoundTripper
}

// Client reads data from one Forgejo instance. It is safe for concurrent use.
type Client struct {
	base      *url.URL
	userAgent string
	http      *http.Client
	// slots has one place for each parallel request.
	slots   chan struct{}
	metrics *metrics

	reload  func() (string, error)
	tokenMu sync.Mutex
	token   string

	// version is the result of the last good Version call.
	version atomic.Pointer[Version]
	// itemsLimit is the page size from /settings/api. Zero means not read yet.
	itemsLimit atomic.Int64

	// Tests replace these.
	maxBody  int64
	maxPages int
	sleep    func(context.Context, time.Duration) error
}

// StatusError is the error for a reply with an HTTP status that the client does
// not expect.
type StatusError struct {
	StatusCode int
	Path       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("GET /%s: unexpected status %d %s", e.Path, e.StatusCode, http.StatusText(e.StatusCode))
}

func hasStatus(err error, status int) bool {
	var statusErr *StatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == status
}

// IsBadRequest reports whether Forgejo does not accept the request. Forgejo also
// gives this for a function that is off, for example mirrors.
func IsBadRequest(err error) bool { return hasStatus(err, http.StatusBadRequest) }

// IsUnauthorized reports whether Forgejo rejected the token.
func IsUnauthorized(err error) bool { return hasStatus(err, http.StatusUnauthorized) }

// IsForbidden reports whether the token does not have the necessary rights.
func IsForbidden(err error) bool { return hasStatus(err, http.StatusForbidden) }

// IsNotFound reports whether the object does not exist, or the token cannot see
// it. Forgejo also gives this for a function that is off, for example quota.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// ParseBaseURL checks the address of a Forgejo instance.
func ParseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// The error of url.Parse contains the input, which can contain a password.
		return nil, errors.New("the URL is not valid")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("the URL must start with http:// or https://")
	case u.Host == "":
		return nil, errors.New("the URL has no host")
	case u.User != nil:
		return nil, errors.New("the URL must not contain a user or a password; use a token")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, errors.New("the URL must not contain a query or a fragment")
	}
	return u, nil
}

// NewClient makes a client. It does not send a request.
func NewClient(o Options) (*Client, error) {
	base, err := ParseBaseURL(o.BaseURL)
	if err != nil {
		return nil, err
	}
	if o.Timeout == 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Concurrency <= 0 {
		o.Concurrency = DefaultConcurrency
	}
	if o.Transport == nil {
		if transport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = transport.Clone()
			// The default keeps only 2 connections open.
			transport.MaxIdleConnsPerHost = o.Concurrency
			o.Transport = transport
		}
	}
	return &Client{
		base:      base,
		token:     o.Token,
		reload:    o.ReloadToken,
		userAgent: o.UserAgent,
		http:      &http.Client{Timeout: o.Timeout, Transport: o.Transport},
		slots:     make(chan struct{}, o.Concurrency),
		metrics:   newMetrics(),
		maxBody:   maxBodySize,
		maxPages:  maxListPages,
		sleep:     sleep,
	}, nil
}

// Metrics gives the request metrics of the client, to register them.
func (c *Client) Metrics() prometheus.Collector { return c.metrics }

// request is one GET request.
type request struct {
	// route is the template of the path, for the metrics.
	route string
	path  string
	query url.Values
}

// reply is a complete HTTP reply. The body is there only for status 200.
type reply struct {
	status int
	header http.Header
	body   []byte
}

// send gets a reply. It reads the token again after a 401 and tries again after
// a failure that can go away. A reply with any status is not an error.
func (c *Client) send(ctx context.Context, r request) (reply, error) {
	reloaded := false
	for attempt := 1; ; attempt++ {
		token := c.currentToken()
		rep, err := c.attempt(ctx, r, token)

		if err == nil && rep.status == http.StatusUnauthorized && c.reload != nil && !reloaded {
			if err := c.reloadToken(token); err != nil {
				statusErr := &StatusError{StatusCode: rep.status, Path: r.path}
				return reply{}, fmt.Errorf("%w; read the token again: %w", statusErr, err)
			}
			reloaded = true
			// This is not a retry after a failure, so it does not count.
			attempt--
			continue
		}

		failed := retryableStatus(rep.status)
		if err != nil {
			failed = !errors.Is(err, ErrBodyTooLarge)
		}
		if !failed || attempt >= maxAttempts || !retries(ctx) || ctx.Err() != nil {
			return rep, err
		}
		delay := retryDelay(attempt, rep.header, time.Now())
		// Do not wait if there is no time for the next attempt.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return rep, err
		}
		if c.sleep(ctx, delay) != nil {
			return rep, err
		}
	}
}

// attempt sends one request. It holds a place only while the request runs, and
// not while send waits.
func (c *Client) attempt(ctx context.Context, r request, token string) (reply, error) {
	if ctx.Err() != nil {
		return reply{}, fmt.Errorf("GET /%s: %w", r.path, ctx.Err())
	}
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return reply{}, fmt.Errorf("GET /%s: %w", r.path, ctx.Err())
	}
	defer func() { <-c.slots }()

	start := time.Now()
	rep, err := c.roundTrip(ctx, r, token)
	code := "error"
	if err == nil || errors.Is(err, ErrBodyTooLarge) {
		code = strconv.Itoa(rep.status)
	}
	c.metrics.observe(r.route, code, time.Since(start))
	if err != nil {
		return reply{}, redact(fmt.Errorf("GET /%s: %w", r.path, err), token)
	}
	return rep, nil
}

// roundTrip sends a request and reads the reply. JoinPath reads path as an
// escaped path: buildPath escapes each part that comes from data.
func (c *Client) roundTrip(ctx context.Context, r request, token string) (reply, error) {
	target := c.base.JoinPath(r.path) //nolint:gosec // buildPath escapes each part that comes from data.
	target.RawQuery = r.query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return reply{}, fmt.Errorf("make the request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// The error has the method and the URL already.
		return reply{}, err //nolint:wrapcheck // attempt adds the path.
	}
	// Read the rest of the body first, so that Go can use the connection again.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainSize))
		_ = resp.Body.Close()
	}()

	rep := reply{status: resp.StatusCode, header: resp.Header}
	if resp.StatusCode != http.StatusOK {
		return rep, nil
	}
	// Read one byte more than the limit, to know that there is more.
	rep.body, err = io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return reply{}, fmt.Errorf("read the reply: %w", err)
	}
	if int64(len(rep.body)) > c.maxBody {
		rep.body = nil
		return rep, fmt.Errorf("%w of %d bytes", ErrBodyTooLarge, c.maxBody)
	}
	return rep, nil
}

func (c *Client) currentToken() string {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	return c.token
}

// reloadToken reads the token again, if no other request did that since this one
// used the token.
func (c *Client) reloadToken(used string) error {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.token != used {
		return nil
	}
	token, err := c.reload()
	if err != nil {
		return err
	}
	c.token = token
	return nil
}

// redact makes sure that an error does not contain the token. A server can send
// text back that Go puts into its errors.
func redact(err error, token string) error {
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	// The cause is gone on purpose: its text has the token.
	return errors.New(strings.ReplaceAll(err.Error(), token, "[REDACTED]"))
}

// getReply sends a request and accepts only status 200.
func (c *Client) getReply(ctx context.Context, r request) (reply, error) {
	rep, err := c.send(ctx, r)
	if err != nil {
		return reply{}, err
	}
	if rep.status != http.StatusOK {
		return reply{}, &StatusError{StatusCode: rep.status, Path: r.path}
	}
	return rep, nil
}

func decode(rep reply, path string, out any) error {
	if err := json.Unmarshal(rep.body, out); err != nil {
		return fmt.Errorf("GET /%s: decode the reply: %w", path, err)
	}
	return nil
}
