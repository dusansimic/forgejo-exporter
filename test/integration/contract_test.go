//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// eventually waits until done is true.
func eventually(t *testing.T, done func() bool) {
	t.Helper()
	check(t, forgejotest.Eventually(t.Context(), time.Minute, func(context.Context) error {
		if !done() {
			return errors.New("not yet")
		}
		return nil
	}))
}

// checkFields reports each field with a json tag in typ that the reply does not
// have. The tags are the list of fields, so a new field needs no change here.
func checkFields(t *testing.T, path string, typ reflect.Type, value any) {
	t.Helper()
	if typ == reflect.TypeFor[forgejo.Time]() {
		return
	}
	switch typ.Kind() { //nolint:exhaustive // Other kinds have no fields to check.
	case reflect.Struct:
		object, ok := value.(map[string]any)
		if !ok {
			t.Errorf("%s is %v and not an object", path, value)
			return
		}
		for field := range typ.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" {
				t.Errorf("%s: the field %s has no json tag", path, field.Name)
				continue
			}
			item, ok := object[name]
			if !ok {
				t.Errorf("%s.%s is not in the reply", path, name)
				continue
			}
			checkFields(t, path+"."+name, field.Type, item)
		}
	case reflect.Slice:
		items, ok := value.([]any)
		// Without an item, the test cannot see the fields.
		if typ.Elem().Kind() == reflect.Struct && len(items) == 0 {
			t.Errorf("%s has no items: %v", path, value)
		} else if !ok && value != nil {
			t.Errorf("%s is %v and not a list", path, value)
		}
		for _, item := range items {
			checkFields(t, path+"[]", typ.Elem(), item)
		}
	}
}

// contract is one method of the client with the type of its reply.
type contract struct {
	// total says that the list needs X-Total-Count for its pages.
	total bool
	reply reflect.Type
	call  func(context.Context, *forgejo.Client) error
}

func result[T any](_ T, err error) error { return err }

func TestContract(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client, rec := recordingClient(t, server)
	const (
		admin = forgejotest.AdminUser
		repo  = "contract"
		org   = "contract-org"
	)
	runID := privateRepo(t, client, repo)
	check(t, server.CreateOrg(ctx, org))
	check(t, server.RegisterRunner(ctx, "contract-runner", org))
	// The push fails in the background.
	eventually(t, func() bool {
		mirrors, err := client.PushMirrors(ctx, admin, repo)
		check(t, err)
		return len(mirrors) == 1 && mirrors[0].LastError != "" && !mirrors[0].LastUpdate.IsZero()
	})
	version, err := client.Version(ctx)
	check(t, err)
	rec.take()

	contracts := map[string]contract{
		"Version": {
			reply: reflect.TypeFor[struct {
				Version string `json:"version"`
			}](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.Version(ctx)) },
		},
		// The client reads only the status.
		"Healthy": {call: func(ctx context.Context, c *forgejo.Client) error {
			healthy, err := c.Healthy(ctx)
			if err == nil && !healthy {
				return errors.New("not healthy")
			}
			return err
		}},
		"Settings": {
			reply: reflect.TypeFor[forgejo.Settings](),
			call:  func(ctx context.Context, c *forgejo.Client) error { return result(c.Settings(ctx)) },
		},
		"Runners": {
			total: true, reply: reflect.TypeFor[[]forgejo.Runner](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.Runners(ctx)) },
		},
		"Jobs": {
			reply: reflect.TypeFor[[]forgejo.Job](),
			call:  func(ctx context.Context, c *forgejo.Client) error { return result(c.Jobs(ctx)) },
		},
		"CronTasks": {
			total: true, reply: reflect.TypeFor[[]forgejo.CronTask](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.CronTasks(ctx)) },
		},
		"Repositories": {
			total: true,
			reply: reflect.TypeFor[struct {
				Data []forgejo.Repository `json:"data"`
			}](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.Repositories(ctx)) },
		},
		"Runs": {
			reply: reflect.TypeFor[forgejo.RunPage](),
			call: func(ctx context.Context, c *forgejo.Client) error {
				return result(c.Runs(ctx, admin, repo, 1, 10, forgejo.StatusWaiting, forgejo.StatusBlocked))
			},
		},
		"Run": {
			reply: reflect.TypeFor[forgejo.Run](),
			call:  func(ctx context.Context, c *forgejo.Client) error { return result(c.Run(ctx, admin, repo, runID)) },
		},
		"Users": {
			total: true, reply: reflect.TypeFor[[]forgejo.User](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.Users(ctx)) },
		},
		"Organizations": {
			total: true, reply: reflect.TypeFor[[]forgejo.Organization](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.Organizations(ctx)) },
		},
		// The client reads only the status.
		"QuotaEnabled": {call: func(ctx context.Context, c *forgejo.Client) error {
			enabled, err := c.QuotaEnabled(ctx)
			if err == nil && !enabled {
				return errors.New("quota is off")
			}
			return err
		}},
		"OwnerQuota": {
			reply: reflect.TypeFor[forgejo.Quota](),
			call:  func(ctx context.Context, c *forgejo.Client) error { return result(c.OwnerQuota(ctx, org)) },
		},
		"PushMirrors": {
			total: true, reply: reflect.TypeFor[[]forgejo.PushMirror](),
			call: func(ctx context.Context, c *forgejo.Client) error { return result(c.PushMirrors(ctx, admin, repo)) },
		},
		// TestTwoFactorGate checks it. It has no reply fields.
		"CountUsersWith2FA": {call: func(ctx context.Context, c *forgejo.Client) error {
			_, err := c.CountUsersWith2FA(ctx)
			if version.Major < 17 && errors.Is(err, errors.ErrUnsupported) {
				return nil
			}
			return err
		}},
	}

	// A new method of the client must have a contract.
	for method := range reflect.TypeFor[*forgejo.Client]().Methods() {
		// These do not read an endpoint of their own.
		if name := method.Name; name != "Metrics" && name != "PageSize" {
			if _, ok := contracts[name]; !ok {
				t.Errorf("Client.%s has no contract", name)
			}
		}
	}

	// One after the other, so that the last request is the one of the method.
	for name, c := range contracts {
		if err := c.call(ctx, client); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		exchanges := rec.take()
		if c.reply == nil {
			continue
		}
		if len(exchanges) == 0 {
			t.Errorf("%s: no request", name)
			continue
		}
		last := exchanges[len(exchanges)-1]
		if c.total && last.header.Get("X-Total-Count") == "" {
			t.Errorf("%s: the reply has no X-Total-Count", name)
		}
		var value any
		if err := json.Unmarshal(last.body, &value); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		checkFields(t, name, c.reply, value)
	}
}

