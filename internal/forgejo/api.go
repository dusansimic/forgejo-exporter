package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// The routes of the API.
const (
	routeVersion     endpoint = "/api/v1/version"
	routeSettings    endpoint = "/api/v1/settings/api"
	routeJobs        endpoint = "/api/v1/admin/actions/runners/jobs"
	routeRun         endpoint = "/api/v1/repos/{owner}/{repo}/actions/runs/{run_id}"
	routeQuota       endpoint = "/api/v1/admin/users/{username}/quota"
	routeQuotaRules  endpoint = "/api/v1/admin/quota/rules"
	routeHealth      endpoint = "/api/healthz"
	routeRunners              = listEndpoint("/api/v1/admin/actions/runners")
	routeCron                 = listEndpoint("/api/v1/admin/cron")
	routeRepos                = listEndpoint("/api/v1/repos/search")
	routeRuns                 = listEndpoint("/api/v1/repos/{owner}/{repo}/actions/runs")
	routeUsers                = listEndpoint("/api/v1/admin/users")
	routeOrgs                 = listEndpoint("/api/v1/admin/orgs")
	routePushMirrors          = listEndpoint("/api/v1/repos/{owner}/{repo}/push_mirrors")
)

// min2FAMajor is the first major version that can filter users by 2FA. An older
// version ignores the filter and sends all users.
const min2FAMajor = 17

// UnsupportedError is the error for a function that this Forgejo version does
// not have. errors.Is finds errors.ErrUnsupported in it.
type UnsupportedError struct {
	Feature  string
	Version  Version
	MinMajor int
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("%s needs Forgejo %d or later, and this is %s", e.Feature, e.MinMajor, e.Version.Raw)
}

// Is reports whether target is errors.ErrUnsupported.
func (*UnsupportedError) Is(target error) bool { return target == errors.ErrUnsupported }

// Version returns the version of the Forgejo instance.
func (c *Client) Version(ctx context.Context) (Version, error) {
	var out struct {
		Version string `json:"version"`
	}
	if err := c.getJSON(ctx, routeVersion, &out); err != nil {
		return Version{}, err
	}
	v, err := ParseVersion(out.Version)
	if err != nil {
		return Version{}, redact(err, c.currentToken())
	}
	c.version.Store(&v)
	return v, nil
}

// Healthy reports the result of the health check of Forgejo. It returns false
// and no error if Forgejo says that the database or the cache failed.
func (c *Client) Healthy(ctx context.Context) (bool, error) {
	// The health check is not a part of /api/v1.
	path, err := buildPath(string(routeHealth))
	if err != nil {
		return false, err
	}
	rep, err := c.send(ctx, request{route: string(routeHealth), path: path})
	if err != nil {
		return false, err
	}
	switch rep.status {
	case http.StatusOK:
		return true, nil
	case http.StatusFailedDependency:
		return false, nil
	default:
		return false, &StatusError{StatusCode: rep.status, Path: path}
	}
}

// Settings returns the API settings of the instance.
func (c *Client) Settings(ctx context.Context) (Settings, error) {
	var out Settings
	err := c.getJSON(ctx, routeSettings, &out)
	return out, err
}

// Runners returns all runners: of the instance, of users, of organizations and
// of repositories.
func (c *Client) Runners(ctx context.Context) ([]Runner, error) {
	// Without "visible", Forgejo sends only the runners of the full instance.
	query := url.Values{"visible": {"true"}}
	return listAll(ctx, c, routeRunners, query, decodeArray[Runner], func(r Runner) int64 { return r.ID })
}

// Jobs returns the waiting and the running jobs. This endpoint has no pages.
func (c *Client) Jobs(ctx context.Context) ([]Job, error) {
	var out []Job
	err := c.getJSON(ctx, routeJobs, &out)
	return out, err
}

// CronTasks returns all cron tasks.
func (c *Client) CronTasks(ctx context.Context) ([]CronTask, error) {
	return listAll(ctx, c, routeCron, nil, decodeArray[CronTask], func(t CronTask) string { return t.Name })
}

// Repositories returns all repositories that the token can see.
func (c *Client) Repositories(ctx context.Context) ([]Repository, error) {
	// With the order of the IDs, a new repository comes at the end and does not
	// move the others to a different page.
	query := url.Values{"sort": {"id"}, "order": {"asc"}}
	decodeSearch := func(body []byte) ([]Repository, error) {
		var out struct {
			Data []Repository `json:"data"`
		}
		err := json.Unmarshal(body, &out)
		return out.Data, err //nolint:wrapcheck // listAll adds the path.
	}
	return listAll(ctx, c, routeRepos, query, decodeSearch, func(r Repository) int64 { return r.ID })
}

