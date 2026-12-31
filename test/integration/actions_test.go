//go:build integration

package integration

// Tests of the background collectors "actions" and "repositories". The tests
// call Pass, so that no timer is in the way.

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/collector"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

const (
	runTimeout = 3 * time.Minute
	// stableTime is long enough for some full passes.
	stableTime = 3 * time.Second
	admin      = forgejotest.AdminUser
)

// actionsRunner starts one runner on server for all tests of this file.
var actionsRunner = sync.OnceValue(func() error {
	_, err := server.StartRunner(context.Background(), "actions-runner")
	return err
})

type collectors struct {
	actions      *collector.Actions
	repositories *collector.Repositories
	registry     *prometheus.Registry
}

// startCollectors makes the collectors as the exporter does. For the counters,
// the exporter starts now. include selects the repositories of the test.
func startCollectors(t *testing.T, f *forgejotest.Forgejo, include string) *collectors {
	t.Helper()
	client, _ := recordingClient(t, f)
	shared := collector.NewShared(client, 4, time.Second, collector.RepositoryFilter{
		Include: regexp.MustCompile("^(?:" + include + ")$"),
	})
	c := &collectors{
		actions:      collector.NewActions(shared, time.Second, time.Second, slog.New(slog.DiscardHandler)),
		repositories: collector.NewRepositories(shared, time.Second),
		registry:     prometheus.NewPedanticRegistry(),
	}
	c.registry.MustRegister(c.actions, c.repositories)
	return c
}

// pass does one pass of each collector and gives all series. The key is the text
// form of a series. A histogram gives only _count.
func (c *collectors) pass(t *testing.T) map[string]float64 {
	t.Helper()
	check(t, c.repositories.Pass(t.Context()))
	check(t, c.actions.Pass(t.Context()))

	families, err := c.registry.Gather()
	check(t, err)
	out := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			labels := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", l.GetName(), l.GetValue()))
			}
			set := "{" + strings.Join(labels, ",") + "}"
			switch {
			case m.GetHistogram() != nil:
				out[family.GetName()+"_count"+set] = float64(m.GetHistogram().GetSampleCount())
			case m.GetCounter() != nil:
				out[family.GetName()+set] = m.GetCounter().GetValue()
			default:
				out[family.GetName()+set] = m.GetGauge().GetValue()
			}
		}
	}
	return out
}

// differences compares some series. -1 means that the series must be absent.
func differences(got, want map[string]float64) error {
	var wrong []string
	for series, value := range want {
		actual, ok := got[series]
		switch {
		case value == -1 && ok:
			wrong = append(wrong, fmt.Sprintf("%s = %v, want no series", series, actual))
		case value != -1 && !ok:
			wrong = append(wrong, fmt.Sprintf("%s is absent, want %v", series, value))
		case value != -1 && actual != value:
			wrong = append(wrong, fmt.Sprintf("%s = %v, want %v", series, actual, value))
		}
	}
	if len(wrong) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(wrong, "\n"))
}

// await does passes until the series have the wanted values.
func (c *collectors) await(t *testing.T, want map[string]float64) {
	t.Helper()
	check(t, forgejotest.Eventually(t.Context(), runTimeout, func(context.Context) error {
		// The deadline of Eventually must not stop a pass in the middle.
		return differences(c.pass(t), want) //nolint:contextcheck // See above.
	}))
}

// stays does more passes and checks that no value changes. It finds a run that
// counts two times.
func (c *collectors) stays(t *testing.T, want map[string]float64) {
	t.Helper()
	ticker := time.NewTicker(forgejotest.PollInterval)
	defer ticker.Stop()
	for end := time.Now().Add(stableTime); time.Now().Before(end); <-ticker.C {
		if err := differences(c.pass(t), want); err != nil {
			t.Fatal(err)
		}
	}
}

func completedRuns(repo, workflow, status string) string {
	return fmt.Sprintf("forgejo_actions_runs_completed_total{repository=%q,status=%q,workflow=%q}",
		repo, status, workflow)
}

// runCounts gives the four counters of a workflow.
func runCounts(want map[string]float64, repo, workflow string, success, failure float64) {
	want[completedRuns(repo, workflow, "success")] = success
	want[completedRuns(repo, workflow, "failure")] = failure
	want[completedRuns(repo, workflow, "cancelled")] = 0
	want[completedRuns(repo, workflow, "skipped")] = 0
}

func lastRunSuccess(repo, workflow string) string {
	return fmt.Sprintf("forgejo_actions_workflow_last_run_success{repository=%q,workflow=%q}", repo, workflow)
}