// Without "visible", Forgejo sends only the runners of the full instance.
func TestRunnersOfAllScopes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client, _ := recordingClient(t, server)
	const org, repo = "runner-org", "scoped-runner"
	check(t, server.CreateOrg(ctx, org))
	check(t, server.CreateRepo(ctx, repo))
	check(t, server.RegisterRunner(ctx, "of-instance", ""))
	check(t, server.RegisterRunner(ctx, "of-org", org))
	check(t, server.RegisterRunner(ctx, "of-repo", forgejotest.AdminUser+"/"+repo))

	runners, err := client.Runners(ctx)
	check(t, err)
	found := map[string]forgejo.Runner{}
	for _, r := range runners {
		found[r.Name] = r
	}
	if r, ok := found["of-instance"]; !ok || r.OwnerID != 0 || r.RepoID != 0 {
		t.Errorf("runner of the instance: %+v", r)
	}
	if r := found["of-org"]; r.OwnerID == 0 || r.RepoID != 0 {
		t.Errorf("runner of the organization: %+v", r)
	}
	if r := found["of-repo"]; r.RepoID == 0 {
		t.Errorf("runner of the repository: %+v", r)
	}
}

// Version 15 ignores the 2FA filter and sends all users. Thus the client must not
// ask it.
func TestTwoFactorGate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client, rec := recordingClient(t, server)
	version, err := client.Version(ctx)
	check(t, err)
	rec.take()

	var all, filtered []forgejo.User
	check(t, server.API(ctx, "GET", "/api/v1/admin/users?page=1&limit=50", nil, &all))
	check(t, server.API(ctx, "GET", "/api/v1/admin/users?page=1&limit=50&is_2fa_enabled=true", nil, &filtered))
	n, err := client.CountUsersWith2FA(ctx)
	requests := rec.take()

	if version.Major < 17 {
		// Other tests add no user with 2FA, so this must be all users.
		if len(filtered) == 0 {
			t.Errorf("version %s has the filter now; the client can use it", version.Raw)
		}
		if !errors.Is(err, errors.ErrUnsupported) || len(requests) != 0 {
			t.Errorf("CountUsersWith2FA = %d, %v after %d requests", n, err, len(requests))
		}
		return
	}
	// No user has 2FA, and there is at least the administrator.
	if len(all) == 0 || len(filtered) != 0 {
		t.Errorf("%d users, %d with the filter", len(all), len(filtered))
	}
	if err != nil || n != 0 {
		t.Errorf("CountUsersWith2FA = %d, %v", n, err)
	}
}