// Runs returns one page of the runs of a repository, the newest first. The first
// page is 1. The page can have fewer items than limit, because of PageSize. With
// statuses, it returns only runs that have one of them.
//
// A new run moves the others, so one run can be on two pages. The last page is
// reached when a page is empty, or when TotalCount runs are read.
func (c *Client) Runs(
	ctx context.Context, owner, repo string, page, limit int, statuses ...RunStatus,
) (RunPage, error) {
	query := url.Values{}
	for _, status := range statuses {
		query.Add("status", string(status))
	}
	if limit > 1 {
		limit = min(limit, c.PageSize(ctx))
	}
	var out RunPage
	rep, path, err := c.getPage(ctx, routeRuns, page, limit, query, owner, repo)
	if err != nil {
		return out, err
	}
	err = decode(rep, path, &out)
	return out, err
}

// Run returns one run. IsNotFound reports a run that was deleted.
func (c *Client) Run(ctx context.Context, owner, repo string, id int64) (Run, error) {
	var out Run
	err := c.getJSON(ctx, routeRun, &out, owner, repo, strconv.FormatInt(id, 10))
	return out, err
}

// Users returns all user accounts, without the organizations.
func (c *Client) Users(ctx context.Context) ([]User, error) {
	// With the oldest first, a new user comes at the end.
	query := url.Values{"sort": {"oldest"}}
	return listAll(ctx, c, routeUsers, query, decodeArray[User], func(u User) int64 { return u.ID })
}

// Organizations returns all organizations.
func (c *Client) Organizations(ctx context.Context) ([]Organization, error) {
	return listAll(ctx, c, routeOrgs, nil, decodeArray[Organization], func(o Organization) int64 { return o.ID })
}

// QuotaEnabled reports whether quota is on in Forgejo. Forgejo has the quota
// routes only then. Thus one request gives the answer, and a status 404 of
// OwnerQuota is an owner that does not exist only if quota is on.
//
// Some proxies send 404 for all paths while Forgejo is down. Thus it reports
// "off" only if Forgejo also gives its version.
func (c *Client) QuotaEnabled(ctx context.Context) (bool, error) {
	// The reply lists the rules. Only the status matters.
	var rules json.RawMessage
	switch err := c.getJSON(ctx, routeQuotaRules, &rules); {
	case IsNotFound(err):
		_, err = c.Version(ctx)
		return false, err
	default:
		return err == nil, err
	}
}

// OwnerQuota returns the storage use of a user or an organization. IsNotFound is
// true if the owner does not exist, and for each owner if quota is off.
func (c *Client) OwnerQuota(ctx context.Context, name string) (Quota, error) {
	var out Quota
	// This endpoint also accepts the name of an organization.
	err := c.getJSON(ctx, routeQuota, &out, name)
	return out, err
}

// PushMirrors returns the push mirrors of a repository. IsBadRequest is true if
// the mirror function is off in Forgejo.
func (c *Client) PushMirrors(ctx context.Context, owner, repo string) ([]PushMirror, error) {
	return listAll(ctx, c, routePushMirrors, nil, decodeArray[PushMirror],
		func(m PushMirror) string { return m.RemoteName }, owner, repo)
}

// CountUsersWith2FA returns the number of users with two-factor authentication.
// Before version 17 it returns an UnsupportedError and does not ask for users.
// It uses the version from the last Version call, or asks for it.
func (c *Client) CountUsersWith2FA(ctx context.Context) (int64, error) {
	v := c.version.Load()
	if v == nil {
		fresh, err := c.Version(ctx)
		if err != nil {
			return 0, err
		}
		v = &fresh
	}
	if v.Major < min2FAMajor {
		return 0, &UnsupportedError{Feature: "the 2FA filter for users", Version: *v, MinMajor: min2FAMajor}
	}
	query := url.Values{"is_2fa_enabled": {"true"}}
	rep, path, err := c.getPage(ctx, routeUsers, 1, 1, query)
	if err != nil {
		return 0, err
	}
	total, ok := totalCount(rep)
	if !ok {
		return 0, fmt.Errorf("GET /%s: the reply has no X-Total-Count", path)
	}
	return int64(total), nil
}
