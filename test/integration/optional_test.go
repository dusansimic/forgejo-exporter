//go:build integration

package integration

// Tests of the collectors that are off by default. The tests call Pass, so that
// no timer is in the way.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/collector"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// shared makes the common part of the collectors, as the exporter does. The
// short interval makes each pass read the lists again.
func shared(t *testing.T, f *forgejotest.Forgejo, filter collector.RepositoryFilter) (*collector.Shared, *recorder) {
	t.Helper()
	client, rec := recordingClient(t, f)
	return collector.NewShared(client, 4, time.Millisecond, filter), rec
}

// awaitPass does passes of the collector until check accepts its series.
func awaitPass(t *testing.T, c collector.Background, check func(snapshot) error) {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(c)
	err := forgejotest.Eventually(t.Context(), 2*time.Minute, func(context.Context) error {
		// The deadline of Eventually must not stop a pass in the middle.
		if err := c.Pass(t.Context()); err != nil { //nolint:contextcheck // See above.
			return err
		}
		s, err := gather(registry)
		if err != nil {
			return err
		}
		return check(s)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// storage gives the value of one kind of one owner.
func (s snapshot) storage(owner, kind string) (float64, bool) {
	for _, item := range s {
		if item.name == "forgejo_owner_storage_bytes" && item.labels["owner"] == owner && item.labels["kind"] == kind {
			return item.value, true
		}
	}
	return 0, false
}

func TestStorage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const org, user = "storage-org", "storage-user"
	check(t, server.CreateOrg(ctx, org))
	check(t, server.CreateUser(ctx, user))
	check(t, server.CreateRepository(ctx, forgejotest.RepoOptions{Owner: org, Name: "public"}))
	check(t, server.CreateRepository(ctx, forgejotest.RepoOptions{Owner: org, Name: "private", Private: true}))

	common, _ := shared(t, server, collector.RepositoryFilter{})
	c := collector.NewStorage(common, time.Minute, slog.New(slog.DiscardHandler))
	awaitPass(t, c, func(s snapshot) error {
		for _, kind := range []string{"repos_public", "repos_private"} {
			if value, _ := s.storage(org, kind); value <= 0 {
				return fmt.Errorf("%s of %s = %v", kind, org, value)
			}
		}
		// An owner with no data has all kinds with 0.
		for _, kind := range []string{
			"repos_public", "repos_private", "lfs", "artifacts", "packages",
			"issue_attachments", "release_attachments",
		} {
			if value, ok := s.storage(user, kind); !ok || value != 0 {
				return fmt.Errorf("%s of %s = %v (%v)", kind, user, value, ok)
			}
		}
		return nil
	})
}

func TestPushMirrorError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const repo = "mirror-error"
	full := admin + "/" + repo
	check(t, server.CreateRepo(ctx, repo))
	check(t, server.AddFailingPushMirror(ctx, admin, repo))

	common, _ := shared(t, server, collector.RepositoryFilter{Include: regexp.MustCompile("^" + full + "$")})
	c := collector.NewPushMirrors(common, time.Minute, slog.New(slog.DiscardHandler))
	awaitPass(t, c, func(s snapshot) error {
		lastError, err := s.get("forgejo_push_mirror_last_error", "repository", full)
		if err != nil {
			return err
		}
		updated, err := s.get("forgejo_push_mirror_last_update_timestamp_seconds", "repository", full)
		if err != nil {
			return err
		}
		if lastError.value != 1 || updated.value <= 0 {
			return fmt.Errorf("last error %v, last update %v", lastError.value, updated.value)
		}
		for name, value := range lastError.labels {
			if strings.Contains(value, "nothing.git") {
				t.Errorf("the label %s has the address of the remote", name)
			}
		}
		return nil
	})
}

// Only this test changes the state of user accounts on server. Other tests add
// only active users.
func TestUsers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const normal, inactive, prohibited = "users-normal", "users-inactive", "users-prohibited"

	common, rec := shared(t, server, collector.RepositoryFilter{})
	c := collector.NewUsers(common, time.Minute)
	client, _ := recordingClient(t, server)
	version, err := client.Version(ctx)
	check(t, err)

	check(t, server.CreateSignedInUser(ctx, normal))
	for name, change := range map[string]map[string]any{
		inactive:   {"active": false},
		prohibited: {"prohibit_login": true},
	} {
		check(t, server.CreateUser(ctx, name))
		change["login_name"], change["source_id"] = name, 0
		check(t, server.API(ctx, http.MethodPatch, "/api/v1/admin/users/"+url.PathEscape(name), change, nil))
	}

	awaitPass(t, c, func(s snapshot) error {
		// The administrator and the new user are active at least.
		active, err := s.get("forgejo_user_accounts", "state", "active")
		if err != nil {
			return err
		}
		if active.value < 2 {
			return fmt.Errorf("%v active accounts", active.value)
		}
		return errors.Join(
			s.want("forgejo_user_accounts", "state", "inactive", 1),
			s.want("forgejo_user_accounts", "state", "prohibited", 1),
			s.want("forgejo_users_recent_login", "window", "30d", 1),
		)
	})

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(c)
	s, err := gather(registry)
	check(t, err)
	var twoFactor []float64
	for _, item := range s {
		if item.name == "forgejo_users_2fa_enabled" {
			twoFactor = append(twoFactor, item.value)
		}
	}
	filtered := 0
	for _, e := range rec.take() {
		if strings.Contains(e.query, "is_2fa_enabled") {
			filtered++
		}
	}
	// No user has 2FA.
	if version.Major >= 17 && (len(twoFactor) != 1 || twoFactor[0] != 0) {
		t.Errorf("forgejo_users_2fa_enabled = %v, want 0", twoFactor)
	}
	if version.Major < 17 && (len(twoFactor) != 0 || filtered != 0) {
		t.Errorf("forgejo_users_2fa_enabled = %v after %d requests, want none", twoFactor, filtered)
	}
}

// checkFunctionsOff runs on the instance with quota and mirrors off.
func checkFunctionsOff(t *testing.T) {
	t.Helper()
	common, rec := shared(t, paged, collector.RepositoryFilter{})
	var log strings.Builder
	logger := slog.New(slog.NewTextHandler(&log, nil))
	collectors := map[string]collector.Background{
		"/api/v1/admin/quota/rules": collector.NewStorage(common, time.Minute, logger),
		"/push_mirrors":             collector.NewPushMirrors(common, time.Minute, logger),
	}
	for path, c := range collectors {
		rec.take()
		log.Reset()
		for range 3 {
			if err := c.Pass(t.Context()); !errors.Is(err, collector.ErrFeatureOff) {
				t.Fatalf("%s: Pass = %v", c.Name(), err)
			}
		}
		asked := 0
		for _, e := range rec.take() {
			if strings.HasSuffix(e.path, path) {
				asked++
			} else if strings.Contains(e.path, "quota") || strings.Contains(e.path, "push_mirrors") {
				t.Errorf("%s: request %s", c.Name(), e.path)
			}
		}
		if asked != 1 {
			t.Errorf("%s: %d requests of %s in 3 passes, want 1", c.Name(), asked, path)
		}
		if got := strings.Count(log.String(), "level=WARN"); got != 1 {
			t.Errorf("%s: %d warnings:\n%s", c.Name(), got, log.String())
		}
		registry := prometheus.NewPedanticRegistry()
		registry.MustRegister(c)
		if s, err := gather(registry); err != nil || len(s) != 0 {
			t.Errorf("%s: series %v, %v", c.Name(), s, err)
		}
	}
}
