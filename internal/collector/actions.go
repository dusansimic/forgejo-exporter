package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	workflowLabels = []string{"repository", "workflow"}

	runsCompletedDesc = prometheus.NewDesc(
		namespace+"_actions_runs_completed_total",
		"Completed Actions runs since the exporter started. A re-run does not count again.",
		[]string{"repository", "workflow", "status"}, nil,
	)
	runDurationDesc = prometheus.NewDesc(
		namespace+"_actions_run_duration_seconds",
		"Time from start to stop of a completed run.",
		workflowLabels, nil,
	)
	runQueueDesc = prometheus.NewDesc(
		namespace+"_actions_run_queue_seconds",
		"Time from creation to start of a completed run.",
		[]string{"repository"}, nil,
	)
	lastRunSuccessDesc = prometheus.NewDesc(
		namespace+"_actions_workflow_last_run_success",
		"1 if the newest run on the default branch that ended with success or failure was a success, 0 if it failed.",
		workflowLabels, nil,
	)
	lastRunTimeDesc = prometheus.NewDesc(
		namespace+"_actions_workflow_last_run_timestamp_seconds",
		"Time when the run of "+namespace+"_actions_workflow_last_run_success stopped.",
		workflowLabels, nil,
	)
	runsSkippedDesc = prometheus.NewDesc(
		namespace+"_exporter_runs_skipped_total",
		"Runs that the exporter did not count, because there were too many new runs in one pass.",
		nil, nil,
	)
)

// Actions is the background collector for the Actions runs. A full pass reads
// all repositories. The passes between two full passes read only the active
// ones. All passes run in one goroutine, so no repository is read two times at
// once.
type Actions struct {
	client       BackgroundClient
	list         *repositoryList
	tracker      *RunTracker
	interval     time.Duration
	fullInterval time.Duration
	workers      int
	logger       *slog.Logger

	// lastFull and fullErr are for Pass only.
	lastFull time.Time
	fullErr  error
}

// NewActions makes the actions collector. It counts the runs that were created
// after this call, and the runs that are open at the first pass.
func NewActions(shared *Shared, interval, fullInterval time.Duration, logger *slog.Logger) *Actions {
	return &Actions{
		client:       shared.client,
		list:         shared.list,
		tracker:      NewRunTracker(shared.client, shared.filter, time.Now(), staleIntervals*fullInterval),
		interval:     interval,
		fullInterval: fullInterval,
		workers:      shared.workers,
		logger:       logger,
	}
}

// Name implements Background.
func (*Actions) Name() string { return "actions" }

// Interval implements Background.
func (a *Actions) Interval() time.Duration { return min(a.interval, a.fullInterval) }

// Pass implements Background. A fast pass also returns the error of the last
// full pass, so that a repository that only the full pass reads stays visible.
func (a *Actions) Pass(ctx context.Context) error {
	start := time.Now()
	var listErr error
	// A timer can be a little early.
	if a.lastFull.IsZero() || start.Sub(a.lastFull) >= a.fullInterval-min(a.Interval()/2, time.Second) {
		repos, generation, err := a.list.get(ctx)
		if err == nil {
			a.lastFull = start
			a.fullErr = a.update(ctx, a.tracker.Sync(generation, repos))
			return a.fullErr
		}
		// The known active repositories can still be read.
		listErr = err
	}

	jobs, jobsErr := a.client.Jobs(ctx)
	if jobsErr != nil {
		jobsErr = fmt.Errorf("read the job queue: %w", jobsErr)
	}
	return errors.Join(listErr, jobsErr, a.update(ctx, a.tracker.Active(jobs)), a.fullErr)
}

// update reads the repositories with some workers.
func (a *Actions) update(ctx context.Context, ids []int64) error {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed int
		first  error
	)
	queue := make(chan int64)
	for range min(a.workers, len(ids)) {
		wg.Go(func() {
			for id := range queue {
				err := guard(func() error { return a.tracker.Update(ctx, id) })
				if err == nil {
					continue
				}
				a.logger.Debug("cannot read the runs", "err", err)
				mu.Lock()
				failed++
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		})
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		queue <- id
	}
	close(queue)
	wg.Wait()

	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("the pass stopped: %w", ctx.Err())
	case failed > 0:
		// One line, also if Forgejo is down and all repositories fail.
		return fmt.Errorf("%d of %d repositories failed, the first: %w", failed, len(ids), first)
	}
	return nil
}

// Describe implements prometheus.Collector.
func (a *Actions) Describe(ch chan<- *prometheus.Desc) { a.tracker.Describe(ch) }

// Collect implements prometheus.Collector.
func (a *Actions) Collect(ch chan<- prometheus.Metric) { a.tracker.Collect(ch) }

// Describe implements prometheus.Collector.
func (*RunTracker) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		runsCompletedDesc, runDurationDesc, runQueueDesc, lastRunSuccessDesc, lastRunTimeDesc, runsSkippedDesc,
	} {
		ch <- d
	}
}

// Collect implements prometheus.Collector. The labels come from the current name
// of a repository, so a renamed repository keeps its values under the new name.
func (t *RunTracker) Collect(ch chan<- prometheus.Metric) {
	t.mu.Lock()
	defer t.mu.Unlock()

	ch <- prometheus.MustNewConstMetric(runsSkippedDesc, prometheus.CounterValue, float64(t.skipped))
	for _, r := range t.repos {
		if !r.visible() || len(r.workflows) == 0 {
			continue
		}
		ch <- r.queue.metric(runQueueDesc, queueBuckets, r.fullName)
		// An old verdict must not look new. The counters stay.
		stale := time.Since(r.lastOK) >= t.staleAfter
		for name, w := range r.workflows {
			for i, status := range doneStatuses {
				ch <- prometheus.MustNewConstMetric(runsCompletedDesc, prometheus.CounterValue,
					float64(w.completed[i]), r.fullName, name, string(status))
			}
			ch <- w.duration.metric(runDurationDesc, durationBuckets, r.fullName, name)
			if w.last == nil || stale {
				continue
			}
			ch <- prometheus.MustNewConstMetric(lastRunSuccessDesc, prometheus.GaugeValue,
				boolValue(w.last.success), r.fullName, name)
			if !w.last.stopped.IsZero() {
				ch <- prometheus.MustNewConstMetric(lastRunTimeDesc, prometheus.GaugeValue,
					float64(w.last.stopped.Unix()), r.fullName, name)
			}
		}
	}
}

func (h *histogram) metric(
	desc *prometheus.Desc, bounds [len(durationBuckets)]float64, labels ...string,
) prometheus.Metric {
	cumulative := map[float64]uint64{}
	var sum uint64
	for i, bound := range bounds {
		sum += h.buckets[i]
		cumulative[bound] = sum
	}
	return prometheus.MustNewConstHistogram(desc, h.count, h.sum, cumulative, labels...)
}
