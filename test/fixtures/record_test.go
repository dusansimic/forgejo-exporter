//go:build fixtures

// Package fixtures records the replies of a real Forgejo for the unit tests of
// internal/forgejo. It is a test only so that it can use forgejotest. Run it
// with "mise run record-fixtures".
package fixtures

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

const (
	admin = forgejotest.AdminUser
	// repo has the workflows and the push mirror.
	repo        = "demo"
	waitTimeout = 3 * time.Minute
)

func TestRecord(t *testing.T) {
	t.Parallel()
	versions, err := forgejotest.Versions()
	if err != nil {
		t.Fatal(err)
	}
	root, err := forgejotest.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		if !v.Required {
			continue
		}
		t.Run(v.Name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(root, "internal", "forgejo", "testdata", v.Name)
			record(t, v, dir)
		})
	}
}

// recorder keeps the body of the last reply.
type recorder struct {
	mu   sync.Mutex
	last []byte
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
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = body
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

type session struct {
	t        *testing.T
	ctx      context.Context
	dir      string
	forgejo  *forgejotest.Forgejo
	client   *forgejo.Client
	recorder *recorder
}

// check stops the test on an error.
func (s *session) check(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

// save writes the last reply, after the call that got it.
func (s *session) save(name string, callErr error) {
	s.t.Helper()
	s.check(callErr)
	s.recorder.mu.Lock()
	defer s.recorder.mu.Unlock()
	content, err := normalize(name, s.recorder.last)
	s.check(err)
	s.check(os.WriteFile(filepath.Join(s.dir, name+".json"), content, 0o600))
}

func record(t *testing.T, version forgejotest.Version, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	t.Cleanup(cancel)

	env, err := forgejotest.NewEnv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if t.Failed() {
			logs := filepath.Join(os.TempDir(), "forgejo-fixtures-"+version.Name)
			t.Log("container logs:", logs, env.DumpLogs(ctx, logs))
		}
		if err := env.Close(ctx); err != nil {
			t.Error(err)
		}
	})

	f, err := env.StartForgejo(ctx, forgejotest.ForgejoOptions{
		Version: version,
		// The push mirror and the pull mirror use local addresses.
		Env: forgejotest.LocalMirrorEnv(),
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := f.CreateToken(ctx, "read:admin", "read:repository")
	if err != nil {
		t.Fatal(err)
	}
	url, err := f.URL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	client, err := forgejo.NewClient(forgejo.Options{BaseURL: url, Token: token, UserAgent: "fixtures", Transport: rec})
	if err != nil {
		t.Fatal(err)
	}
	s := &session{t: t, ctx: ctx, dir: dir, forgejo: f, client: client, recorder: rec}

	s.check(os.RemoveAll(dir))
	s.check(os.MkdirAll(dir, 0o750))

	// Before there is a job, the queue is null and not an empty list.
	_, err = client.Jobs(ctx)
	s.save("jobs_empty", err)

	s.createData()
	s.recordAll()
}

// api sends a request as the administrator.
func (s *session) api(method, path string, body any) {
	s.t.Helper()
	s.check(s.forgejo.API(s.ctx, method, path, body, nil))
}

// createData makes data for each endpoint. The order is fixed, so that the IDs
// are the same in each recording.
func (s *session) createData() {
	s.t.Helper()
	f, ctx := s.forgejo, s.ctx

	s.check(f.CreateUser(ctx, "alice"))
	s.check(f.CreateUser(ctx, "bob"))
	s.api(http.MethodPatch, "/api/v1/admin/users/bob", map[string]any{
		"login_name": "bob", "source_id": 0, "prohibit_login": true, "restricted": true,
	})
	s.check(f.CreateOrgWithVisibility(ctx, "acme", "public"))
	s.check(f.CreateOrgWithVisibility(ctx, "limited-org", "limited"))
	s.check(f.CreateOrgWithVisibility(ctx, "secret-org", "private"))

	for _, o := range []forgejotest.RepoOptions{
		{Owner: admin, Name: repo, Private: true},
		{Owner: admin, Name: "public"},
		{Owner: admin, Name: "empty", Empty: true},
		{Owner: admin, Name: "archived"},
		{Owner: "acme", Name: "tools"},
		{Owner: "limited-org", Name: "shared"},
		// A public repository of a private organization is "internal".
		{Owner: "secret-org", Name: "app"},
	} {
		s.check(f.CreateRepository(ctx, o))
	}
	s.api(http.MethodPatch, "/api/v1/repos/"+admin+"/archived", map[string]any{"archived": true})

	public := "/api/v1/repos/" + admin + "/public"
	s.api(http.MethodPost, public+"/issues", map[string]any{"title": "An issue"})
	s.api(http.MethodPost, public+"/contents/change.txt", map[string]any{
		"content": "Y2hhbmdlCg==", "message": "change", "branch": "main", "new_branch": "change",
	})
	s.api(http.MethodPost, public+"/pulls", map[string]any{"title": "A change", "head": "change", "base": "main"})
	s.api(http.MethodPost, public+"/releases", map[string]any{"tag_name": "v1.0.0", "name": "v1.0.0"})
	s.api(http.MethodPut, "/api/v1/user/starred/"+admin+"/public", nil)
	s.api(http.MethodPost, public+"/forks", map[string]any{"organization": "acme", "name": "fork"})
	s.api(http.MethodPost, "/api/v1/repos/migrate", map[string]any{
		"clone_addr": "http://localhost:3000/" + admin + "/public.git",
		"repo_name":  "pull-mirror", "repo_owner": admin, "mirror": true,
	})

	s.check(f.AddFailingPushMirror(ctx, admin, repo))

	// One runner that works, and runners of an organization and of a repository
	// that are offline.
	_, err := f.StartRunner(ctx, "runner")
	s.check(err)
	s.check(f.RegisterRunner(ctx, "org-runner", "acme"))
	s.check(f.RegisterRunner(ctx, "repo-runner", admin+"/"+repo))

	workflows := []struct{ file, job, runsOn, command string }{
		{file: "good.yml", job: "good", runsOn: forgejotest.RunnerLabel, command: "true"},
		{file: "bad.yml", job: "bad", runsOn: forgejotest.RunnerLabel, command: "false"},
		// No runner has this label, so the job waits.
		{file: "wait.yml", job: "wait", runsOn: "nolabel", command: "true"},
	}
	for _, w := range workflows {
		s.check(f.CreateWorkflow(ctx, admin, repo, w.file, forgejotest.Workflow(w.job, w.runsOn, w.command)))
	}
	for _, w := range workflows {
		s.check(f.DispatchWorkflow(ctx, admin, repo, w.file))
	}
}

// waitForData waits for the work that Forgejo does in the background.
func (s *session) waitForData() (successID int64) {
	s.t.Helper()
	s.check(forgejotest.Eventually(s.ctx, waitTimeout, func(ctx context.Context) error {
		page, err := s.client.Runs(ctx, admin, repo, 1, 50)
		if err != nil {
			return err
		}
		statuses := map[string]forgejo.RunStatus{}
		for _, r := range page.Runs {
			statuses[r.WorkflowID] = r.Status
			if r.WorkflowID == "good.yml" {
				successID = r.ID
			}
		}
		want := map[string]forgejo.RunStatus{
			"good.yml": forgejo.StatusSuccess, "bad.yml": forgejo.StatusFailure, "wait.yml": forgejo.StatusWaiting,
		}
		if fmt.Sprint(statuses) != fmt.Sprint(want) {
			return fmt.Errorf("runs are %v", statuses)
		}

		mirrors, err := s.client.PushMirrors(ctx, admin, repo)
		if err != nil {
			return err
		}
		if len(mirrors) != 1 || mirrors[0].LastError == "" {
			return errors.New("the push mirror has no error yet")
		}

		// A runner is "active" for some seconds after a job.
		runners, err := s.client.Runners(ctx)
		if err != nil {
			return err
		}
		for _, r := range runners {
			if r.Name == "runner" && r.Status != "idle" {
				return fmt.Errorf("the runner is %s", r.Status)
			}
		}

		repos, err := s.client.Repositories(ctx)
		if err != nil {
			return err
		}
		for _, r := range repos {
			if r.FullName == admin+"/public" &&
				(r.OpenIssues != 1 || r.OpenPulls != 1 || r.Releases != 1 || r.Stars != 1 || r.Forks != 1) {
				return fmt.Errorf("counts of %s are not ready: %+v", r.FullName, r)
			}
		}
		return nil
	}))
	return successID
}

func (s *session) recordAll() {
	s.t.Helper()
	successID := s.waitForData()
	ctx, c := s.ctx, s.client

	v, err := c.Version(ctx)
	s.save("version", err)
	_, err = c.Healthy(ctx)
	s.save("healthz", err)
	_, err = c.Settings(ctx)
	s.save("settings_api", err)
	_, err = c.Runners(ctx)
	s.save("runners", err)
	_, err = c.Jobs(ctx)
	s.save("jobs", err)
	_, err = c.CronTasks(ctx)
	s.save("cron", err)
	_, err = c.Repositories(ctx)
	s.save("repos_search", err)
	_, err = c.Runs(ctx, admin, repo, 1, 50)
	s.save("runs", err)
	_, err = c.Runs(ctx, admin, repo, 1, 50, forgejo.StatusWaiting, forgejo.StatusRunning, forgejo.StatusBlocked)
	s.save("runs_open", err)
	_, err = c.Run(ctx, admin, repo, successID)
	s.save("run", err)
	_, err = c.Users(ctx)
	s.save("users", err)
	_, err = c.Organizations(ctx)
	s.save("orgs", err)
	_, err = c.OwnerQuota(ctx, admin)
	s.save("quota_user", err)
	_, err = c.OwnerQuota(ctx, "acme")
	s.save("quota_org", err)
	_, err = c.PushMirrors(ctx, admin, repo)
	s.save("push_mirrors", err)
	if v.Major >= 17 {
		_, err = c.CountUsersWith2FA(ctx)
		s.save("users_2fa", err)
	}
}

var (
	timePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)
	hexPattern  = regexp.MustCompile(`\b[0-9a-f]{40}\b`)
	// fixedTimes replaces the times that are set. The forms of "not set" stay.
	fixedTimes = map[string]string{
		"created": "2026-01-01T10:00:00Z",
		"started": "2026-01-01T10:00:05Z",
		"stopped": "2026-01-01T10:00:20Z",
		"prev":    "2026-01-01T09:00:00Z",
		"next":    "2026-01-02T09:00:00Z",
	}
)

// normalize removes the parts that change from one recording to the next, and
// the large parts that the client does not read.
func normalize(name string, body []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode the reply: %w", err)
	}
	// Forgejo sorts runners by the time of the last contact.
	if runners, ok := value.([]any); ok && name == "runners" {
		slices.SortFunc(runners, func(a, b any) int { return cmp.Compare(id(a), id(b)) })
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	// The encoder sorts the keys of objects.
	err := encoder.Encode(clean("", value, strings.HasPrefix(name, "quota")))
	return out.Bytes(), err
}

// id is the field "id" of an object.
func id(value any) string {
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	return fmt.Sprint(object["id"])
}

func clean(key string, value any, quota bool) any {
	switch v := value.(type) {
	case map[string]any:
		for k, item := range v {
			v[k] = clean(k, item, quota)
		}
		// Forgejo omits a duration of 0, for example when a run starts and stops
		// in the same second.
		if _, isRun := v["workflow_id"]; isRun {
			delete(v, "duration")
			if stopped, _ := v["stopped"].(string); stopped == fixedTimes["stopped"] {
				v["duration"] = json.Number("15000000000")
			}
		}
		// Forgejo computes the size of a repository later, and Git objects have
		// times, so their size changes.
		if _, ok := v["size"].(json.Number); ok {
			v["size"] = json.Number("24")
		}
		return v
	case []any:
		for i, item := range v {
			v[i] = clean(key, item, quota)
		}
		return v
	case json.Number:
		return cleanNumber(key, v, quota)
	case string:
		return cleanString(key, v)
	default:
		return v
	}
}

// cleanNumber keeps 0 and replaces other numbers that change.
func cleanNumber(key string, v json.Number, quota bool) json.Number {
	switch {
	case v.String() == "0":
		return v
	case quota:
		return "24576"
	}
	if key == "exec_times" {
		return "1"
	}
	return v
}

func cleanString(key, v string) any {
	switch {
	case v == "":
		return v
	case timePattern.MatchString(v):
		if strings.HasPrefix(v, "0001-") || strings.HasPrefix(v, "1970-01-01T") {
			return v
		}
		if fixed, ok := fixedTimes[key]; ok {
			return fixed
		}
		return "2026-01-01T10:00:00Z"
	}
	switch key {
	case "event_payload":
		return `{"note":"the event payload is removed"}`
	case "uuid", "handle":
		return "00000000-0000-0000-0000-000000000000"
	case "remote_name":
		return "remote_mirror_fixture"
	case "last_error":
		return "the push failed (the text is removed)"
	case "public_key":
		return ""
	case "language": // Forgejo computes it later.
		return ""
	}
	return hexPattern.ReplaceAllString(v, strings.Repeat("0", 40))
}
