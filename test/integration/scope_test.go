//go:build integration

package integration

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// status gives the HTTP status of the result of a client method.
func status(err error) int {
	var statusErr *forgejo.StatusError
	switch {
	case err == nil:
		return http.StatusOK
	case errors.As(err, &statusErr):
		return statusErr.StatusCode
	default:
		return 0
	}
}

func TestTokenScopes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	full, _ := recordingClient(t, server)
	const (
		admin       = forgejotest.AdminUser
		private     = "scope-private"
		public      = "scope-public"
		ok          = http.StatusOK
		unauthed    = http.StatusUnauthorized
		forbidden   = http.StatusForbidden
		notFound    = http.StatusNotFound
		privateName = admin + "/" + private
	)
	runID := privateRepo(t, full, private)
	check(t, server.CreateRepository(ctx, forgejotest.RepoOptions{Owner: admin, Name: public}))
	version, err := full.Version(ctx)
	check(t, err)

	// The statuses are for: no token, read:admin, read:repository, both.
	type row struct {
		want [4]int
		call func(context.Context, *forgejo.Client) error
	}
	adminOnly := [4]int{unauthed, ok, forbidden, ok}
	ofRepo := [4]int{notFound, forbidden, ok, ok}
	rows := map[string]row{
		"runners": {adminOnly, func(ctx context.Context, c *forgejo.Client) error { return result(c.Runners(ctx)) }},
		"jobs":    {adminOnly, func(ctx context.Context, c *forgejo.Client) error { return result(c.Jobs(ctx)) }},
		"cron":    {adminOnly, func(ctx context.Context, c *forgejo.Client) error { return result(c.CronTasks(ctx)) }},
		"users":   {adminOnly, func(ctx context.Context, c *forgejo.Client) error { return result(c.Users(ctx)) }},
		"orgs":    {adminOnly, func(ctx context.Context, c *forgejo.Client) error { return result(c.Organizations(ctx)) }},
		"quota":   {adminOnly, func(ctx context.Context, c *forgejo.Client) error { return result(c.OwnerQuota(ctx, admin)) }},
		"quota rules": {adminOnly, func(ctx context.Context, c *forgejo.Client) error {
			return result(c.QuotaEnabled(ctx))
		}},
		"repository search": {
			[4]int{ok, forbidden, ok, ok},
			func(ctx context.Context, c *forgejo.Client) error { return result(c.Repositories(ctx)) },
		},
		"runs": {ofRepo, func(ctx context.Context, c *forgejo.Client) error {
			return result(c.Runs(ctx, admin, private, 1, 1))
		}},
		"run": {ofRepo, func(ctx context.Context, c *forgejo.Client) error {
			return result(c.Run(ctx, admin, private, runID))
		}},
		"push mirrors": {ofRepo, func(ctx context.Context, c *forgejo.Client) error {
			return result(c.PushMirrors(ctx, admin, private))
		}},
		"settings": {
			[4]int{ok, ok, ok, ok},
			func(ctx context.Context, c *forgejo.Client) error { return result(c.Settings(ctx)) },
		},
		"version": {
			[4]int{ok, ok, ok, ok},
			func(ctx context.Context, c *forgejo.Client) error { return result(c.Version(ctx)) },
		},
	}

	tokens := []struct {
		name   string
		scopes []string
	}{
		{name: "no token"},
		{name: "read:admin", scopes: []string{"read:admin"}},
		{name: "read:repository", scopes: []string{"read:repository"}},
		{name: "both", scopes: []string{"read:admin", "read:repository"}},
	}
	for i, tok := range tokens {
		t.Run(tok.name, func(t *testing.T) {
			t.Parallel()
			token := ""
			if tok.scopes != nil {
				token = newToken(t, tok.scopes...)
			}
			client := newClient(t, token)
			for name, r := range rows {
				if err := r.call(t.Context(), client); status(err) != r.want[i] {
					t.Errorf("%s: status %d (%v), want %d", name, status(err), err, r.want[i])
				}
			}
			if version.Major >= 17 {
				_, err := client.CountUsersWith2FA(t.Context())
				if status(err) != adminOnly[i] {
					t.Errorf("2FA count: %v, want %d", err, adminOnly[i])
				}
			}

			repos, err := client.Repositories(t.Context())
			if status(err) != ok {
				return
			}
			var names []string
			for _, r := range repos {
				names = append(names, r.FullName)
				if token == "" && r.Private {
					t.Errorf("without a token: the private repository %s", r.FullName)
				}
			}
			if !slices.Contains(names, admin+"/"+public) {
				t.Errorf("%s is not in %v", public, names)
			}
			if got, want := slices.Contains(names, privateName), token != ""; got != want {
				t.Errorf("%s in the result: %v, want %v", privateName, got, want)
			}
		})
	}
}
