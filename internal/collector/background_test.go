package collector

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeBackground records when its passes start.
type fakeBackground struct {
	name     string
	interval time.Duration
	// duration is the time of one pass.
	duration time.Duration
	pass     func(number int) error

	mu      sync.Mutex
	starts  []time.Duration
	running int
	overlap bool
	begin   time.Time
}

func (*fakeBackground) Describe(chan<- *prometheus.Desc) {}
func (*fakeBackground) Collect(chan<- prometheus.Metric) {}
func (f *fakeBackground) Name() string                   { return f.name }
func (f *fakeBackground) Interval() time.Duration        { return f.interval }

func (f *fakeBackground) Pass(ctx context.Context) error {
	f.mu.Lock()
	f.starts = append(f.starts, time.Since(f.begin))
	number := len(f.starts)
	f.running++
	f.overlap = f.overlap || f.running > 1
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()

	select {
	case <-time.After(f.duration):
	case <-ctx.Done():
		return ctx.Err()
	}
	if f.pass != nil {
		return f.pass(number)
	}
	return nil
}

func (f *fakeBackground) started() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.starts)
}

// runInBackground starts the runner. The returned function stops it and waits.
func runInBackground(
	t *testing.T, status *Status, delay time.Duration, collectors ...Background,
) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunBackground(ctx, slog.New(slog.DiscardHandler), status,
			func(time.Duration) time.Duration { return delay }, collectors...)
	}()
	return func() {
		cancel()
		<-done
	}
}

func statusValues(t *testing.T, status *Status) map[string]float64 {
	t.Helper()
	return seriesValues(t, NewLive(slog.New(slog.DiscardHandler), status, time.Second))
}

const collectorSuccess = "forgejo_exporter_collector_success"

func TestRunBackgroundTimers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		quick := &fakeBackground{name: "quick", interval: time.Minute, begin: begin}
		// The passes of this one are longer than the interval.
		slow := &fakeBackground{name: "slow", interval: time.Minute, duration: 150 * time.Second, begin: begin}
		stop := runInBackground(t, NewStatus(), 3*time.Second, quick, slow)

		time.Sleep(5*time.Minute + 10*time.Second)
		stop()

		want := []time.Duration{3, 63, 123, 183, 243, 303}
		for i := range want {
			want[i] *= time.Second
		}
		if got := quick.started(); !slices.Equal(got, want) {
			t.Errorf("starts %v, want %v", got, want)
		}
		if slow.overlap {
			t.Error("two passes of one collector at the same time")
		}
		// The next pass starts at once, and the missed ticks do not add up.
		if got := slow.started(); !slices.Equal(got, []time.Duration{3 * time.Second, 153 * time.Second, 303 * time.Second}) {
			t.Errorf("starts of the slow collector %v", got)
		}
	})
}

func TestRunBackgroundStopsDuringDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := &fakeBackground{name: "c", interval: time.Minute, begin: start}
		status := NewStatus()
		stop := runInBackground(t, status, time.Hour, c)
		synctest.Wait()
		stop()
		if time.Since(start) != 0 || len(c.started()) != 0 {
			t.Errorf("stopped after %v with %d passes", time.Since(start), len(c.started()))
		}
	})
}

// The shutdown is not a failure of the collector.
func TestRunBackgroundStopsDuringPass(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeBackground{name: "c", interval: time.Minute, duration: time.Hour, begin: time.Now()}
		status := NewStatus()
		stop := runInBackground(t, status, 0, c)
		time.Sleep(time.Second)
		stop()
		if got := statusValues(t, status); len(got) != 0 {
			t.Errorf("status %v, want none", got)
		}
	})
}

// An error or a panic in one collector does not stop the others, and not the
// later passes.
func TestRunBackgroundFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		panics := &fakeBackground{name: "panics", interval: time.Minute, begin: begin, pass: func(n int) error {
			if n == 1 {
				panic("defect")
			}
			return nil
		}}
		fails := &fakeBackground{name: "fails", interval: time.Minute, begin: begin, pass: func(int) error {
			return errors.New("down")
		}}
		status := NewStatus()
		stop := runInBackground(t, status, 0, panics, fails)
		defer stop()

		synctest.Wait()
		got := statusValues(t, status)
		for _, name := range []string{"panics", "fails"} {
			if v, ok := got[collectorSuccess+`{collector="`+name+`"}`]; !ok || v != 0 {
				t.Errorf("success of %s = %v, %v, want 0", name, v, ok)
			}
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		got = statusValues(t, status)
		if got[collectorSuccess+`{collector="panics"}`] != 1 || got[collectorSuccess+`{collector="fails"}`] != 0 {
			t.Errorf("status %v", got)
		}
	})
}

func TestStartDelay(t *testing.T) {
	t.Parallel()
	for interval, limit := range map[time.Duration]time.Duration{
		time.Hour: maxStartDelay, 2 * time.Second: 500 * time.Millisecond, 1: 1,
	} {
		for range 100 {
			if got := StartDelay(interval); got < 0 || got >= limit {
				t.Fatalf("StartDelay(%v) = %v, want less than %v", interval, got, limit)
			}
		}
	}
}

func TestGuard(t *testing.T) {
	t.Parallel()
	err := guard(func() error { panic("defect") })
	if err == nil || !strings.Contains(err.Error(), "panic: defect") {
		t.Errorf("guard = %v", err)
	}
	if n := testutil.CollectAndCount(&fakeBackground{}); n != 0 {
		t.Errorf("%d series", n)
	}
}
