package forgejo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The replies in testdata come from "mise run record-fixtures".
var recordedVersions = []struct {
	name  string
	major int
}{{name: "v15", major: 15}, {name: "v17", major: 17}}

// recorded is a fake Forgejo that sends the replies in testdata.
type recorded struct {
	t   *testing.T
	dir string

	mu       sync.Mutex
	requests []string
}

func (s *recorded) file(r *http.Request) string {
	switch path := r.URL.Path; path {
	case "/api/healthz":
		return "healthz"
	case "/api/v1/version":
		return "version"
	case "/api/v1/settings/api":
		return "settings_api"
	case "/api/v1/admin/actions/runners":
		return "runners"
	case "/api/v1/admin/actions/runners/jobs":
		return "jobs"
	case "/api/v1/admin/cron":
		return "cron"
	case "/api/v1/repos/search":
		return "repos_search"
	case "/api/v1/repos/root1/demo/actions/runs":
		if r.URL.Query().Has("status") {
			return "runs_open"
		}
		return "runs"
	case "/api/v1/repos/root1/demo/actions/runs/1":
		return "run"
	case "/api/v1/repos/root1/demo/push_mirrors":
		return "push_mirrors"
	case "/api/v1/admin/users":
		if r.URL.Query().Has("is_2fa_enabled") {
			return "users_2fa"
		}
		return "users"
	case "/api/v1/admin/orgs":
		return "orgs"
	case "/api/v1/admin/users/root1/quota":
		return "quota_user"
	case "/api/v1/admin/users/acme/quota":
		return "quota_org"
	default:
		s.t.Errorf("no recorded reply for %s", path)
		return ""
	}
}

func (s *recorded) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.URL.Path)
	s.mu.Unlock()

	body, err := os.ReadFile(filepath.Join("testdata", s.dir, s.file(r)+".json"))
	if err != nil {
		s.t.Error(err)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// The header is not recorded. Each list is one page.
	var items []json.RawMessage
	var search struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &items) == nil {
		w.Header().Set("X-Total-Count", strconv.Itoa(len(items)))
	} else if json.Unmarshal(body, &search) == nil && search.Data != nil {
		w.Header().Set("X-Total-Count", strconv.Itoa(len(search.Data)))
	}
	_, _ = w.Write(body)
}

// forEachVersion runs a test with the replies of each recorded version.
func forEachVersion(t *testing.T, test func(t *testing.T, c *Client, major int, server *recorded)) {
	t.Helper()
	for _, v := range recordedVersions {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			server := &recorded{t: t, dir: v.name}
			test(t, newTestClient(t, "", server.ServeHTTP), v.major, server)
		})
	}
}

// must stops the test on an error. Use it as must(t)(c.Version(ctx)).
func must[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// byName finds the item with the name.
func byName[T any](t *testing.T, items []T, name func(T) string, want string) T {
	t.Helper()
	i := slices.IndexFunc(items, func(item T) bool { return name(item) == want })
	if i < 0 {
		t.Fatalf("no item %q in %+v", want, items)
	}
	return items[i]
}

var (
	created = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	started = created.Add(5 * time.Second)
	stopped = created.Add(20 * time.Second)
)

func TestRecordedInstance(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, major int, _ *recorded) {
		t.Helper()
		ctx := t.Context()
		if v := must[Version](t)(c.Version(ctx)); v.Major != major {
			t.Errorf("Version = %+v", v)
		}
		if !must[bool](t)(c.Healthy(ctx)) {
			t.Error("not healthy")
		}
		if s := must[Settings](t)(c.Settings(ctx)); s.MaxResponseItems != 50 {
			t.Errorf("Settings = %+v", s)
		}
	})
}

func TestRecordedRunners(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, _ int, _ *recorded) {
		t.Helper()
		runners := must[[]Runner](t)(c.Runners(t.Context()))
		name := func(r Runner) string { return r.Name }

		global := byName(t, runners, name, "runner")
		if global.Status != "idle" || global.OwnerID != 0 || global.RepoID != 0 ||
			global.Version == "" || !slices.Equal(global.Labels, []string{"docker"}) {
			t.Errorf("runner = %+v", global)
		}
		org := byName(t, runners, name, "org-runner")
		if org.Status != "offline" || org.OwnerID == 0 || org.RepoID != 0 {
			t.Errorf("org-runner = %+v", org)
		}
		if repo := byName(t, runners, name, "repo-runner"); repo.RepoID == 0 {
			t.Errorf("repo-runner = %+v", repo)
		}
	})
}

