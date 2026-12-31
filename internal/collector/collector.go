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

// LiveTimeout is the time limit for all live collectors of one scrape. It is
// shorter than the default scrape timeout of Prometheus (10 s), so that a slow
// Forgejo gives forgejo_up 0 and not a failed scrape.
const LiveTimeout = 8 * time.Second

// LiveCollector gets its data from Forgejo during the scrape.
type LiveCollector interface {
	// Name is the value of the "collector" label.
	Name() string
	// Describe sends the descriptions of all metrics of the collector.
	Describe(ch chan<- *prometheus.Desc)
	// Update sends the metrics. It can send metrics and also return an error.
	Update(ctx context.Context, ch chan<- prometheus.Metric) error
}

// Live runs the live collectors during the scrape. A collector that fails does
// not stop the other collectors.
type Live struct {
	logger     *slog.Logger
	status     *Status
	timeout    time.Duration
	collectors []LiveCollector
}

// NewLive makes the prometheus.Collector for the live collectors.
func NewLive(logger *slog.Logger, status *Status, timeout time.Duration, collectors ...LiveCollector) *Live {
	return &Live{logger: logger, status: status, timeout: timeout, collectors: collectors}
}

// Describe implements prometheus.Collector.
func (l *Live) Describe(ch chan<- *prometheus.Desc) {
	for _, c := range l.collectors {
		c.Describe(ch)
	}
	l.status.describe(ch)
}

// Collect implements prometheus.Collector.
func (l *Live) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
	defer cancel()
	// A retry would use the time of the scrape. Prometheus asks again soon.
	ctx = forgejo.WithoutRetry(ctx)

	var wg sync.WaitGroup
	for _, c := range l.collectors {
		wg.Go(func() {
			start := time.Now()
			err := c.Update(ctx, ch)
			l.status.Observe(c.Name(), time.Since(start), err)
			if err != nil {
				l.logger.Warn("collector failed", "collector", c.Name(), "err", err)
			}
		})
	}
	wg.Wait()
	// The status goes out last, so that it shows the result of this scrape.
	l.status.collect(ch)
}
