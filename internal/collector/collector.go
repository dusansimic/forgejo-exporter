// Package collector turns Forgejo data into Prometheus metrics.
//
// There are two kinds of collectors. A live collector gets its data during the
// scrape and implements LiveCollector. A background collector gets its data on a
// timer, is a normal prometheus.Collector for its last snapshot, and reports each
// pass to the same Status. Live exports that Status for both kinds.
package collector

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const namespace = "forgejo"

// LiveTimeout is the time limit for one run of a live collector. It is shorter
// than the default scrape timeout of Prometheus (10 s), so that a slow Forgejo
// gives forgejo_up 0 and not a failed scrape.
const LiveTimeout = 8 * time.Second

// LiveCollector gets its data from Forgejo during the scrape. Live never runs
// Update of one collector two times at the same time.
type LiveCollector interface {
	// Name is the value of the "collector" label.
	Name() string
	// Describe sends the descriptions of all metrics of the collector.
	Describe(ch chan<- *prometheus.Desc)
	// Update sends the metrics. It can send metrics and also return an error.
	// The metrics must not change later, because other scrapes use them again.
	Update(ctx context.Context, ch chan<- prometheus.Metric) error
}

// Live runs the live collectors during the scrape. A collector that fails does
// not stop the other collectors.
type Live struct {
	logger     *slog.Logger
	status     *Status
	timeout    time.Duration
	collectors []*sharedResult
}

// NewLive makes the prometheus.Collector for the live collectors.
func NewLive(logger *slog.Logger, status *Status, timeout time.Duration, collectors ...LiveCollector) *Live {
	l := &Live{logger: logger, status: status, timeout: timeout}
	for _, c := range collectors {
		l.collectors = append(l.collectors, &sharedResult{collector: c})
	}
	return l
}

// Describe implements prometheus.Collector.
func (l *Live) Describe(ch chan<- *prometheus.Desc) {
	for _, s := range l.collectors {
		s.collector.Describe(ch)
	}
	l.status.describe(ch)
}

// Collect implements prometheus.Collector.
func (l *Live) Collect(ch chan<- prometheus.Metric) {
	// A retry would use the time of the scrape. Prometheus asks again soon.
	ctx := forgejo.WithoutRetry(context.Background())

	var wg sync.WaitGroup
	for _, s := range l.collectors {
		wg.Go(func() {
			for _, m := range l.result(ctx, s) {
				ch <- m
			}
		})
	}
	wg.Wait()
	// The status goes out last, so that it shows the runs of this scrape.
	l.status.collect(ch)
}