// The queue has only waiting and running jobs, and no pages.
func TestRecordedJobs(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, _ int, server *recorded) {
		t.Helper()
		jobs := must[[]Job](t)(c.Jobs(t.Context()))
		if len(jobs) != 1 {
			t.Fatalf("jobs = %+v", jobs)
		}
		j := jobs[0]
		if j.ID == 0 || j.Attempt != 1 || j.Status != StatusWaiting || j.RepoID == 0 ||
			!slices.Equal(j.RunsOn, []string{"nolabel"}) {
			t.Errorf("job = %+v", j)
		}
		if len(server.requests) != 1 {
			t.Errorf("requests %v, want one", server.requests)
		}
	})
}

// An empty queue is null and not an empty list.
func TestRecordedEmptyJobs(t *testing.T) {
	t.Parallel()
	for _, v := range recordedVersions {
		body, err := os.ReadFile(filepath.Join("testdata", v.name, "jobs_empty.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(body)) != "null" {
			t.Errorf("%s: the recorded empty queue is %s", v.name, body)
		}
		c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
		if jobs := must[[]Job](t)(c.Jobs(t.Context())); len(jobs) != 0 {
			t.Errorf("%s: jobs = %+v", v.name, jobs)
		}
	}
}

func TestRecordedCron(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, _ int, _ *recorded) {
		t.Helper()
		tasks := must[[]CronTask](t)(c.CronTasks(t.Context()))
		name := func(t CronTask) string { return t.Name }

		ran := byName(t, tasks, name, "archive_cleanup")
		if ran.ExecTimes != 1 || ran.Prev.IsZero() || ran.Next.IsZero() {
			t.Errorf("archive_cleanup = %+v", ran)
		}
		// Forgejo sends the year 1 for a task that did not run.
		never := byName(t, tasks, name, "git_gc_repos")
		if never.ExecTimes != 0 || !never.Prev.IsZero() || !never.Next.IsZero() {
			t.Errorf("git_gc_repos = %+v", never)
		}
	})
}

func TestRecordedRepositories(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, _ int, _ *recorded) {
		t.Helper()
		repos := must[[]Repository](t)(c.Repositories(t.Context()))
		name := func(r Repository) string { return r.FullName }
		get := func(full string) Repository { return byName(t, repos, name, full) }

		public := get("root1/public")
		if public.ID == 0 || public.Name != "public" || public.Owner.Login != "root1" ||
			public.DefaultBranch != "main" || !public.HasActions || public.SizeKiB == 0 {
			t.Errorf("root1/public = %+v", public)
		}
		counts := []int64{public.Stars, public.Forks, public.Watchers, public.OpenIssues, public.OpenPulls, public.Releases}
		if !slices.Equal(counts, []int64{1, 1, 1, 1, 1, 1}) {
			t.Errorf("counts of root1/public = %v", counts)
		}
		for full, want := range map[string]string{
			"root1/demo":         "private",
			"root1/public":       "public",
			"secret-org/app":     "internal",
			"limited-org/shared": "public",
		} {
			if got := get(full).Visibility(); got != want {
				t.Errorf("visibility of %s = %q, want %q", full, got, want)
			}
		}
		if !get("root1/empty").Empty || !get("root1/archived").Archived || !get("acme/fork").Fork {
			t.Error("want an empty, an archived and a forked repository")
		}
		// mirror_updated is the last attempt. Other repositories do not have it.
		mirror := get("root1/pull-mirror")
		if !mirror.Mirror || mirror.MirrorUpdated.IsZero() {
			t.Errorf("root1/pull-mirror = %+v", mirror)
		}
		if !public.MirrorUpdated.IsZero() {
			t.Errorf("mirror_updated of root1/public = %v", public.MirrorUpdated)
		}
	})
}

