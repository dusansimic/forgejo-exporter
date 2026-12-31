//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// offlineTimeout is longer than the 1 minute after which Forgejo shows a runner
// as offline.
const offlineTimeout = 3 * time.Minute

// stopRunner starts a runner and stops it when Prometheus shows it as online. It
// gives the query for that runner.
func stopRunner(t *testing.T) string {
	t.Helper()
	const name = "e2e-stopped-runner"
	online := `forgejo_actions_runner_online{runner_name="` + name + `"}`

	runner, err := server.StartRunner(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	await(t, online, "1")
	if err := runner.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	return online
}

// awaitFor waits until the query gives exactly one series with a good value.
func awaitFor(t *testing.T, timeout time.Duration, expr string, good func(float64) bool) float64 {
	t.Helper()
	var value float64
	err := forgejotest.Eventually(t.Context(), timeout, func(ctx context.Context) error {
		samples, err := query(ctx, expr)
		if err != nil {
			return err
		}
		if len(samples) != 1 {
			return fmt.Errorf("%s gives %v, want one series", expr, samples)
		}
		if value, err = strconv.ParseFloat(samples[0].value, 64); err != nil {
			return err
		}
		if !good(value) {
			return fmt.Errorf("%s = %v", expr, value)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func testWaitingJob(t *testing.T) {
	ctx := t.Context()
	// No runner has this label.
	const repo, label = "e2e-queue", "e2e-nolabel"
	for _, err := range []error{
		server.CreateRepo(ctx, repo),
		server.CreateWorkflow(ctx, forgejotest.AdminUser, repo, "wait.yml",
			forgejotest.Workflow("wait", label, "true")),
		server.DispatchWorkflow(ctx, forgejotest.AdminUser, repo, "wait.yml"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	await(t, `forgejo_actions_jobs{status="waiting",runs_on="`+label+`"}`, "1")
	wait := `forgejo_actions_job_oldest_wait_seconds{runs_on="` + label + `"}`
	first := awaitFor(t, queryTimeout, wait, func(value float64) bool { return value >= 0 })
	awaitFor(t, queryTimeout, wait, func(value float64) bool { return value > first })
}