func repositoryInfo(repo string) string {
	return fmt.Sprintf(`forgejo_repository_info{archived="false",fork="false",mirror="false",`+
		`repository=%q,visibility="private"}`, repo)
}

const runsSkipped = "forgejo_exporter_runs_skipped_total{}"

// addWorkflow commits a workflow with one job that runs the command.
func addWorkflow(t *testing.T, f *forgejotest.Forgejo, owner, repo, name, command string) {
	t.Helper()
	check(t, f.CreateWorkflow(t.Context(), owner, repo, name+".yml",
		forgejotest.Workflow(name, forgejotest.RunnerLabel, command)))
}

func dispatch(t *testing.T, f *forgejotest.Forgejo, owner, repo string, names ...string) {
	t.Helper()
	for _, name := range names {
		check(t, f.DispatchWorkflow(t.Context(), owner, repo, name+".yml"))
	}
}

// waitRuns waits until the repository of admin has n runs and all of them are complete.
func waitRuns(t *testing.T, f *forgejotest.Forgejo, repo string, n int) {
	t.Helper()
	path := "/api/v1/repos/" + admin + "/" + repo + "/actions/runs?page=1&limit=1"
	done := path + "&status=success&status=failure&status=cancelled&status=skipped"
	check(t, forgejotest.Eventually(t.Context(), runTimeout, func(ctx context.Context) error {
		for _, p := range []string{path, done} {
			var runs struct {
				TotalCount int `json:"total_count"`
			}
			if err := f.API(ctx, http.MethodGet, p, nil, &runs); err != nil {
				return err
			}
			if runs.TotalCount != n {
				return fmt.Errorf("%s has %d runs, want %d", p, runs.TotalCount, n)
			}
		}
		return nil
	}))
}

func TestActionsCounters(t *testing.T) {
	t.Parallel()
	const repo = "actions-count"
	full := admin + "/" + repo
	check(t, actionsRunner())
	check(t, server.CreateRepo(t.Context(), repo))
	addWorkflow(t, server, admin, repo, "good", "true")
	addWorkflow(t, server, admin, repo, "bad", "false")
	addWorkflow(t, server, admin, repo, "slow", "sleep 10")

	// These runs are complete before the start, so they do not count.
	dispatch(t, server, admin, repo, "good", "bad")
	waitRuns(t, server, repo, 2)
	// This run is open at the start, so it counts.
	dispatch(t, server, admin, repo, "slow")

	c := startCollectors(t, server, full)
	atStart := map[string]float64{
		lastRunSuccess(full, "good.yml"): 1,
		lastRunSuccess(full, "bad.yml"):  0,
		lastRunSuccess(full, "slow.yml"): -1,
		repositoryInfo(full):             1,
		runsSkipped:                      0,
	}
	for _, workflow := range []string{"good.yml", "bad.yml", "slow.yml"} {
		runCounts(atStart, full, workflow, 0, 0)
	}
	check(t, differences(c.pass(t), atStart))

	dispatch(t, server, admin, repo, "good", "good", "bad")
	waitRuns(t, server, repo, 6)

	want := map[string]float64{
		lastRunSuccess(full, "good.yml"): 1,
		lastRunSuccess(full, "bad.yml"):  0,
		lastRunSuccess(full, "slow.yml"): 1,
		runsSkipped:                      0,
		fmt.Sprintf("forgejo_actions_run_queue_seconds_count{repository=%q}", full): 4,
	}
	runCounts(want, full, "good.yml", 2, 0)
	runCounts(want, full, "bad.yml", 0, 1)
	runCounts(want, full, "slow.yml", 1, 0)
	for workflow, runs := range map[string]float64{"good.yml": 2, "bad.yml": 1, "slow.yml": 1} {
		want[fmt.Sprintf("forgejo_actions_run_duration_seconds_count{repository=%q,workflow=%q}",
			full, workflow)] = runs
	}
	c.await(t, want)
	c.stays(t, want)
}

