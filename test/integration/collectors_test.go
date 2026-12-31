//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/collector"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// series is one gathered value with its labels.
type series struct {
	name   string
	labels map[string]string
	value  float64
}

type snapshot []series

// gather does one scrape of the registry.
func gather(registry *prometheus.Registry) (snapshot, error) {
	families, err := registry.Gather()
	if err != nil {
		return nil, err
	}
	var all snapshot
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			value := metric.GetGauge().GetValue() + metric.GetCounter().GetValue()
			all = append(all, series{name: family.GetName(), labels: labels, value: value})
		}
	}
	return all, nil
}

// get gives the one series of the name that has the label.
func (s snapshot) get(name, label, value string) (series, error) {
	var found []series
	for _, item := range s {
		if item.name == name && item.labels[label] == value {
			found = append(found, item)
		}
	}
	if len(found) != 1 {
		return series{}, fmt.Errorf("%d series of %s with %s=%q", len(found), name, label, value)
	}
	return found[0], nil
}

// want checks the value of one series.
func (s snapshot) want(name, label, value string, want float64) error {
	got, err := s.get(name, label, value)
	if err == nil && got.value != want {
		err = fmt.Errorf("%s{%s=%q} = %v, want %v", name, label, value, got.value, want)
	}
	return err
}

// job gives the series of the queue with one status and runs_on value.
func (s snapshot) job(status, runsOn string) (float64, bool) {
	for _, item := range s {
		if item.name == "forgejo_actions_jobs" && item.labels["status"] == status && item.labels["runs_on"] == runsOn {
			return item.value, true
		}
	}
	return 0, false
}

func TestLiveCollectors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		repo   = "live-queue"
		runner = "live-runner"
		// No runner has this label. Only this test uses it.
		label = "live-nolabel"
		// A task with no schedule. Only this test starts it.
		task = "delete_repo_archives"

		lastRun    = "forgejo_cron_task_last_run_timestamp_seconds"
		nextRun    = "forgejo_cron_task_next_run_timestamp_seconds"
		executions = "forgejo_cron_task_executions_total"
		success    = "forgejo_exporter_collector_success"
		oldestWait = "forgejo_actions_job_oldest_wait_seconds"
	)

	client := newClient(t, newToken(t, "read:admin", "read:repository"))
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector.NewLive(slog.New(slog.DiscardHandler), collector.NewStatus(),
		collector.LiveTimeout, collector.NewRunners(client), collector.NewCron(client)))
	await := func(check func(snapshot) error) {
		t.Helper()
		err := forgejotest.Eventually(ctx, 2*time.Minute, func(context.Context) error {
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

	// Before the start of the task by hand: it has no schedule and no run.
	await(func(s snapshot) error {
		if _, err := s.get(lastRun, "task", task); err == nil {
			return errors.New("the task has a last run already")
		}
		if _, err := s.get(nextRun, "task", task); err == nil {
			return errors.New("a task with no schedule has a next run")
		}
		return errors.Join(s.want(executions, "task", task, 0),
			s.want(success, "collector", "runners", 1), s.want(success, "collector", "cron", 1))
	})

	started := time.Now()
	check(t, server.API(ctx, http.MethodPost, "/api/v1/admin/cron/"+task, nil, nil))
	if _, err := server.StartRunner(ctx, runner); err != nil {
		t.Fatal(err)
	}
	check(t, server.CreateRepo(ctx, repo))
	check(t, server.CreateWorkflow(ctx, forgejotest.AdminUser, repo, "wait.yml",
		forgejotest.Workflow("wait", label, "true")))
	check(t, server.DispatchWorkflow(ctx, forgejotest.AdminUser, repo, "wait.yml"))

	await(func(s snapshot) error {
		info, err := s.get("forgejo_actions_runner_info", "runner_name", runner)
		if err != nil {
			return err
		}
		if info.labels["scope"] != "instance" || info.labels["labels"] != forgejotest.RunnerLabel ||
			!strings.HasPrefix(info.labels["version"], "v12.") {
			return fmt.Errorf("runner info %v", info.labels)
		}
		var online float64
		for _, item := range s {
			if item.name == "forgejo_actions_runners" && item.labels["scope"] == "instance" &&
				item.labels["status"] != "offline" {
				online += item.value
			}
		}
		if online < 1 {
			return errors.New("no runner of the instance is online")
		}

		waiting, ok := s.job("waiting", label)
		running, _ := s.job("running", label)
		if !ok || waiting != 1 || running != 0 {
			return fmt.Errorf("%v jobs wait and %v run", waiting, running)
		}
		wait, err := s.get(oldestWait, "runs_on", label)
		if err != nil {
			return err
		}
		if wait.value <= 0 {
			return errors.New("the wait time does not increase yet")
		}
		return s.want("forgejo_actions_runner_online", "runner_name", runner, 1)
	})

	// Forgejo gives times in whole seconds or better, so allow some seconds.
	near := func(seconds float64) bool {
		return seconds >= float64(started.Unix()-5) && seconds <= float64(time.Now().Unix()+5)
	}
	await(func(s snapshot) error {
		last, err := s.get(lastRun, "task", task)
		if err != nil {
			return err
		}
		if !near(last.value) {
			return fmt.Errorf("last run %v, started at %v", last.value, started.Unix())
		}
		// "update_mirrors" runs every 10 minutes.
		next, err := s.get(nextRun, "task", "update_mirrors")
		if err != nil {
			return err
		}
		now := float64(time.Now().Unix())
		if next.value < now-60 || next.value > now+11*60 {
			return fmt.Errorf("next run %v, now %v", next.value, now)
		}
		return s.want(executions, "task", task, 1)
	})
}
