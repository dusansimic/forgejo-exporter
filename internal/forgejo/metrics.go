package forgejo

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// metrics counts the requests. The "endpoint" label is the route template and
// never the path, so that the names of repositories do not make new series.
type metrics struct {
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

func newMetrics() *metrics {
	return &metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "forgejo_exporter_api_requests_total",
			Help: "Requests to the Forgejo API. The code is the HTTP status, or \"error\" if there is no complete reply.",
		}, []string{"endpoint", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "forgejo_exporter_api_request_duration_seconds",
			Help:    "Time of one request to the Forgejo API.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}, []string{"endpoint"}),
	}
}

func (m *metrics) observe(endpoint, code string, duration time.Duration) {
	m.requests.WithLabelValues(endpoint, code).Inc()
	m.duration.WithLabelValues(endpoint).Observe(duration.Seconds())
}

// Describe implements prometheus.Collector.
func (m *metrics) Describe(ch chan<- *prometheus.Desc) {
	m.requests.Describe(ch)
	m.duration.Describe(ch)
}

// Collect implements prometheus.Collector.
func (m *metrics) Collect(ch chan<- prometheus.Metric) {
	m.requests.Collect(ch)
	m.duration.Collect(ch)
}
