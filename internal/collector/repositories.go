package collector

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// bytesPerKiB converts the repository size of the API.
const bytesPerKiB = 1024

var (
	repoLabels = []string{"repository"}

	repoSizeDesc     = repoDesc("size_bytes", "Size of the repository on disk, without LFS. Forgejo rounds it down to 1024 bytes.")
	repoIssuesDesc   = repoDesc("open_issues", "Number of open issues.")
	repoPullsDesc    = repoDesc("open_pull_requests", "Number of open pull requests.")
	repoStarsDesc    = repoDesc("stars", "Number of stars.")
	repoForksDesc    = repoDesc("forks", "Number of forks.")
	repoWatchersDesc = repoDesc("watchers", "Number of watchers.")
	repoReleasesDesc = repoDesc("releases", "Number of releases.")
	repoInfoDesc     = prometheus.NewDesc(
		namespace+"_repository_info",
		"Properties of a repository. The value is always 1.",
		[]string{"repository", "visibility", "archived", "fork", "mirror"}, nil,
	)
	repoMirrorDesc = repoDesc("mirror_last_attempt_timestamp_seconds",
		"Time of the last sync attempt of a pull mirror. It also changes when the sync fails.")
)

func repoDesc(name, help string) *prometheus.Desc {
	return prometheus.NewDesc(namespace+"_repository_"+name, help, repoLabels, nil)
}

// Repositories is the background collector for the data of each repository.
type Repositories struct {
	list     *repositoryList
	filter   RepositoryFilter
	interval time.Duration

	mu    sync.Mutex
	repos []forgejo.Repository
	// readAt is the time of the last good pass.
	readAt time.Time
}

// NewRepositories makes the repositories collector.
func NewRepositories(shared *Shared, interval time.Duration) *Repositories {
	return &Repositories{list: shared.list, filter: shared.filter, interval: interval}
}

// Name implements Background.
func (*Repositories) Name() string { return "repositories" }

// Interval implements Background.
func (r *Repositories) Interval() time.Duration { return r.interval }

// Pass implements Background.
func (r *Repositories) Pass(ctx context.Context) error {
	all, _, err := r.list.get(ctx)
	if err != nil {
		return err
	}
	// A rename between two pages can give one name two times, and two series
	// with the same labels break the scrape.
	names := map[string]bool{}
	var repos []forgejo.Repository
	for _, repo := range all {
		if r.filter.Match(repo.FullName) && !names[repo.FullName] {
			names[repo.FullName] = true
			repos = append(repos, repo)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.repos, r.readAt = repos, time.Now()
	return nil
}

// Describe implements prometheus.Collector.
func (*Repositories) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		repoSizeDesc, repoIssuesDesc, repoPullsDesc, repoStarsDesc, repoForksDesc,
		repoWatchersDesc, repoReleasesDesc, repoInfoDesc, repoMirrorDesc,
	} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (r *Repositories) Collect(ch chan<- prometheus.Metric) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Old data must not look new.
	if time.Since(r.readAt) >= staleIntervals*r.interval {
		return
	}
	for _, repo := range r.repos {
		gauge := func(d *prometheus.Desc, value float64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, repo.FullName)
		}
		gauge(repoSizeDesc, float64(repo.SizeKiB)*bytesPerKiB)
		gauge(repoIssuesDesc, float64(repo.OpenIssues))
		gauge(repoPullsDesc, float64(repo.OpenPulls))
		gauge(repoStarsDesc, float64(repo.Stars))
		gauge(repoForksDesc, float64(repo.Forks))
		gauge(repoWatchersDesc, float64(repo.Watchers))
		gauge(repoReleasesDesc, float64(repo.Releases))
		ch <- prometheus.MustNewConstMetric(repoInfoDesc, prometheus.GaugeValue, 1,
			repo.FullName, repo.Visibility(), strconv.FormatBool(repo.Archived),
			strconv.FormatBool(repo.Fork), strconv.FormatBool(repo.Mirror))
		if repo.Mirror && !repo.MirrorUpdated.IsZero() {
			gauge(repoMirrorDesc, float64(repo.MirrorUpdated.Unix()))
		}
	}
}
