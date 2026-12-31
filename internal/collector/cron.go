package collector

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

var (
	cronLastRunDesc = prometheus.NewDesc(
		namespace+"_cron_task_last_run_timestamp_seconds",
		"Time of the last run of the cron task. Absent if it did not run since Forgejo started.",
		[]string{"task"}, nil,
	)
	cronNextRunDesc = prometheus.NewDesc(
		namespace+"_cron_task_next_run_timestamp_seconds",
		"Time of the next run of the cron task. Absent if the task has no schedule.",
		[]string{"task"}, nil,
	)
	cronExecutionsDesc = prometheus.NewDesc(
		namespace+"_cron_task_executions_total",
		"Runs of the cron task since Forgejo started.",
		[]string{"task"}, nil,
	)
)

// CronClient is the part of forgejo.Client that Cron uses.
type CronClient interface {
	CronTasks(ctx context.Context) ([]forgejo.CronTask, error)
}

// Cron is the live collector for the cron tasks of Forgejo.
type Cron struct {
	client CronClient
}

// NewCron makes the cron collector.
func NewCron(client CronClient) *Cron {
	return &Cron{client: client}
}

// Name implements LiveCollector.
func (*Cron) Name() string { return "cron" }

// Describe implements LiveCollector.
func (*Cron) Describe(ch chan<- *prometheus.Desc) {
	ch <- cronLastRunDesc
	ch <- cronNextRunDesc
	ch <- cronExecutionsDesc
}

// Update implements LiveCollector.
func (c *Cron) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	tasks, err := c.client.CronTasks(ctx)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		// A time of 0 would look like a run in 1970.
		if !task.Prev.IsZero() {
			ch <- prometheus.MustNewConstMetric(cronLastRunDesc, prometheus.GaugeValue,
				unixSeconds(task.Prev.Time), task.Name)
		}
		if !task.Next.IsZero() {
			ch <- prometheus.MustNewConstMetric(cronNextRunDesc, prometheus.GaugeValue,
				unixSeconds(task.Next.Time), task.Name)
		}
		ch <- prometheus.MustNewConstMetric(cronExecutionsDesc, prometheus.CounterValue,
			float64(task.ExecTimes), task.Name)
	}
	return nil
}

func unixSeconds(t time.Time) float64 {
	return float64(t.UnixNano()) / float64(time.Second)
}
