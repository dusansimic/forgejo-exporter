package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

var storageDesc = prometheus.NewDesc(
	namespace+"_owner_storage_bytes",
	"Storage that a user or an organization uses, by kind.",
	[]string{"owner", "kind"}, nil,
)

// Storage is the background collector for the storage of each user and
// organization. It needs the quota function of Forgejo.
type Storage struct {
	client   BackgroundClient
	users    *sharedList[forgejo.User]
	workers  int
	interval time.Duration

	quota  feature
	owners kept[forgejo.Quota]
}

// NewStorage makes the storage collector.
func NewStorage(shared *Shared, interval time.Duration, logger *slog.Logger) *Storage {
	return &Storage{
		client:   shared.client,
		users:    shared.users,
		workers:  shared.workers,
		interval: interval,
		quota: feature{
			logger:    logger,
			collector: "storage",
			warning: "quota is off in Forgejo, so there are no storage metrics; " +
				"set [quota] ENABLED = true in Forgejo, or turn this collector off",
		},
		owners: newKept[forgejo.Quota](interval),
	}
}

// Name implements Background.
func (*Storage) Name() string { return "storage" }

// Interval implements Background.
func (s *Storage) Interval() time.Duration { return s.interval }

// Pass implements Background. While quota is off it returns ErrFeatureOff, and
// it asks Forgejo again only after featureRetry.
func (s *Storage) Pass(ctx context.Context) error {
	if s.quota.resting() {
		return ErrFeatureOff
	}
	enabled, err := s.client.QuotaEnabled(ctx)
	if err != nil {
		return fmt.Errorf("check the quota function: %w", err)
	}
	if !enabled {
		s.owners.clear()
		return s.quota.off()
	}
	s.quota.on()

	names, listErr := s.ownerNames(ctx)
	readErr := forEach(ctx, s.workers, "owners", names, s.read)
	// An incomplete list does not show which owners are gone.
	if listErr == nil {
		s.owners.retain(names)
	}
	return errors.Join(listErr, readErr)
}

// ownerNames gives the users and the organizations. If one list fails, it also
// returns the names of the other.
func (s *Storage) ownerNames(ctx context.Context) ([]string, error) {
	users, _, usersErr := s.users.get(ctx)
	orgs, orgsErr := s.client.Organizations(ctx)
	if orgsErr != nil {
		orgsErr = fmt.Errorf("read the organizations: %w", orgsErr)
	}
	names := make([]string, 0, len(users)+len(orgs))
	for _, user := range users {
		names = append(names, user.Login)
	}
	for _, org := range orgs {
		names = append(names, org.Name)
	}
	return names, errors.Join(usersErr, orgsErr)
}

func (s *Storage) read(ctx context.Context, owner string) error {
	quota, err := s.client.OwnerQuota(ctx, owner)
	switch {
	case forgejo.IsNotFound(err):
		// Quota is on, so the owner is gone since the read of the list.
		s.owners.remove(owner)
		return nil
	case err != nil:
		return err
	}
	s.owners.set(owner, quota)
	return nil
}

// Describe implements prometheus.Collector.
func (*Storage) Describe(ch chan<- *prometheus.Desc) { ch <- storageDesc }

// Collect implements prometheus.Collector.
func (s *Storage) Collect(ch chan<- prometheus.Metric) {
	s.owners.each(func(owner string, quota forgejo.Quota) {
		size := quota.Used.Size
		for kind, bytes := range map[string]int64{
			"repos_public":        size.Repos.Public,
			"repos_private":       size.Repos.Private,
			"lfs":                 size.Git.LFS,
			"artifacts":           size.Assets.Artifacts,
			"packages":            size.Assets.Packages.All,
			"issue_attachments":   size.Assets.Attachments.Issues,
			"release_attachments": size.Assets.Attachments.Releases,
		} {
			ch <- prometheus.MustNewConstMetric(storageDesc, prometheus.GaugeValue, float64(bytes), owner, kind)
		}
	})
}
