//go:build integration

package integration

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

type exchange struct {
	path   string
	query  string
	header http.Header
	body   []byte
}

// recorder keeps the requests of a client and their replies.
type recorder struct {
	mu        sync.Mutex
	exchanges []exchange
}

// RoundTrip implements http.RoundTripper.
func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.exchanges = append(r.exchanges, exchange{
		path: req.URL.Path, query: req.URL.RawQuery, header: resp.Header, body: body,
	})
	return resp, nil
}

// take gives the requests since the last call.
func (r *recorder) take() []exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.exchanges
	r.exchanges = nil
	return taken
}

// recordingClient makes a client with a token of all the necessary scopes.
func recordingClient(t *testing.T, f *forgejotest.Forgejo) (*forgejo.Client, *recorder) {
	t.Helper()
	url, err := f.URL(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	token, err := f.CreateToken(t.Context(), "read:admin", "read:repository")
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	client, err := forgejo.NewClient(forgejo.Options{
		BaseURL: url, Token: token, UserAgent: "integration-test", Transport: rec,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client, rec
}

// check stops the test on an error.
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// privateRepo makes a private repository with one run that waits and a push
// mirror, and returns the ID of the run.
func privateRepo(t *testing.T, client *forgejo.Client, repo string) int64 {
	t.Helper()
	ctx := t.Context()
	check(t, server.CreateRepo(ctx, repo))
	check(t, server.CreateWorkflow(ctx, forgejotest.AdminUser, repo, "wait.yml",
		forgejotest.Workflow("wait", "nolabel", "true")))
	check(t, server.DispatchWorkflow(ctx, forgejotest.AdminUser, repo, "wait.yml"))
	check(t, server.AddFailingPushMirror(ctx, forgejotest.AdminUser, repo))

	var id int64
	eventually(t, func() bool {
		page, err := client.Runs(ctx, forgejotest.AdminUser, repo, 1, 1)
		check(t, err)
		if len(page.Runs) == 1 {
			id = page.Runs[0].ID
		}
		return id != 0
	})
	return id
}
