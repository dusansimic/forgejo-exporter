package collector

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	successDesc = prometheus.NewDesc(
		namespace+"_exporter_collector_success",
		"1 if the last run of the collector had no error, 0 if it had an error.",
		[]string{"collector"}, nil,
	)
	durationDesc = prometheus.NewDesc(
		namespace+"_exporter_collector_duration_seconds",
		"Time that the last run of the collector used.",
		[]string{"collector"}, nil,
	)
	lastSuccessDesc = prometheus.NewDesc(
		namespace+"_exporter_collector_last_success_timestamp_seconds",
		"Time of the last run of the collector with no error. Absent if there is no such run.",
		[]string{"collector"}, nil,
	)
)

type result struct {
	success     bool
	duration    time.Duration
	lastSuccess time.Time
}

// Status holds the result of the last run of each collector. It is safe for
// concurrent use.
type Status struct {
	mu      sync.Mutex
	results map[string]result
}

// NewStatus makes an empty Status.
func NewStatus() *Status {
	return &Status{results: map[string]result{}}
}

// Observe records one run of a collector.
func (s *Status) Observe(collector string, duration time.Duration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	r := s.results[collector]
	r.success = err == nil
	r.duration = duration
	if err == nil {
		r.lastSuccess = time.Now()
	}
	s.results[collector] = r
}

func (s *Status) describe(ch chan<- *prometheus.Desc) {
	ch <- successDesc
	ch <- durationDesc
	ch <- lastSuccessDesc
}

func (s *Status) collect(ch chan<- prometheus.Metric) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for name, r := range s.results {
		ch <- prometheus.MustNewConstMetric(successDesc, prometheus.GaugeValue, boolValue(r.success), name)
		ch <- prometheus.MustNewConstMetric(durationDesc, prometheus.GaugeValue, r.duration.Seconds(), name)
		if !r.lastSuccess.IsZero() {
			seconds := float64(r.lastSuccess.UnixNano()) / float64(time.Second)
			ch <- prometheus.MustNewConstMetric(lastSuccessDesc, prometheus.GaugeValue, seconds, name)
		}
	}
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
