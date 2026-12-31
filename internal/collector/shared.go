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

// Shared is what the background collectors have in common: one limit for their
// requests and one repository list.
type Shared struct {
	client BackgroundClient
	list   *repositoryList
	filter RepositoryFilter
	// workers is the number of repositories that are read at the same time.
	workers int
}

// NewShared makes the common part. All background requests together use one
// place less than concurrency, so that a scrape always gets a place of the
// client. interval is the time between two reads of the repository list.
func NewShared(client BackgroundClient, concurrency int, interval time.Duration, filter RepositoryFilter) *Shared {
	workers := max(1, concurrency-1)
	limited := &limitedClient{client: client, slots: make(chan struct{}, workers)}
	return &Shared{
		client: limited,
		// The two collectors ask a short time apart. With half of the interval
		// they share one read, and the next turn reads again.
		list:    &repositoryList{client: limited, maxAge: interval / 2},
		filter:  filter,
		workers: workers,
	}
}

// repositoryList reads the repositories one time for all collectors.
type repositoryList struct {
	client BackgroundClient
	maxAge time.Duration

	// mu is held during a read, so that the second caller gets its result.
	mu     sync.Mutex
	repos  []forgejo.Repository
	readAt time.Time
	// generation counts the reads, so that a caller can see a new list.
	generation uint64
}

// get gives the list and its generation. The caller must not change the list.
func (l *repositoryList) get(ctx context.Context) ([]forgejo.Repository, uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.generation == 0 || time.Since(l.readAt) >= l.maxAge {
		start := time.Now()
		repos, err := l.client.Repositories(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("read the repositories: %w", err)
		}
		l.repos, l.readAt = repos, start
		l.generation++
	}
	return l.repos, l.generation, nil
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
