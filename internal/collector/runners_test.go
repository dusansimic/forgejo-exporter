package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	runnersName    = "forgejo_actions_runners"
	onlineName     = "forgejo_actions_runner_online"
	infoName       = "forgejo_actions_runner_info"
	jobsName       = "forgejo_actions_jobs"
	oldestWaitName = "forgejo_actions_job_oldest_wait_seconds"
	successName    = "forgejo_exporter_collector_success"
)

var runnersMetrics = []string{runnersName, onlineName, infoName, jobsName, oldestWaitName}

// fakeQueue gives fixed runners and jobs.
type fakeQueue struct {
	runners    []forgejo.Runner
	runnersErr error
	jobs       []forgejo.Job
	jobsErr    error
}

func (f *fakeQueue) Runners(context.Context) ([]forgejo.Runner, error) {
	return f.runners, f.runnersErr
}

func (f *fakeQueue) Jobs(context.Context) ([]forgejo.Job, error) {
	return f.jobs, f.jobsErr
}

func liveOf(collectors ...LiveCollector) *Live {
	return NewLive(slog.New(slog.DiscardHandler), NewStatus(), LiveTimeout, collectors...)
}

// values gives each series of the names as "name{label=value,...}" and its value.
// The labels are in the order of their names.
func values(t *testing.T, c prometheus.Collector, names ...string) map[string]float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(c)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	got := map[string]float64{}
	for _, family := range families {
		if !wanted[family.GetName()] {
			continue
		}
		for _, metric := range family.GetMetric() {
			var labels []string
			for _, l := range metric.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			key := family.GetName() + "{" + strings.Join(labels, ",") + "}"
			got[key] = metric.GetGauge().GetValue() + metric.GetCounter().GetValue()
		}
	}
	return got
}

// assertValues compares all series of the names with want.
func assertValues(t *testing.T, c prometheus.Collector, want map[string]float64, names ...string) {
	t.Helper()
	got := values(t, c, names...)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("metrics are\n%v\nwant\n%v", got, want)
	}
}

func job(id, attempt int64, status forgejo.RunStatus, runsOn ...string) forgejo.Job {
	return forgejo.Job{ID: id, Attempt: attempt, Status: status, RunsOn: runsOn}
}

// queueValues are the series of one runs_on value.
func queueValues(want map[string]float64, runsOn string, waiting, running, wait float64) map[string]float64 {
	want[jobsName+"{runs_on="+runsOn+",status=waiting}"] = waiting
	want[jobsName+"{runs_on="+runsOn+",status=running}"] = running
	want[oldestWaitName+"{runs_on="+runsOn+"}"] = wait
	return want
}

