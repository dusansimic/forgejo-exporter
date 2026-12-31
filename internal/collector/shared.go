package collector

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// BackgroundClient is the part of forgejo.Client that the background collectors
// use.
type BackgroundClient interface {
	RunSource
	Repositories(ctx context.Context) ([]forgejo.Repository, error)
	Jobs(ctx context.Context) ([]forgejo.Job, error)
	Users(ctx context.Context) ([]forgejo.User, error)
	Organizations(ctx context.Context) ([]forgejo.Organization, error)
	CountUsersWith2FA(ctx context.Context) (int64, error)
	QuotaEnabled(ctx context.Context) (bool, error)
	OwnerQuota(ctx context.Context, name string) (forgejo.Quota, error)
	PushMirrors(ctx context.Context, owner, repo string) ([]forgejo.PushMirror, error)
}

// RepositoryFilter selects repositories by their full name. A nil expression
// has no effect.
type RepositoryFilter struct {
	Include *regexp.Regexp
	Exclude *regexp.Regexp
}

// Match reports whether the repository gets metrics.
func (f RepositoryFilter) Match(fullName string) bool {
	return (f.Include == nil || f.Include.MatchString(fullName)) &&
		(f.Exclude == nil || !f.Exclude.MatchString(fullName))
}

// selected gives the repositories that get metrics, each name one time. A rename
// between two pages can give one name two times, and two series with the same
// labels break the scrape.
func (f RepositoryFilter) selected(all []forgejo.Repository) []forgejo.Repository {
	names := map[string]bool{}
	var repos []forgejo.Repository
	for _, repo := range all {
		if f.Match(repo.FullName) && !names[repo.FullName] {
			names[repo.FullName] = true
			repos = append(repos, repo)
		}
	}
	return repos
}

// Shared is what the background collectors have in common: one limit for their
// requests, one repository list and one user list.
type Shared struct {
	client BackgroundClient
	list   *sharedList[forgejo.Repository]
	users  *sharedList[forgejo.User]
	filter RepositoryFilter
	// workers is the number of items that a collector reads at the same time.
	workers int
}

// NewShared makes the common part. All background requests together use one
// place less than concurrency, so that a scrape always gets a place of the
// client. interval is the time between two reads of a list.
func NewShared(client BackgroundClient, concurrency int, interval time.Duration, filter RepositoryFilter) *Shared {
	workers := max(1, concurrency-1)
	limited := &limitedClient{client: client, slots: make(chan struct{}, workers)}
	// The collectors ask a short time apart. With half of the interval they
	// share one read, and the next turn reads again.
	maxAge := interval / 2
	return &Shared{
		client:  limited,
		list:    &sharedList[forgejo.Repository]{what: "repositories", read: limited.Repositories, maxAge: maxAge},
		users:   &sharedList[forgejo.User]{what: "users", read: limited.Users, maxAge: maxAge},
		filter:  filter,
		workers: workers,
	}
}

// sharedList reads a list one time for all collectors that need it.
type sharedList[T any] struct {
	// what names the items in an error.
	what   string
	read   func(context.Context) ([]T, error)
	maxAge time.Duration

	// mu is held during a read, so that the second caller gets its result.
	mu     sync.Mutex
	items  []T
	readAt time.Time
	// generation counts the reads, so that a caller can see a new list.
	generation uint64
}

// get gives the list and its generation. The caller must not change the list.
func (l *sharedList[T]) get(ctx context.Context) ([]T, uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.generation == 0 || time.Since(l.readAt) >= l.maxAge {
		start := time.Now()
		items, err := l.read(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("read the %s: %w", l.what, err)
		}
		l.items, l.readAt = items, start
		l.generation++
	}
	return l.items, l.generation, nil
}

// limitedClient holds a place for each call. A call is one request, or pages
// that come one after the other.
type limitedClient struct {
	client BackgroundClient
	slots  chan struct{}
}

func limited[T any](ctx context.Context, c *limitedClient, call func() (T, error)) (T, error) {
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		var zero T
		return zero, fmt.Errorf("wait for a request: %w", ctx.Err())
	}
	defer func() { <-c.slots }()
	return call()
}

func (c *limitedClient) Repositories(ctx context.Context) ([]forgejo.Repository, error) {
	return limited(ctx, c, func() ([]forgejo.Repository, error) { return c.client.Repositories(ctx) })
}

func (c *limitedClient) Jobs(ctx context.Context) ([]forgejo.Job, error) {
	return limited(ctx, c, func() ([]forgejo.Job, error) { return c.client.Jobs(ctx) })
}

func (c *limitedClient) Runs(
	ctx context.Context, owner, repo string, page, limit int, statuses ...forgejo.RunStatus,
) (forgejo.RunPage, error) {
	return limited(ctx, c, func() (forgejo.RunPage, error) {
		return c.client.Runs(ctx, owner, repo, page, limit, statuses...)
	})
}

func (c *limitedClient) Run(ctx context.Context, owner, repo string, id int64) (forgejo.Run, error) {
	return limited(ctx, c, func() (forgejo.Run, error) { return c.client.Run(ctx, owner, repo, id) })
}

func (c *limitedClient) Users(ctx context.Context) ([]forgejo.User, error) {
	return limited(ctx, c, func() ([]forgejo.User, error) { return c.client.Users(ctx) })
}

func (c *limitedClient) Organizations(ctx context.Context) ([]forgejo.Organization, error) {
	return limited(ctx, c, func() ([]forgejo.Organization, error) { return c.client.Organizations(ctx) })
}

func (c *limitedClient) CountUsersWith2FA(ctx context.Context) (int64, error) {
	return limited(ctx, c, func() (int64, error) { return c.client.CountUsersWith2FA(ctx) })
}

func (c *limitedClient) QuotaEnabled(ctx context.Context) (bool, error) {
	return limited(ctx, c, func() (bool, error) { return c.client.QuotaEnabled(ctx) })
}

func (c *limitedClient) OwnerQuota(ctx context.Context, name string) (forgejo.Quota, error) {
	return limited(ctx, c, func() (forgejo.Quota, error) { return c.client.OwnerQuota(ctx, name) })
}

func (c *limitedClient) PushMirrors(ctx context.Context, owner, repo string) ([]forgejo.PushMirror, error) {
	return limited(ctx, c, func() ([]forgejo.PushMirror, error) { return c.client.PushMirrors(ctx, owner, repo) })
}
