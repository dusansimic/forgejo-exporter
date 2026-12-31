package collector

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// maxRunsOn limits the runs_on values that stay after their jobs are gone. A
// workflow can make any number of them. The values of the jobs in the queue
// always show, also above this limit.
const maxRunsOn = 100

// The values of the scope label.
const (
	scopeInstance   = "instance"
	scopeOwner      = "owner"
	scopeRepository = "repository"
)

// The statuses of a runner.
const (
	runnerOffline = "offline"
	runnerIdle    = "idle"
	runnerActive  = "active"
)

var (
	runnersDesc = prometheus.NewDesc(
		namespace+"_actions_runners",
		"Number of Actions runners, also the ephemeral ones. A runner is offline after 1 minute with no contact. "+
			"It is active if it worked in the last 10 seconds, and idle if not.",
		[]string{"scope", "status"}, nil,
	)
	runnerOnlineDesc = prometheus.NewDesc(
		namespace+"_actions_runner_online",
		"1 if the runner is idle or active, 0 if it is offline. A runner is offline after 1 minute with no contact. "+
			"Ephemeral runners are not here.",
		[]string{"runner_id", "runner_name"}, nil,
	)
	runnerInfoDesc = prometheus.NewDesc(
		namespace+"_actions_runner_info",
		"Data of an Actions runner. The value is always 1. Ephemeral runners are not here.",
		[]string{"runner_id", "runner_name", "version", "scope", "labels"}, nil,
	)
	jobsDesc = prometheus.NewDesc(
		namespace+"_actions_jobs",
		"Number of Actions jobs that wait or run. A runs_on value stays with 0 after its jobs are gone, "+
			"until the exporter starts again.",
		[]string{"status", "runs_on"}, nil,
	)
	oldestWaitDesc = prometheus.NewDesc(
		namespace+"_actions_job_oldest_wait_seconds",
		"Time for which the oldest job waits, counted from when the exporter first saw it wait. "+
			"Thus it starts at 0 again after a restart of the exporter. 0 if no job waits.",
		[]string{"runs_on"}, nil,
	)
)

// RunnersClient is the part of forgejo.Client that Runners uses.
type RunnersClient interface {
	Runners(ctx context.Context) ([]forgejo.Runner, error)
	Jobs(ctx context.Context) ([]forgejo.Job, error)
}

// jobKey identifies a job. A new attempt waits again.
type jobKey struct {
	id, attempt int64
}

// queue is the state of the jobs with one runs_on value.
type queue struct {
	waiting, running int
	oldestWait       time.Duration
}

// Runners is the live collector for the runners and the job queue.
type Runners struct {
	client RunnersClient
	// firstSeen has for each job that waits the time at which the exporter first
	// saw it. Forgejo does not say when a job started to wait.
	firstSeen map[jobKey]time.Time
	// runsOn has for each runs_on value the last time at which a job had it.
	runsOn map[string]time.Time
}

// NewRunners makes the runners collector.
func NewRunners(client RunnersClient) *Runners {
	return &Runners{client: client, runsOn: map[string]time.Time{}}
}

// Name implements LiveCollector.
func (*Runners) Name() string { return "runners" }

// Describe implements LiveCollector.
func (*Runners) Describe(ch chan<- *prometheus.Desc) {
	ch <- runnersDesc
	ch <- runnerOnlineDesc
	ch <- runnerInfoDesc
	ch <- jobsDesc
	ch <- oldestWaitDesc
}

// Update implements LiveCollector. The two requests are independent: if one
// fails, the metrics of the other one still go out.
func (r *Runners) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	var (
		wg         sync.WaitGroup
		runners    []forgejo.Runner
		runnersErr error
		jobs       []forgejo.Job
		jobsAt     time.Time
		jobsErr    error
	)
	wg.Go(func() { runners, runnersErr = r.client.Runners(ctx) })
	wg.Go(func() {
		jobs, jobsErr = r.client.Jobs(ctx)
		jobsAt = time.Now()
	})
	wg.Wait()

	if runnersErr == nil {
		collectRunners(ch, runners)
	}
	// After a failure the state stays, so that the wait times continue.
	if jobsErr == nil {
		r.collectJobs(ch, jobs, jobsAt)
	}
	return errors.Join(runnersErr, jobsErr)
}

