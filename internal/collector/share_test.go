package collector

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var runDesc = prometheus.NewDesc("test_run", "Number of the run that made the value.", nil, nil)

// slowCollector counts its runs. Each run takes delay.
type slowCollector struct {
	delay time.Duration
	err   error
	runs  atomic.Int64
	// ctxErr and timeLeft are about the context of the last run.
	ctxErr   error
	timeLeft time.Duration
}

func (*slowCollector) Name() string                        { return "slow" }
func (*slowCollector) Describe(ch chan<- *prometheus.Desc) { ch <- runDesc }

func (c *slowCollector) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	run := c.runs.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		c.timeLeft = time.Until(deadline)
	}
	time.Sleep(c.delay)
	c.ctxErr = ctx.Err()
	ch <- prometheus.MustNewConstMetric(runDesc, prometheus.GaugeValue, float64(run))
	return c.err
}

const (
	runName          = "test_run"
	lastSuccessName  = "forgejo_exporter_collector_last_success_timestamp_seconds"
	durationName     = "forgejo_exporter_collector_duration_seconds"
	slowSuccess      = successName + "{collector=slow}"
	slowLastSuccess  = lastSuccessName + "{collector=slow}"
	slowDurationName = durationName + "{collector=slow}"
)

func TestScrapesShareOneRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &slowCollector{delay: time.Second}
		live := liveOf(c)

		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() {
				// Some arrive while the run is in progress.
				time.Sleep(time.Duration(i) * 50 * time.Millisecond)
				assertValues(t, live, map[string]float64{runName + "{}": 1, slowSuccess: 1}, runName, successName)
			})
		}
		wg.Wait()
		if runs := c.runs.Load(); runs != 1 {
			t.Errorf("%d runs, want 1", runs)
		}
	})
}

func TestResultIsUsedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := &slowCollector{delay: time.Second}
		live := liveOf(c)
		want := map[string]float64{
			runName + "{}": 1, slowSuccess: 1, slowDurationName: 1,
			slowLastSuccess: float64(start.Unix() + 1),
		}
		names := []string{runName, successName, durationName, lastSuccessName}
		assertValues(t, live, want, names...)

		// The status is that of the run, not of the scrape that uses its result.
		time.Sleep(LiveCacheTTL - time.Nanosecond)
		assertValues(t, live, want, names...)
		if runs := c.runs.Load(); runs != 1 {
			t.Fatalf("%d runs, want 1", runs)
		}

		time.Sleep(time.Nanosecond)
		if got := values(t, live, runName)[runName+"{}"]; got != 2 {
			t.Errorf("result of run %v, want 2", got)
		}
	})
}

// A failed result must not hide a recovery for longer than LiveCacheTTL.
func TestFailureIsNotKeptLonger(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &slowCollector{err: errors.New("down")}
		live := liveOf(c)
		want := func(run, success float64) {
			t.Helper()
			assertValues(t, live, map[string]float64{runName + "{}": run, slowSuccess: success}, runName, successName)
		}
		want(1, 0)
		c.err = nil
		time.Sleep(LiveCacheTTL - time.Nanosecond)
		want(1, 0)
		time.Sleep(time.Nanosecond)
		want(2, 1)
	})
}

// The first scrape can go away. The others still wait for its run.
func TestSharedRunDoesNotEndWithTheFirstScrape(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &slowCollector{delay: time.Second}
		live := liveOf(c)
		ctx, cancel := context.WithCancel(t.Context())

		var first []prometheus.Metric
		var wg sync.WaitGroup
		wg.Go(func() { first = live.result(ctx, live.collectors[0]) })
		synctest.Wait()
		cancel()
		second := live.result(t.Context(), live.collectors[0])
		wg.Wait()

		if c.ctxErr != nil {
			t.Errorf("the context of the run ended: %v", c.ctxErr)
		}
		if c.timeLeft != LiveTimeout {
			t.Errorf("the run has %v, want %v", c.timeLeft, LiveTimeout)
		}
		if c.runs.Load() != 1 || len(first) != 1 || len(second) != 1 {
			t.Errorf("%d runs, %d and %d metrics", c.runs.Load(), len(first), len(second))
		}
	})
}

type panickingCollector struct{ LiveCollector }

func (panickingCollector) Name() string { return "broken" }

func (panickingCollector) Update(context.Context, chan<- prometheus.Metric) error { panic("defect") }

// A panic in a goroutine of a scrape would stop the exporter.
func TestLivePanicIsAnError(t *testing.T) {
	status := NewStatus()
	live := NewLive(slog.New(slog.DiscardHandler), status, time.Second)
	if metrics := live.run(t.Context(), panickingCollector{}); len(metrics) != 0 {
		t.Errorf("%d metrics, want 0", len(metrics))
	}
	if result, ok := status.results["broken"]; !ok || result.success {
		t.Errorf("status %+v, want a failure", result)
	}
}
