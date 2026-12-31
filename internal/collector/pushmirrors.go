package collector

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

var (
	pushMirrorLabels = []string{"repository", "remote_name"}

	pushMirrorErrorDesc = prometheus.NewDesc(
		namespace+"_push_mirror_last_error",
		"1 if the last push of the mirror failed, 0 if it did not.",
		pushMirrorLabels, nil,
	)
	pushMirrorUpdateDesc = prometheus.NewDesc(
		namespace+"_push_mirror_last_update_timestamp_seconds",
		"Time of the last push attempt of the mirror. It also changes when the push fails.",
		pushMirrorLabels, nil,
	)
)

// pushMirror is what the collector keeps of a mirror. It does not have the error
// text and the address of the remote, so that they cannot reach a label or a log.
type pushMirror struct {
	remoteName string
	failed     bool
	lastUpdate forgejo.Time
}

// PushMirrors is the background collector for the push mirrors of each
// repository.
type PushMirrors struct {
	client   BackgroundClient
	list     *sharedList[forgejo.Repository]
	filter   RepositoryFilter
	workers  int
	interval time.Duration

	mirrors feature
	repos   kept[[]pushMirror]
}

// NewPushMirrors makes the push mirrors collector.
func NewPushMirrors(shared *Shared, interval time.Duration, logger *slog.Logger) *PushMirrors {
	return &PushMirrors{
		client:   shared.client,
		list:     shared.list,
		filter:   shared.filter,
		workers:  shared.workers,
		interval: interval,
		mirrors: feature{
			logger:    logger,
			collector: "push_mirrors",
			warning: "mirrors are off in Forgejo, so there are no push mirror metrics; " +
				"set [mirror] ENABLED = true in Forgejo, or turn this collector off",
		},
		repos: newKept[[]pushMirror](interval),
	}
}

// Name implements Background.
func (*PushMirrors) Name() string { return "push_mirrors" }

// Interval implements Background.
func (p *PushMirrors) Interval() time.Duration { return p.interval }

// Pass implements Background. While mirrors are off it returns ErrFeatureOff,
// and it asks Forgejo again only after featureRetry.
//
// It reads all repositories: an archived or an empty repository, and a pull
// mirror, can also have push mirrors.
func (p *PushMirrors) Pass(ctx context.Context) error {
	if p.mirrors.resting() {
		return ErrFeatureOff
	}
	all, _, err := p.list.get(ctx)
	if err != nil {
		return err
	}
	repos := p.filter.selected(all)
	names := make([]string, len(repos))
	for i, repo := range repos {
		names[i] = repo.FullName
	}

	// The first reply alone shows if mirrors are on, before the other requests
	// go out.
	var first error
	if len(repos) > 0 {
		first = p.read(ctx, repos[0])
		if forgejo.IsBadRequest(first) {
			p.repos.clear()
			return p.mirrors.off()
		}
		if first == nil {
			p.mirrors.on()
		}
	}
	err = forEach(ctx, p.workers, "repositories", repos, func(ctx context.Context, repo forgejo.Repository) error {
		if repo.ID == repos[0].ID {
			return first
		}
		return p.read(ctx, repo)
	})
	p.repos.retain(names)
	return err
}

func (p *PushMirrors) read(ctx context.Context, repo forgejo.Repository) error {
	mirrors, err := p.client.PushMirrors(ctx, repo.Owner.Login, repo.Name)
	switch {
	case forgejo.IsNotFound(err):
		// The repository is gone since the read of the list.
		p.repos.remove(repo.FullName)
		return nil
	case err != nil:
		return err
	}
	states := make([]pushMirror, len(mirrors))
	for i, m := range mirrors {
		states[i] = pushMirror{remoteName: m.RemoteName, failed: m.LastError != "", lastUpdate: m.LastUpdate}
	}
	p.repos.set(repo.FullName, states)
	return nil
}

// Describe implements prometheus.Collector.
func (*PushMirrors) Describe(ch chan<- *prometheus.Desc) {
	ch <- pushMirrorErrorDesc
	ch <- pushMirrorUpdateDesc
}

// Collect implements prometheus.Collector.
func (p *PushMirrors) Collect(ch chan<- prometheus.Metric) {
	p.repos.each(func(repository string, mirrors []pushMirror) {
		for _, m := range mirrors {
			ch <- prometheus.MustNewConstMetric(pushMirrorErrorDesc, prometheus.GaugeValue,
				boolValue(m.failed), repository, m.remoteName)
			if !m.lastUpdate.IsZero() {
				ch <- prometheus.MustNewConstMetric(pushMirrorUpdateDesc, prometheus.GaugeValue,
					float64(m.lastUpdate.Unix()), repository, m.remoteName)
			}
		}
	})
}
