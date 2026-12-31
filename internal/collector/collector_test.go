package collector

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// fakeClient gives fixed replies. With hang it waits until the context ends.
type fakeClient struct {
	version    forgejo.Version
	versionErr error
	healthy    bool
	healthyErr error
	hang       bool
}

func (f *fakeClient) Version(ctx context.Context) (forgejo.Version, error) {
	if f.hang {
		<-ctx.Done()
		return forgejo.Version{}, ctx.Err()
	}
	return f.version, f.versionErr
}

func (f *fakeClient) Healthy(ctx context.Context) (bool, error) {
	if f.hang {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return f.healthy, f.healthyErr
}

func newLive(client InstanceClient) *Live {
	return NewLive(slog.New(slog.DiscardHandler), NewStatus(), LiveTimeout, NewInstance(client))
}

const instanceHelp = `
# HELP forgejo_exporter_collector_success 1 if the last run of the collector had no error, 0 if it had an error.
# TYPE forgejo_exporter_collector_success gauge
# HELP forgejo_healthy 1 if the health check of Forgejo (/api/healthz) passes, 0 if it does not.
# TYPE forgejo_healthy gauge
# HELP forgejo_up 1 if Forgejo gives a good reply to /api/v1/version, 0 if it does not.
# TYPE forgejo_up gauge
`

var instanceMetrics = []string{
	"forgejo_up", "forgejo_healthy", "forgejo_version_info", "forgejo_exporter_collector_success",
}

func TestInstance(t *testing.T) {
	t.Parallel()

	version := forgejo.Version{Major: 17, Patch: 5, Raw: "17.0.5+gitea-1.22.0"}
	const versionInfo = `
# HELP forgejo_version_info Version of the Forgejo instance. The value is always 1.
# TYPE forgejo_version_info gauge
forgejo_version_info{version="17.0.5+gitea-1.22.0"} 1
`
	down := errors.New("connection refused")

	tests := []struct {
		name   string
		client *fakeClient
		want   string
	}{
		{
			name:   "good",
			client: &fakeClient{version: version, healthy: true},
			want: versionInfo + `
forgejo_up 1
forgejo_healthy 1
forgejo_exporter_collector_success{collector="instance"} 1
`,
		},
		{
			name:   "database failed",
			client: &fakeClient{version: version},
			want: versionInfo + `
forgejo_up 1
forgejo_healthy 0
forgejo_exporter_collector_success{collector="instance"} 1
`,
		},
		{
			name:   "health check error",
			client: &fakeClient{version: version, healthy: true, healthyErr: down},
			want: versionInfo + `
forgejo_up 1
forgejo_healthy 0
forgejo_exporter_collector_success{collector="instance"} 0
`,
		},
		{
			name:   "unreachable",
			client: &fakeClient{versionErr: down, healthyErr: down},
			want: `
forgejo_up 0
forgejo_healthy 0
forgejo_exporter_collector_success{collector="instance"} 0
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := testutil.CollectAndCompare(newLive(tt.client), strings.NewReader(instanceHelp+tt.want), instanceMetrics...)
			if err != nil {
				t.Error(err)
			}
		})
	}
}

func TestLint(t *testing.T) {
	t.Parallel()

	client := recordedClient(t, "v17", "jobs")
	live := liveOf(NewInstance(client), NewRunners(client), NewCron(client))
	problems, err := testutil.CollectAndLint(live)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %s", p.Metric, p.Text)
	}
}

// brokenCollector always fails.
type brokenCollector struct{}

func (brokenCollector) Name() string                     { return "broken" }
func (brokenCollector) Describe(chan<- *prometheus.Desc) {}
func (brokenCollector) Update(context.Context, chan<- prometheus.Metric) error {
	return errors.New("broken")
}

func TestOneFailureStaysLocal(t *testing.T) {
	t.Parallel()

	client := &fakeClient{version: forgejo.Version{Raw: "17.0.5"}, healthy: true}
	live := NewLive(slog.New(slog.DiscardHandler), NewStatus(), LiveTimeout, brokenCollector{}, NewInstance(client))
	want := `
# HELP forgejo_exporter_collector_success 1 if the last run of the collector had no error, 0 if it had an error.
# TYPE forgejo_exporter_collector_success gauge
forgejo_exporter_collector_success{collector="broken"} 0
forgejo_exporter_collector_success{collector="instance"} 1
# HELP forgejo_up 1 if Forgejo gives a good reply to /api/v1/version, 0 if it does not.
# TYPE forgejo_up gauge
forgejo_up 1
`
	err := testutil.CollectAndCompare(live, strings.NewReader(want), "forgejo_up", "forgejo_exporter_collector_success")
	if err != nil {
		t.Error(err)
	}
}

func TestSlowForgejo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		want := `
# HELP forgejo_exporter_collector_duration_seconds Time that the last run of the collector used.
# TYPE forgejo_exporter_collector_duration_seconds gauge
forgejo_exporter_collector_duration_seconds{collector="instance"} 8
# HELP forgejo_up 1 if Forgejo gives a good reply to /api/v1/version, 0 if it does not.
# TYPE forgejo_up gauge
forgejo_up 0
`
		err := testutil.CollectAndCompare(newLive(&fakeClient{hang: true}), strings.NewReader(want),
			"forgejo_up", "forgejo_exporter_collector_duration_seconds")
		if err != nil {
			t.Error(err)
		}
		if got := time.Since(start); got != LiveTimeout {
			t.Errorf("the scrape used %v, want %v", got, LiveTimeout)
		}
	})
}

// A retry would use the time of the scrape, so a scrape sends each request one
// time.
func TestScrapeDoesNotRetry(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	client, err := forgejo.NewClient(forgejo.Options{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	testutil.CollectAndCount(newLive(client))
	if got := requests.Load(); got != 2 {
		t.Errorf("%d requests, want 2", got)
	}
}

func TestLastSuccess(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const name = "forgejo_exporter_collector_last_success_timestamp_seconds"
		client := &fakeClient{versionErr: errors.New("down")}
		live := newLive(client)

		// No success yet: the metric is absent.
		if n := testutil.CollectAndCount(live, name); n != 0 {
			t.Fatalf("%d series of %s before the first success", n, name)
		}

		time.Sleep(LiveCacheTTL)
		client.versionErr, client.healthy = nil, true
		want := time.Now()
		assertLastSuccess(t, live, name, want)

		// A failure does not change the time of the last success.
		time.Sleep(time.Minute)
		client.versionErr = errors.New("down")
		assertLastSuccess(t, live, name, want)
	})
}

func assertLastSuccess(t *testing.T, live *Live, name string, want time.Time) {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(live)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		if got := family.GetMetric()[0].GetGauge().GetValue(); got != float64(want.Unix()) {
			t.Errorf("%s = %v, want %v", name, got, want.Unix())
		}
		return
	}
	t.Errorf("%s is absent", name)
}
