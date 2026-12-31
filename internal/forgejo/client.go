// Package forgejo is a small client for the parts of the Forgejo API that the
// exporter reads.
package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// DefaultTimeout is the time limit for one request.
const DefaultTimeout = 10 * time.Second

// maxBodySize protects the exporter from a reply that does not end.
const maxBodySize = 1 << 20

// Options configures a Client.
type Options struct {
	// BaseURL is the address of the Forgejo instance. It can contain a sub-path.
	BaseURL string
	// Token is an API token. The client never puts it in an error.
	Token string
	// UserAgent is the value of the User-Agent header.
	UserAgent string
	// Timeout is the time limit for one request. Zero means DefaultTimeout.
	Timeout time.Duration
}

// Client reads data from one Forgejo instance.
type Client struct {
	base      *url.URL
	token     string
	userAgent string
	http      *http.Client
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

// IsUnauthorized reports whether Forgejo rejected the token.
func IsUnauthorized(err error) bool {
	var statusErr *StatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized
}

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
	return &Client{
		base:      base,
		token:     o.Token,
		userAgent: o.UserAgent,
		http:      &http.Client{Timeout: o.Timeout},
	}, nil
}

// Version returns the version of the Forgejo instance.
func (c *Client) Version(ctx context.Context) (Version, error) {
	var reply struct {
		Version string `json:"version"`
	}
	if err := c.getJSON(ctx, "api/v1/version", &reply); err != nil {
		return Version{}, err
	}
	return ParseVersion(reply.Version)
}

// Healthy reports the result of the health check of Forgejo. It returns false
// and no error if Forgejo says that the database or the cache failed.
func (c *Client) Healthy(ctx context.Context) (bool, error) {
	// The health check is not a part of /api/v1.
	const path = "api/healthz"
	resp, err := c.get(ctx, path)
	if err != nil {
		return false, err
	}
	defer closeBody(resp)

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusFailedDependency:
		return false, nil
	default:
		return false, &StatusError{StatusCode: resp.StatusCode, Path: path}
	}
}

// get sends a request. JoinPath reads path as an escaped path: a caller must use
// url.PathEscape on each part that comes from data, for example a repository name.
func (c *Client) get(ctx context.Context, path string) (*http.Response, error) {
	target := c.base.JoinPath(path).String() //nolint:gosec // All paths are constants of this package.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("GET /%s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /%s: %w", path, err)
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	resp, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	defer closeBody(resp)

	if resp.StatusCode != http.StatusOK {
		return &StatusError{StatusCode: resp.StatusCode, Path: path}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodySize)).Decode(out); err != nil {
		return fmt.Errorf("GET /%s: decode the reply: %w", path, err)
	}
	return nil
}

// closeBody reads the rest of the body first, so that Go can use the connection
// again.
func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodySize))
	_ = resp.Body.Close()
}