func TestActionsRenameAndDelete(t *testing.T) {
	t.Parallel()
	const before, after = "actions-rename", "actions-renamed"
	oldName, newName := admin+"/"+before, admin+"/"+after
	check(t, actionsRunner())
	check(t, server.CreateRepo(t.Context(), before))
	addWorkflow(t, server, admin, before, "good", "true")

	c := startCollectors(t, server, oldName+"|"+newName)
	c.await(t, map[string]float64{repositoryInfo(oldName): 1})
	dispatch(t, server, admin, before, "good")
	c.await(t, map[string]float64{completedRuns(oldName, "good.yml", "success"): 1})

	check(t, server.API(t.Context(), http.MethodPatch, "/api/v1/repos/"+oldName,
		map[string]any{"name": after}, nil))
	c.await(t, map[string]float64{
		completedRuns(oldName, "good.yml", "success"): -1,
		lastRunSuccess(oldName, "good.yml"):           -1,
		repositoryInfo(oldName):                       -1,
		completedRuns(newName, "good.yml", "success"): 1,
		lastRunSuccess(newName, "good.yml"):           1,
		repositoryInfo(newName):                       1,
	})

	dispatch(t, server, admin, after, "good")
	twice := map[string]float64{completedRuns(newName, "good.yml", "success"): 2, runsSkipped: 0}
	c.await(t, twice)
	c.stays(t, twice)

	check(t, server.API(t.Context(), http.MethodDelete, "/api/v1/repos/"+newName, nil, nil))
	c.await(t, map[string]float64{
		completedRuns(newName, "good.yml", "success"): -1,
		lastRunSuccess(newName, "good.yml"):           -1,
		repositoryInfo(newName):                       -1,
	})
}

// Private repositories of another user and of a private organization have
// metrics, because the token is of an administrator.
func TestActionsPrivateRepositories(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const user, org, repo = "actions-user", "actions-private-org", "hidden"
	ofUser, ofOrg := user+"/"+repo, org+"/"+repo
	check(t, actionsRunner())
	check(t, server.CreateUser(ctx, user))
	check(t, server.API(ctx, http.MethodPost, "/api/v1/admin/users/"+user+"/repos", map[string]any{
		"name": repo, "private": true, "auto_init": true, "default_branch": "main",
	}, nil))
	check(t, server.CreateOrgWithVisibility(ctx, org, "private"))
	check(t, server.CreateRepository(ctx, forgejotest.RepoOptions{Owner: org, Name: repo, Private: true}))
	addWorkflow(t, server, user, repo, "good", "true")
	addWorkflow(t, server, org, repo, "good", "true")

	c := startCollectors(t, server, ofUser+"|"+ofOrg)
	c.await(t, map[string]float64{repositoryInfo(ofUser): 1, repositoryInfo(ofOrg): 1})
	dispatch(t, server, user, repo, "good")
	dispatch(t, server, org, repo, "good")

	want := map[string]float64{}
	runCounts(want, ofUser, "good.yml", 1, 0)
	runCounts(want, ofOrg, "good.yml", 1, 0)
	c.await(t, want)
}

// The counts stay exact when a page has only 2 items. This test needs its own
// Forgejo, because a runner on "paged" changes the result of the paging test.
func TestActionsSmallPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	env, err := forgejotest.NewEnv(ctx)
	check(t, err)
	t.Cleanup(func() {
		if t.Failed() {
			dir := filepath.Join(cmp.Or(os.Getenv("TEST_LOG_DIR"), os.TempDir()), "small-pages")
			if err := env.DumpLogs(context.Background(), dir); err != nil {
				t.Error(err)
			}
			t.Log("container logs are in", dir)
		}
		if err := env.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	f, err := env.StartForgejo(ctx, forgejotest.ForgejoOptions{
		Env: map[string]string{"FORGEJO__api__MAX_RESPONSE_ITEMS": "2"},
	})
	check(t, err)
	_, err = f.StartRunner(ctx, "runner")
	check(t, err)

	const repo = "pages-0"
	full := admin + "/" + repo
	// Three repositories, so that the list also has two pages.
	for i := range 3 {
		check(t, f.CreateRepo(ctx, "pages-"+strconv.Itoa(i)))
	}
	addWorkflow(t, f, admin, repo, "good", "true")
	addWorkflow(t, f, admin, repo, "slow", "sleep 5")

	dispatch(t, f, admin, repo, "good", "good", "good")
	waitRuns(t, f, repo, 3)
	// Three open runs at the start are two pages.
	dispatch(t, f, admin, repo, "slow", "slow", "slow")

	c := startCollectors(t, f, admin+"/pages-.*")
	atStart := map[string]float64{
		repositoryInfo(admin + "/pages-0"): 1,
		repositoryInfo(admin + "/pages-1"): 1,
		repositoryInfo(admin + "/pages-2"): 1,
	}
	runCounts(atStart, full, "good.yml", 0, 0)
	runCounts(atStart, full, "slow.yml", 0, 0)
	check(t, differences(c.pass(t), atStart))

	// Five new runs complete between two passes. They are three pages.
	dispatch(t, f, admin, repo, "good", "good", "good", "good", "good")
	waitRuns(t, f, repo, 11)

	want := map[string]float64{runsSkipped: 0}
	runCounts(want, full, "good.yml", 5, 0)
	runCounts(want, full, "slow.yml", 3, 0)
	c.await(t, want)
	c.stays(t, want)
}