func TestRecordedReplies(t *testing.T) {
	t.Parallel()

	collectors := map[string]struct {
		make    func(*forgejo.Client) LiveCollector
		metrics []string
	}{
		"runners": {
			make:    func(c *forgejo.Client) LiveCollector { return NewRunners(c) },
			metrics: runnersMetrics,
		},
		"cron": {
			make: func(c *forgejo.Client) LiveCollector { return NewCron(c) },
			metrics: []string{
				"forgejo_cron_task_last_run_timestamp_seconds",
				"forgejo_cron_task_next_run_timestamp_seconds",
				"forgejo_cron_task_executions_total",
			},
		},
	}

	for _, version := range recordedVersions {
		for name, c := range collectors {
			t.Run(version+"/"+name, func(t *testing.T) {
				t.Parallel()
				golden, err := os.Open(filepath.Join("testdata", version, name+".prom"))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = golden.Close() }()

				live := liveOf(c.make(recordedClient(t, version, "jobs")))
				if err := testutil.CollectAndCompare(live, golden, c.metrics...); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// An empty queue is null in the reply. It is not an error.
func TestEmptyQueue(t *testing.T) {
	t.Parallel()

	for _, version := range recordedVersions {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			live := liveOf(NewRunners(recordedClient(t, version, "jobs_empty")))
			assertValues(t, live, map[string]float64{successName + "{collector=runners}": 1},
				successName, jobsName, oldestWaitName)
		})
	}
}

func TestScopesAndEphemeralRunners(t *testing.T) {
	t.Parallel()

	client := &fakeQueue{runners: []forgejo.Runner{
		// The labels are not in order, and one is there two times.
		{ID: 1, Name: "a", Status: "active", Version: "v12", Labels: []string{"ubuntu", "docker", "ubuntu"}},
		{ID: 2, Name: "b", Status: "idle", OwnerID: 4},
		{ID: 3, Name: "c", Status: "offline", RepoID: 7},
		{ID: 4, Name: "e1", Status: "idle", Ephemeral: true},
		{ID: 5, Name: "e2", Status: "idle", Ephemeral: true},
	}}
	want := map[string]float64{}
	for _, scope := range []string{"instance", "owner", "repository"} {
		for _, status := range []string{"offline", "idle", "active"} {
			want[runnersName+"{scope="+scope+",status="+status+"}"] = 0
		}
	}
	want[runnersName+"{scope=instance,status=active}"] = 1
	// The ephemeral runners are in this number.
	want[runnersName+"{scope=instance,status=idle}"] = 2
	want[runnersName+"{scope=owner,status=idle}"] = 1
	want[runnersName+"{scope=repository,status=offline}"] = 1
	want[onlineName+"{runner_id=1,runner_name=a}"] = 1
	want[onlineName+"{runner_id=2,runner_name=b}"] = 1
	want[onlineName+"{runner_id=3,runner_name=c}"] = 0
	want[infoName+"{labels=docker,ubuntu,runner_id=1,runner_name=a,scope=instance,version=v12}"] = 1
	want[infoName+"{labels=,runner_id=2,runner_name=b,scope=owner,version=}"] = 1
	want[infoName+"{labels=,runner_id=3,runner_name=c,scope=repository,version=}"] = 1

	assertValues(t, liveOf(NewRunners(client)), want, runnersMetrics...)
}

// Without a runner, the numbers are 0 and not absent.
func TestNoRunners(t *testing.T) {
	t.Parallel()

	live := liveOf(NewRunners(&fakeQueue{}))
	got := values(t, live, runnersName)
	if len(got) != 9 {
		t.Errorf("%d series, want 9: %v", len(got), got)
	}
	for series, value := range got {
		if value != 0 {
			t.Errorf("%s = %v, want 0", series, value)
		}
	}
}

func TestOneRequestFails(t *testing.T) {
	t.Parallel()

	down := errors.New("down")
	runners := []forgejo.Runner{{ID: 1, Name: "a", Status: "idle"}}
	jobs := []forgejo.Job{job(1, 1, forgejo.StatusWaiting, "docker")}

	t.Run("runners", func(t *testing.T) {
		t.Parallel()
		live := liveOf(NewRunners(&fakeQueue{runnersErr: down, jobs: jobs}))
		want := queueValues(map[string]float64{successName + "{collector=runners}": 0}, "docker", 1, 0, 0)
		assertValues(t, live, want, append(runnersMetrics, successName)...)
	})

	t.Run("jobs", func(t *testing.T) {
		t.Parallel()
		live := liveOf(NewRunners(&fakeQueue{runners: runners, jobsErr: down}))
		got := values(t, live, append(runnersMetrics, successName)...)
		if got[successName+"{collector=runners}"] != 0 || got[onlineName+"{runner_id=1,runner_name=a}"] != 1 {
			t.Errorf("metrics are %v", got)
		}
		for series := range got {
			if strings.HasPrefix(series, jobsName+"{") || strings.HasPrefix(series, oldestWaitName) {
				t.Errorf("want no series of the queue, got %s", series)
			}
		}
	})
}

func TestWaitTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		client := &fakeQueue{jobs: []forgejo.Job{job(1, 1, forgejo.StatusWaiting, "b", "a")}}
		live := liveOf(NewRunners(client))
		names := []string{jobsName, oldestWaitName}
		assert := func(waiting, running, wait float64) {
			t.Helper()
			assertValues(t, live, queueValues(map[string]float64{}, "a,b", waiting, running, wait), names...)
		}

		assert(1, 0, 0)
		// Each sleep is longer than LiveCacheTTL, so each check is a new run.
		time.Sleep(time.Minute)
		assert(1, 0, 60)

		// The same labels in a different order are the same queue. The oldest job
		// gives the value.
		client.jobs = append(client.jobs, job(2, 1, forgejo.StatusWaiting, "a", "b"))
		time.Sleep(time.Minute)
		assert(2, 0, 120)

		// Job 1 runs now, so it does not wait. Job 2 waits since 1 minute.
		client.jobs[0].Status = forgejo.StatusRunning
		time.Sleep(time.Minute)
		assert(1, 1, 60)

		// A failed request does not forget the job.
		client.jobsErr = errors.New("down")
		time.Sleep(time.Minute)
		values(t, live)
		client.jobsErr = nil
		time.Sleep(time.Minute)
		assert(1, 1, 180)

		// A new attempt of a job starts to wait again.
		client.jobs = []forgejo.Job{job(2, 2, forgejo.StatusWaiting, "a", "b")}
		time.Sleep(time.Minute)
		assert(1, 0, 0)

		// An empty queue gives 0 and not no series.
		client.jobs = nil
		time.Sleep(time.Minute)
		assert(0, 0, 0)

		// A job that was gone is forgotten.
		client.jobs = []forgejo.Job{job(2, 2, forgejo.StatusWaiting, "a", "b")}
		time.Sleep(time.Minute)
		assert(1, 0, 0)

		// Also a job that ran and waits again starts at 0.
		client.jobs[0].Status = forgejo.StatusRunning
		time.Sleep(time.Minute)
		assert(0, 1, 0)
		client.jobs[0].Status = forgejo.StatusWaiting
		time.Sleep(time.Minute)
		assert(1, 0, 0)
	})
}

