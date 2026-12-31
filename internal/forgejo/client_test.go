package forgejo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef01234567"

func newTestClient(t *testing.T, subPath string, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newClient(t, Options{BaseURL: server.URL + subPath, Token: testToken, UserAgent: "forgejo-exporter/test"})
}

// newClient makes a client that does not wait between two attempts.
func newClient(t *testing.T, o Options) *Client {
	t.Helper()
	c, err := NewClient(o)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	return c
}

func TestClientRequest(t *testing.T) {
	t.Parallel()

	for _, subPath := range []string{"", "/", "/git", "/git/"} {
		t.Run("sub-path "+subPath, func(t *testing.T) {
			t.Parallel()
			prefix := strings.TrimSuffix(subPath, "/")
			c := newTestClient(t, subPath, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != prefix+"/api/v1/version" {
					http.NotFound(w, r)
					return
				}
				if got := r.Header.Get("Authorization"); got != "token "+testToken {
					t.Errorf("Authorization = %q", got)
				}
				if got := r.Header.Get("User-Agent"); got != "forgejo-exporter/test" {
					t.Errorf("User-Agent = %q", got)
				}
				_, _ = io.WriteString(w, `{"version":"17.0.5+gitea-1.22.0"}`)
			})

			v, err := c.Version(t.Context())
			if err != nil {
				t.Fatalf("Version: %v", err)
			}
			if v.Major != 17 || v.Raw != "17.0.5+gitea-1.22.0" {
				t.Errorf("Version = %+v", v)
			}
		})
	}
}

func TestClientVersionErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		status           int
		body             string
		wantUnauthorized bool
	}{
		{name: "bad token", status: http.StatusUnauthorized, wantUnauthorized: true},
		{name: "forbidden", status: http.StatusForbidden},
		{name: "server error", status: http.StatusInternalServerError},
		{name: "not JSON", status: http.StatusOK, body: "<html>"},
		{name: "no version", status: http.StatusOK, body: `{}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})

			_, err := c.Version(t.Context())
			if err == nil {
				t.Fatal("Version: want an error")
			}
			if got := IsUnauthorized(err); got != tt.wantUnauthorized {
				t.Errorf("IsUnauthorized(%v) = %v", err, got)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("the error contains the token: %v", err)
			}
		})
	}
}

func TestClientHealthy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status  int
		want    bool
		wantErr bool
	}{
		{status: http.StatusOK, want: true},
		{status: http.StatusFailedDependency},
		{status: http.StatusNotFound, wantErr: true},
		{status: http.StatusBadGateway, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			t.Parallel()
			c := newTestClient(t, "/git", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/git/api/healthz" {
					t.Errorf("path = %q", r.URL.Path)
				}
				w.WriteHeader(tt.status)
			})

			got, err := c.Healthy(t.Context())
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("Healthy = %v, %v", got, err)
			}
		})
	}
}

func TestClientTimeout(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	c := newClient(t, Options{BaseURL: server.URL, Token: testToken, Timeout: 50 * time.Millisecond})
	_, err := c.Version(t.Context())
	var timeout interface{ Timeout() bool }
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("Version = %v, want a timeout", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Errorf("the error contains the token: %v", err)
	}
}

func TestClientUnreachable(t *testing.T) {
	t.Parallel()

	// Nothing listens on port 1. The port of a closed test server can go to
	// another test.
	c := newClient(t, Options{BaseURL: "http://127.0.0.1:1", Token: testToken})
	if _, err := c.Version(t.Context()); err == nil {
		t.Error("Version: want an error")
	}
	if healthy, err := c.Healthy(t.Context()); healthy || err == nil {
		t.Errorf("Healthy = %v, %v", healthy, err)
	}
}

func TestClientCanceled(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, "", func(http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Version(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Version = %v, want context.Canceled", err)
	}
}

func TestParseBaseURL(t *testing.T) {
	t.Parallel()

	for _, good := range []string{"http://forgejo:3000", "https://example.com/git/"} {
		if _, err := ParseBaseURL(good); err != nil {
			t.Errorf("ParseBaseURL(%q): %v", good, err)
		}
	}
	for _, bad := range []string{
		"", "forgejo:3000", "ftp://example.com", "http://", "http://user:secret@example.com",
		"http://example.com/?a=1", "http://example.com/?", "http://example.com/#x", "http://user:secret@[bad",
	} {
		_, err := ParseBaseURL(bad)
		if err == nil {
			t.Errorf("ParseBaseURL(%q): want an error", bad)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("the error contains the password: %v", err)
		}
	}
	if _, err := NewClient(Options{BaseURL: "nope"}); err == nil {
		t.Error("NewClient: want an error")
	}
}
