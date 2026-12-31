package collector

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
)

// LiveCacheTTL is the time for which a scrape uses the result of an earlier run
// of a live collector. It also applies to a failed run, so a recovery shows
// after this time at the latest.
const LiveCacheTTL = 5 * time.Second

// sharedResult is the last result of one live collector.
type sharedResult struct {
	collector LiveCollector
	flight    singleflight.Group
	// Only the function in flight reads and writes these fields, and flight runs
	// one function at a time.
	metrics []prometheus.Metric
	expires time.Time
}

// result gives the metrics of a collector. Scrapes that arrive together share
// one run, and a new result serves all scrapes for LiveCacheTTL.
func (l *Live) result(ctx context.Context, s *sharedResult) []prometheus.Metric {
	v, _, _ := s.flight.Do("", func() (any, error) {
		if time.Now().Before(s.expires) {
			return s.metrics, nil
		}
		// Other scrapes wait for this run, so it must not end with the scrape
		// that started it. WithoutCancel keeps the values of ctx, for example
		// the setting of forgejo.WithoutRetry.
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.timeout)
		defer cancel()
		s.metrics = l.run(runCtx, s.collector)
		s.expires = time.Now().Add(LiveCacheTTL)
		return s.metrics, nil
	})
	metrics, _ := v.([]prometheus.Metric)
	return metrics
}

// run does one run of a collector and keeps its metrics. The status changes only
// here. Thus a scrape that gets an earlier result also shows the success, the
// duration and the time of the run that made this result.
func (l *Live) run(ctx context.Context, c LiveCollector) []prometheus.Metric {
	ch := make(chan prometheus.Metric)
	all := make(chan []prometheus.Metric)
	go func() {
		var metrics []prometheus.Metric
		for m := range ch {
			metrics = append(metrics, m)
		}
		all <- metrics
	}()

	start := time.Now()
	err := guard(func() error { return c.Update(ctx, ch) })
	l.status.Observe(c.Name(), time.Since(start), err)
	if err != nil {
		l.logger.Warn("collector failed", "collector", c.Name(), "err", err)
	}
	close(ch)
	return <-all
}
