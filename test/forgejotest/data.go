package forgejotest

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// repoPath is the API path of a repository, with a suffix.
func repoPath(owner, repo, suffix string) string {
	return "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + suffix
}

// CreateUser makes a user account that is not an administrator.
func (f *Forgejo) CreateUser(ctx context.Context, name string) error {
	_, err := f.createUser(ctx, name)
	return err
}

func (f *Forgejo) createUser(ctx context.Context, name string) (password string, err error) {
	password = "Pw1!-" + randomHex(16)
	f.env.AddSecret(password)
	return password, f.API(ctx, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"username": name, "email": name + "@example.test", "password": password,
		"must_change_password": false,
	}, nil)
}

// CreateSignedInUser makes a user account and signs it in one time in the web
// interface. Forgejo records the time of this sign-in, and not of API requests.
func (f *Forgejo) CreateSignedInUser(ctx context.Context, name string) error {
	password, err := f.createUser(ctx, name)
	if err != nil {
		return err
	}
	base, err := f.URL(ctx)
	if err != nil {
		return err
	}
	form := url.Values{"user_name": {name}, "password": {password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/user/login",
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{
		Timeout: 30 * time.Second,
		// A good sign-in redirects. A bad one gives the form again.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSeeOther {
		return fmt.Errorf("sign in %s: status %d", name, resp.StatusCode)
	}
	return nil
}

// CreateOrgWithVisibility makes an organization. The visibility is "public",
// "limited" or "private".
func (f *Forgejo) CreateOrgWithVisibility(ctx context.Context, name, visibility string) error {
	return f.API(ctx, http.MethodPost, "/api/v1/orgs",
		map[string]any{"username": name, "visibility": visibility}, nil)
}

// RepoOptions describes a repository.
type RepoOptions struct {
	// Owner is AdminUser or an organization.
	Owner   string
	Name    string
	Private bool
	// Empty makes a repository with no commit.
	Empty bool
}

// CreateRepository makes a repository.
func (f *Forgejo) CreateRepository(ctx context.Context, o RepoOptions) error {
	path := "/api/v1/user/repos"
	if o.Owner != AdminUser {
		path = "/api/v1/orgs/" + url.PathEscape(o.Owner) + "/repos"
	}
	return f.API(ctx, http.MethodPost, path, map[string]any{
		"name": o.Name, "private": o.Private, "auto_init": !o.Empty, "default_branch": "main",
	}, nil)
}

// DispatchWorkflow starts a run of a workflow with "on: [workflow_dispatch]" on
// the branch main.
func (f *Forgejo) DispatchWorkflow(ctx context.Context, owner, repo, file string) error {
	path := repoPath(owner, repo, "/actions/workflows/"+url.PathEscape(file)+"/dispatches")
	return f.API(ctx, http.MethodPost, path, map[string]any{"ref": "main"}, nil)
}

// LocalMirrorEnv lets Forgejo mirror to and from local http addresses.
func LocalMirrorEnv() map[string]string {
	return map[string]string{
		"FORGEJO__migrations__ALLOW_LOCALNETWORKS": "true",
		// Version 17 needs this for http. Older versions ignore it.
		"FORGEJO__migrations__ALLOW_UNENCRYPTED": "true",
	}
}

// AddFailingPushMirror adds a push mirror to an address that does not answer and
// starts a push. The push fails in the background or in the request, so the
// caller must wait for the error of the mirror. Forgejo needs LocalMirrorEnv.
func (f *Forgejo) AddFailingPushMirror(ctx context.Context, owner, repo string) error {
	err := f.API(ctx, http.MethodPost, repoPath(owner, repo, "/push_mirrors"), map[string]any{
		// Nothing listens on port 1.
		"remote_address": "http://127.0.0.1:1/nothing.git", "interval": "8h0m0s",
	}, nil)
	if err != nil {
		return fmt.Errorf("add the push mirror: %w", err)
	}
	// Version 15 answers 500 here because the push fails.
	_ = f.API(ctx, http.MethodPost, repoPath(owner, repo, "/push_mirrors-sync"), nil, nil)
	return nil
}

// Workflow is a workflow that starts only by hand, with one job.
func Workflow(job, runsOn, command string) string {
	return fmt.Sprintf("on: [workflow_dispatch]\njobs:\n  %s:\n    runs-on: %s\n    steps:\n      - run: '%s'\n",
		job, runsOn, command)
}