func TestRecordedRuns(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, _ int, _ *recorded) {
		t.Helper()
		ctx := t.Context()
		page := must[RunPage](t)(c.Runs(ctx, "root1", "demo", 1, 50))
		if page.TotalCount != 3 || len(page.Runs) != 3 {
			t.Fatalf("page = %+v", page)
		}
		if !slices.IsSortedFunc(page.Runs, func(a, b Run) int { return int(b.ID - a.ID) }) {
			t.Errorf("the newest run is not first: %+v", page.Runs)
		}
		name := func(r Run) string { return r.WorkflowID }

		// Version 15 sends 1970 and version 17 sends null.
		waiting := byName(t, page.Runs, name, "wait.yml")
		if waiting.Status != StatusWaiting || !waiting.Started.IsZero() || !waiting.Stopped.IsZero() ||
			!waiting.Created.Equal(created) || waiting.PrettyRef != "main" {
			t.Errorf("wait.yml = %+v", waiting)
		}
		// The duration is stopped - started. The field "duration" includes the
		// earlier attempts, so Run does not have it.
		for file, status := range map[string]RunStatus{"good.yml": StatusSuccess, "bad.yml": StatusFailure} {
			r := byName(t, page.Runs, name, file)
			if r.Status != status || !r.Started.Equal(started) || !r.Stopped.Equal(stopped) {
				t.Errorf("%s = %+v", file, r)
			}
		}

		open := must[RunPage](t)(c.Runs(ctx, "root1", "demo", 1, 50, StatusWaiting, StatusRunning, StatusBlocked))
		if len(open.Runs) != 1 || open.Runs[0].Status != StatusWaiting {
			t.Errorf("open runs = %+v", open)
		}
		if r := must[Run](t)(c.Run(ctx, "root1", "demo", 1)); r.ID != 1 || r.Status != StatusSuccess {
			t.Errorf("Run = %+v", r)
		}
	})
}

// A run is large because of the event payload. The client must not keep it, and
// a page with large payloads must not reach a size limit.
func TestRunPayload(t *testing.T) {
	t.Parallel()

	for field := range reflect.TypeFor[Run]().Fields() {
		if tag := field.Tag.Get("json"); tag == "event_payload" || tag == "duration" {
			t.Errorf("Run has the field %q", tag)
		}
	}

	run := `{"id":1,"status":"success","event_payload":"` + strings.Repeat("x", 100<<10) + `"}`
	body := `{"total_count":50,"workflow_runs":[` + strings.Repeat(run+",", 49) + run + `]}`
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/settings/api" {
			_, _ = io.WriteString(w, `{"max_response_items":50}`)
			return
		}
		_, _ = io.WriteString(w, body)
	})
	if page := must[RunPage](t)(c.Runs(t.Context(), "o", "r", 1, 50)); len(page.Runs) != 50 {
		t.Errorf("%d runs", len(page.Runs))
	}
}

func TestRunsLimit(t *testing.T) {
	t.Parallel()

	var got []string
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/settings/api" {
			_, _ = io.WriteString(w, `{"max_response_items":2}`)
			return
		}
		got = append(got, r.URL.RawQuery)
		_, _ = io.WriteString(w, `{"total_count":0,"workflow_runs":null}`)
	})
	page := must[RunPage](t)(c.Runs(t.Context(), "o", "r", 3, 50, StatusSuccess, StatusFailure))
	if len(page.Runs) != 0 {
		t.Errorf("runs = %+v", page.Runs)
	}
	if want := []string{"limit=2&page=3&status=success&status=failure"}; !slices.Equal(got, want) {
		t.Errorf("queries %v, want %v", got, want)
	}
}

func TestRecordedAccounts(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, _ int, _ *recorded) {
		t.Helper()
		ctx := t.Context()
		users := must[[]User](t)(c.Users(ctx))
		login := func(u User) string { return u.Login }
		bob := byName(t, users, login, "bob")
		if bob.ID == 0 || !bob.Active || !bob.ProhibitLogin || !bob.Restricted || !bob.LastLogin.IsZero() {
			t.Errorf("bob = %+v", bob)
		}
		if alice := byName(t, users, login, "alice"); alice.ProhibitLogin || alice.Restricted {
			t.Errorf("alice = %+v", alice)
		}

		orgs := must[[]Organization](t)(c.Organizations(ctx))
		byName(t, orgs, func(o Organization) string { return o.Name }, "secret-org")

		for _, owner := range []string{"root1", "acme"} {
			q := must[Quota](t)(c.OwnerQuota(ctx, owner))
			if q.Used.Size.Repos.Public == 0 {
				t.Errorf("quota of %s = %+v", owner, q)
			}
		}

		mirrors := must[[]PushMirror](t)(c.PushMirrors(ctx, "root1", "demo"))
		if len(mirrors) != 1 || mirrors[0].RemoteName == "" || mirrors[0].LastError == "" || mirrors[0].LastUpdate.IsZero() {
			t.Errorf("push mirrors = %+v", mirrors)
		}
	})
}

