//go:build integration

// Package integration tests the Go packages against a real Forgejo.
package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

var (
	// server is shared by the tests of this package. Each test makes its own
	// repository.
	server *forgejotest.Forgejo
	// paged gives at most 2 items for each page. It also has quota and mirrors
	// off. Only the paging test and its subtest use it.
	paged *forgejotest.Forgejo
)

func TestMain(m *testing.M) {
	os.Exit(forgejotest.Main(m, func(ctx context.Context, env *forgejotest.Env) error {
		var (
			wg                  sync.WaitGroup
			serverErr, pagedErr error
		)
		wg.Go(func() {
			server, serverErr = env.StartForgejo(ctx, forgejotest.ForgejoOptions{Env: forgejotest.LocalMirrorEnv()})
		})
		wg.Go(func() {
			paged, pagedErr = env.StartForgejo(ctx, forgejotest.ForgejoOptions{
				Alias: "forgejo-paged",
				Env: map[string]string{
					"FORGEJO__api__MAX_RESPONSE_ITEMS": "2",
					"FORGEJO__quota__ENABLED":          "false",
					"FORGEJO__mirror__ENABLED":         "false",
				},
			})
		})
		wg.Wait()
		return errors.Join(serverErr, pagedErr)
	}))
}

func newClient(t *testing.T, token string) *forgejo.Client {
	t.Helper()
	url, err := server.URL(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	client, err := forgejo.NewClient(forgejo.Options{BaseURL: url, Token: token, UserAgent: "integration-test"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func newToken(t *testing.T, scopes ...string) string {
	t.Helper()
	token, err := server.CreateToken(t.Context(), scopes...)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestInstance(t *testing.T) {
	t.Parallel()
	client := newClient(t, newToken(t, "read:admin", "read:repository"))

	version, err := client.Version(t.Context())
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	// The name of a version in test/versions.json is "v" and the major number.
	if got := fmt.Sprintf("v%d", version.Major); got != server.Version.Name {
		t.Errorf("Version = %q, want major version %s", version.Raw, server.Version.Name)
	}

	healthy, err := client.Healthy(t.Context())
	if err != nil || !healthy {
		t.Errorf("Healthy = %v, %v", healthy, err)
	}
}

// The exporter stops at startup on this error, and only on this error.
func TestRejectedToken(t *testing.T) {
	t.Parallel()
	client := newClient(t, "0000000000000000000000000000000000000000")

	if _, err := client.Version(t.Context()); !forgejo.IsUnauthorized(err) {
		t.Errorf("Version = %v, want status 401", err)
	}
}

// A token with a missing scope must not look like a bad token.
func TestVersionNeedsNoSpecialScope(t *testing.T) {
	t.Parallel()

	for _, scope := range []string{"read:admin", "read:repository"} {
		if _, err := newClient(t, newToken(t, scope)).Version(t.Context()); err != nil {
			t.Errorf("Version with only %s: %v", scope, err)
		}
	}
}

func TestRunnerCompletesWorkflow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const repo = "runner-test"

	if _, err := server.StartRunner(ctx, "runner"); err != nil {
		t.Fatal(err)
	}
	if err := server.CreateRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	workflow := "on: [push]\njobs:\n  good:\n    runs-on: " + forgejotest.RunnerLabel +
		"\n    steps:\n      - run: 'true'\n"
	if err := server.CreateWorkflow(ctx, forgejotest.AdminUser, repo, "good.yml", workflow); err != nil {
		t.Fatal(err)
	}

	path := "/api/v1/repos/" + forgejotest.AdminUser + "/" + repo + "/actions/runs?page=1&limit=10"
	err := forgejotest.Eventually(ctx, 2*time.Minute, func(ctx context.Context) error {
		var runs struct {
			WorkflowRuns []struct {
				Status string `json:"status"`
			} `json:"workflow_runs"`
		}
		if err := server.API(ctx, http.MethodGet, path, nil, &runs); err != nil {
			return err
		}
		if len(runs.WorkflowRuns) != 1 {
			return errors.New("there is no run yet")
		}
		if status := runs.WorkflowRuns[0].Status; status != "success" {
			return fmt.Errorf("run status is %q", status)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}
