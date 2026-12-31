package collector

import (
	"context"
	"errors"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

var (
	upDesc = prometheus.NewDesc(
		namespace+"_up",
		"1 if Forgejo gives a good reply to /api/v1/version, 0 if it does not.",
		nil, nil,
	)
	healthyDesc = prometheus.NewDesc(
		namespace+"_healthy",
		"1 if the health check of Forgejo (/api/healthz) passes, 0 if it does not.",
		nil, nil,
	)
	versionInfoDesc = prometheus.NewDesc(
		namespace+"_version_info",
		"Version of the Forgejo instance. The value is always 1.",
		[]string{"version"}, nil,
	)
)

// InstanceClient is the part of forgejo.Client that Instance uses.
type InstanceClient interface {
	Version(ctx context.Context) (forgejo.Version, error)
	Healthy(ctx context.Context) (bool, error)
}

// Instance is the live collector for the state of the Forgejo instance.
type Instance struct {
	client InstanceClient
}

// NewInstance makes the instance collector.
func NewInstance(client InstanceClient) *Instance {
	return &Instance{client: client}
}

// Name implements LiveCollector.
func (*Instance) Name() string { return "instance" }

// Describe implements LiveCollector.
func (*Instance) Describe(ch chan<- *prometheus.Desc) {
	ch <- upDesc
	ch <- healthyDesc
	ch <- versionInfoDesc
}

// Update implements LiveCollector.
func (i *Instance) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	var (
		wg         sync.WaitGroup
		version    forgejo.Version
		versionErr error
		healthy    bool
		healthyErr error
	)
	// The two requests run at the same time, so that a slow Forgejo does not
	// double the scrape time.
	wg.Go(func() { version, versionErr = i.client.Version(ctx) })
	wg.Go(func() { healthy, healthyErr = i.client.Healthy(ctx) })
	wg.Wait()

	ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, boolValue(versionErr == nil))
	ch <- prometheus.MustNewConstMetric(healthyDesc, prometheus.GaugeValue, boolValue(healthy && healthyErr == nil))
	if versionErr == nil {
		ch <- prometheus.MustNewConstMetric(versionInfoDesc, prometheus.GaugeValue, 1, version.Raw)
	}
	return errors.Join(versionErr, healthyErr)
}
