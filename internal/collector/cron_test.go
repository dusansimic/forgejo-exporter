package collector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

type fakeCron struct {
	tasks []forgejo.CronTask
	err   error
}

func (f *fakeCron) CronTasks(context.Context) ([]forgejo.CronTask, error) {
	return f.tasks, f.err
}

func TestCron(t *testing.T) {
	t.Parallel()

	at := forgejo.Time{Time: time.Unix(1000, 500_000_000)}
	names := []string{
		successName,
		"forgejo_cron_task_last_run_timestamp_seconds",
		"forgejo_cron_task_next_run_timestamp_seconds",
		"forgejo_cron_task_executions_total",
	}

	t.Run("times that are not set are absent", func(t *testing.T) {
		t.Parallel()
		live := liveOf(NewCron(&fakeCron{tasks: []forgejo.CronTask{
			{Name: "ran", Prev: at, ExecTimes: 2},
			{Name: "planned", Next: at},
		}}))
		assertValues(t, live, map[string]float64{
			successName + "{collector=cron}":                             1,
			"forgejo_cron_task_executions_total{task=planned}":           0,
			"forgejo_cron_task_executions_total{task=ran}":               2,
			"forgejo_cron_task_last_run_timestamp_seconds{task=ran}":     1000.5,
			"forgejo_cron_task_next_run_timestamp_seconds{task=planned}": 1000.5,
		}, names...)
	})

	t.Run("the request fails", func(t *testing.T) {
		t.Parallel()
		live := liveOf(NewCron(&fakeCron{err: errors.New("down")}))
		assertValues(t, live, map[string]float64{successName + "{collector=cron}": 0}, names...)
	})
}