func collectRunners(ch chan<- prometheus.Metric, runners []forgejo.Runner) {
	type group struct{ scope, status string }
	// Each group is there also with 0, so that a change from or to 0 shows.
	counts := map[group]int{}
	for _, scope := range []string{scopeInstance, scopeOwner, scopeRepository} {
		for _, status := range []string{runnerOffline, runnerIdle, runnerActive} {
			counts[group{scope, status}] = 0
		}
	}

	for _, runner := range runners {
		scope := runnerScope(runner)
		counts[group{scope, runner.Status}]++
		// An ephemeral runner lives for one job, so its own series have no use.
		if runner.Ephemeral {
			continue
		}
		id := strconv.FormatInt(runner.ID, 10)
		online := runner.Status == runnerIdle || runner.Status == runnerActive
		ch <- prometheus.MustNewConstMetric(runnerOnlineDesc, prometheus.GaugeValue, boolValue(online), id, runner.Name)
		ch <- prometheus.MustNewConstMetric(runnerInfoDesc, prometheus.GaugeValue, 1,
			id, runner.Name, runner.Version, scope, joinLabels(runner.Labels))
	}

	for g, n := range counts {
		ch <- prometheus.MustNewConstMetric(runnersDesc, prometheus.GaugeValue, float64(n), g.scope, g.status)
	}
}

func runnerScope(r forgejo.Runner) string {
	switch {
	case r.RepoID != 0:
		return scopeRepository
	case r.OwnerID != 0:
		return scopeOwner
	default:
		return scopeInstance
	}
}

// joinLabels gives the same label value for each order of the same labels.
func joinLabels(labels []string) string {
	sorted := slices.Sorted(slices.Values(labels))
	return strings.Join(slices.Compact(sorted), ",")
}

func (r *Runners) collectJobs(ch chan<- prometheus.Metric, jobs []forgejo.Job, now time.Time) {
	queues := map[string]queue{}
	// Only the jobs that wait now go into the new map. Thus a job that is gone or
	// runs is forgotten.
	firstSeen := map[jobKey]time.Time{}
	for _, job := range jobs {
		if job.Status != forgejo.StatusWaiting && job.Status != forgejo.StatusRunning {
			continue
		}
		runsOn := joinLabels(job.RunsOn)
		q := queues[runsOn]
		if job.Status == forgejo.StatusRunning {
			q.running++
		} else {
			key := jobKey{id: job.ID, attempt: job.Attempt}
			first, ok := r.firstSeen[key]
			if !ok {
				first = now
			}
			firstSeen[key] = first
			q.waiting++
			// Both times have a monotonic reading, so a change of the clock of
			// the computer has no effect.
			q.oldestWait = max(q.oldestWait, now.Sub(first))
		}
		queues[runsOn] = q
	}
	r.firstSeen = firstSeen
	r.remember(queues, now)

	// An earlier value with no job shows 0, so that an alert ends and a graph
	// does not stop at the last value.
	for runsOn := range r.runsOn {
		q := queues[runsOn]
		ch <- prometheus.MustNewConstMetric(jobsDesc, prometheus.GaugeValue, float64(q.waiting),
			string(forgejo.StatusWaiting), runsOn)
		ch <- prometheus.MustNewConstMetric(jobsDesc, prometheus.GaugeValue, float64(q.running),
			string(forgejo.StatusRunning), runsOn)
		ch <- prometheus.MustNewConstMetric(oldestWaitDesc, prometheus.GaugeValue, q.oldestWait.Seconds(), runsOn)
	}
}

// remember adds the runs_on values of the queue. Above maxRunsOn it removes the
// values that had no job for the longest time.
func (r *Runners) remember(queues map[string]queue, now time.Time) {
	for runsOn := range queues {
		r.runsOn[runsOn] = now
	}
	excess := len(r.runsOn) - maxRunsOn
	if excess <= 0 {
		return
	}
	var idle []string
	for runsOn := range r.runsOn {
		if _, ok := queues[runsOn]; !ok {
			idle = append(idle, runsOn)
		}
	}
	slices.SortFunc(idle, func(a, b string) int {
		return cmp.Or(r.runsOn[a].Compare(r.runsOn[b]), strings.Compare(a, b))
	})
	for _, runsOn := range idle[:min(excess, len(idle))] {
		delete(r.runsOn, runsOn)
	}
}