// Each quota field has a different value, so a wrong tag shows.
func TestQuotaFields(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"used":{"size":{"repos":{"public":1,"private":2},"git":{"LFS":3},
			"assets":{"attachments":{"issues":4,"releases":5},"artifacts":6,"packages":{"all":7}}}}}`)
	})
	size := must[Quota](t)(c.OwnerQuota(t.Context(), "o")).Used.Size
	got := []int64{
		size.Repos.Public, size.Repos.Private, size.Git.LFS, size.Assets.Attachments.Issues,
		size.Assets.Attachments.Releases, size.Assets.Artifacts, size.Assets.Packages.All,
	}
	if !slices.Equal(got, []int64{1, 2, 3, 4, 5, 6, 7}) {
		t.Errorf("quota = %v", got)
	}
}

// Forgejo has the quota routes only if quota is on.
func TestQuotaEnabled(t *testing.T) {
	t.Parallel()

	const rules, version = "/api/v1/admin/quota/rules", "/api/v1/version"
	tests := []struct {
		name          string
		rules, others int
		on            bool
		failed        func(error) bool
		paths         []string
	}{
		{name: "on", rules: http.StatusOK, others: http.StatusOK, on: true, paths: []string{rules}},
		{name: "off", rules: http.StatusNotFound, others: http.StatusOK, paths: []string{rules, version}},
		// A proxy of a Forgejo that is down.
		{
			name: "all paths absent", rules: http.StatusNotFound, others: http.StatusNotFound,
			failed: IsNotFound, paths: []string{rules, version},
		},
		{name: "forbidden", rules: http.StatusForbidden, failed: IsForbidden, paths: []string{rules}},
	}
	for _, tt := range tests {
		var paths []string
		c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			if r.URL.Path == rules {
				w.WriteHeader(tt.rules)
				_, _ = io.WriteString(w, `[]`)
				return
			}
			w.WriteHeader(tt.others)
			_, _ = io.WriteString(w, versionBody)
		})
		on, err := c.QuotaEnabled(t.Context())
		if on != tt.on || (tt.failed == nil) != (err == nil) || tt.failed != nil && !tt.failed(err) {
			t.Errorf("%s: QuotaEnabled = %v, %v", tt.name, on, err)
		}
		if !slices.Equal(paths, tt.paths) {
			t.Errorf("%s: requests %v", tt.name, paths)
		}
	}
}

// Forgejo sends status 400 for the push mirrors if mirrors are off.
func TestPushMirrorsOff(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	if _, err := c.PushMirrors(t.Context(), "o", "r"); !IsBadRequest(err) || IsNotFound(err) {
		t.Errorf("PushMirrors = %v", err)
	}
}

// Version 15 ignores the filter and sends all users, so the result looks correct.
func TestCountUsersWith2FA(t *testing.T) {
	t.Parallel()
	forEachVersion(t, func(t *testing.T, c *Client, major int, server *recorded) {
		t.Helper()
		ctx := t.Context()
		must[Version](t)(c.Version(ctx))
		server.requests = nil

		n, err := c.CountUsersWith2FA(ctx)
		if major >= 17 {
			if err != nil || n != 0 {
				t.Errorf("CountUsersWith2FA = %d, %v", n, err)
			}
			return
		}
		var unsupported *UnsupportedError
		if !errors.As(err, &unsupported) || !errors.Is(err, errors.ErrUnsupported) || unsupported.MinMajor != 17 {
			t.Errorf("CountUsersWith2FA = %d, %v", n, err)
		}
		if len(server.requests) != 0 {
			t.Errorf("requests %v, want none", server.requests)
		}
	})
}

// Without an earlier Version call, the client asks for the version and not for
// users.
func TestCountUsersWith2FAReadsVersion(t *testing.T) {
	t.Parallel()

	server := &recorded{t: t, dir: "v15"}
	c := newTestClient(t, "", server.ServeHTTP)
	if _, err := c.CountUsersWith2FA(t.Context()); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("CountUsersWith2FA = %v", err)
	}
	if !slices.Equal(server.requests, []string{"/api/v1/version"}) {
		t.Errorf("requests %v", server.requests)
	}
}

func TestCountUsersWith2FAErrors(t *testing.T) {
	t.Parallel()

	for name, handler := range map[string]func(path string) int{
		"no version": func(string) int { return http.StatusForbidden },
		"no users": func(path string) int {
			if path == "/api/v1/version" {
				return http.StatusOK
			}
			return http.StatusForbidden
		},
		"no total count": func(string) int { return http.StatusOK },
	} {
		c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(handler(r.URL.Path))
			_, _ = io.WriteString(w, versionBody)
		})
		if _, err := c.CountUsersWith2FA(context.Background()); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
