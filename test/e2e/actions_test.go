//go:build e2e

package e2e

// Steps of TestExporter for the collectors "actions" and "repositories".

import (
	"fmt"
	"testing"

	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

const (
	runsRepo = "e2e-runs"
	runsName = forgejotest.AdminUser + "/" + runsRepo
)

func completedRuns(workflow, status string) string {
	return fmt.Sprintf("forgejo_actions_runs_completed_total{repository=%q,workflow=%q,status=%q}",
		runsName, workflow, status)
}

func lastRunSuccess(workflow string) string {
	return fmt.Sprintf("forgejo_actions_workflow_last_run_success{repository=%q,workflow=%q}",
		runsName, workflow)
}

func dispatch(t *testing.T, workflows ...string) {
	t.Helper()
	for _, workflow := range workflows {
		if err := server.DispatchWorkflow(t.Context(), forgejotest.AdminUser, runsRepo, workflow); err != nil {
			t.Fatal(err)
		}
	}
}

// runsAreCounted makes a repository with two workflows and checks the counters.
func runsAreCounted(t *testing.T) {
	ctx := t.Context()
	if _, err := server.StartRunner(ctx, "e2e-runner"); err != nil {
		t.Fatal(err)
	}
	if err := server.CreateRepo(ctx, runsRepo); err != nil {
		t.Fatal(err)
	}
	for workflow, command := range map[string]string{"good.yml": "true", "bad.yml": "false"} {
		content := forgejotest.Workflow("job", forgejotest.RunnerLabel, command)
		if err := server.CreateWorkflow(ctx, forgejotest.AdminUser, runsRepo, workflow, content); err != nil {
			t.Fatal(err)
		}
	}
	await(t, fmt.Sprintf("count(forgejo_repository_info{repository=%q})", runsName), "1")

	dispatch(t, "good.yml", "bad.yml")
	await(t, completedRuns("good.yml", "success"), "1")
	await(t, completedRuns("bad.yml", "failure"), "1")
	await(t, completedRuns("good.yml", "failure"), "0")
	await(t, lastRunSuccess("good.yml"), "1")
	await(t, lastRunSuccess("bad.yml"), "0")

	dispatch(t, "good.yml")
	await(t, completedRuns("good.yml", "success"), "2")
	await(t, fmt.Sprintf("increase(%s[5m]) > bool 0", completedRuns("good.yml", "success")), "1")
	await(t, fmt.Sprintf("forgejo_actions_run_duration_seconds_count{repository=%q,workflow=%q}",
		runsName, "good.yml"), "2")
	await(t, fmt.Sprintf("forgejo_actions_run_queue_seconds_count{repository=%q}", runsName), "3")
	await(t, `forgejo_exporter_collector_success{collector="actions"}`, "1")
	await(t, `forgejo_exporter_collector_success{collector="repositories"}`, "1")
}

// countersStay is for the time when Forgejo is down. The counters keep their
// values. The gauges of old data go away.
func countersStay(t *testing.T) {
	t.Helper()
	await(t, `forgejo_exporter_collector_success{collector="actions"}`, "0")
	await(t, "count(forgejo_actions_workflow_last_run_success) or vector(0)", "0")
	await(t, "count(forgejo_repository_info) or vector(0)", "0")
	await(t, completedRuns("good.yml", "success"), "2")
	await(t, completedRuns("bad.yml", "failure"), "1")
}

// runsAreCountedAfterRestart checks that the exporter continues.
func runsAreCountedAfterRestart(t *testing.T) {
	await(t, `forgejo_exporter_collector_success{collector="actions"}`, "1")
	await(t, lastRunSuccess("bad.yml"), "0")
	await(t, completedRuns("good.yml", "success"), "2")

	dispatch(t, "good.yml")
	await(t, completedRuns("good.yml", "success"), "3")
	await(t, completedRuns("bad.yml", "failure"), "1")
}