// Other statuses are not a part of the queue.
func TestOtherJobStatus(t *testing.T) {
	t.Parallel()

	live := liveOf(NewRunners(&fakeQueue{jobs: []forgejo.Job{job(1, 1, forgejo.StatusBlocked, "docker")}}))
	assertValues(t, live, map[string]float64{}, jobsName, oldestWaitName)
}

func TestRunsOnLimit(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		client := &fakeQueue{}
		live := liveOf(NewRunners(client))
		queueOf := func(runsOn ...string) {
			client.jobs = nil
			for i, label := range runsOn {
				client.jobs = append(client.jobs, job(int64(i), 1, forgejo.StatusWaiting, label))
			}
			time.Sleep(time.Minute)
		}
		has := func(got map[string]float64, runsOn string) bool {
			_, ok := got[oldestWaitName+"{runs_on="+runsOn+"}"]
			return ok
		}

		queueOf("oldest")
		values(t, live)
		queueOf("old")
		values(t, live)

		var many []string
		for i := range maxRunsOn - 1 {
			many = append(many, fmt.Sprintf("l%03d", i))
		}
		queueOf(many...)
		got := values(t, live, oldestWaitName)
		if len(got) != maxRunsOn || has(got, "oldest") || !has(got, "old") {
			t.Errorf("%d values, oldest %v, old %v", len(got), has(got, "oldest"), has(got, "old"))
		}

		// All values of the queue show, also above the limit.
		queueOf(append(many, "new1", "new2")...)
		got = values(t, live, oldestWaitName)
		if len(got) != maxRunsOn+1 || has(got, "old") || !has(got, "new2") {
			t.Errorf("%d values, old %v, new2 %v", len(got), has(got, "old"), has(got, "new2"))
		}
		// When the queue is empty, the number is at the limit again.
		queueOf()
		if got := values(t, live, oldestWaitName); len(got) != maxRunsOn {
			t.Errorf("%d values after the queue is empty, want %d", len(got), maxRunsOn)
		}
	})
}
