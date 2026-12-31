package collector

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// listClient gives a fixed repository list.
type listClient struct {
	*fakeForgejo
	repos []forgejo.Repository
	err   error
}

func (c *listClient) Repositories(context.Context) ([]forgejo.Repository, error) {
	return c.repos, c.err
}

func TestRepositories(t *testing.T) {
	t.Parallel()
	mirrored := forgejo.Time{Time: time.Unix(1000, 0)}
	client := &listClient{fakeForgejo: newFakeForgejo(), repos: []forgejo.Repository{
		{
			ID: 1, FullName: "o/code", Private: true, SizeKiB: 3, Stars: 4, Forks: 5, Watchers: 6, OpenIssues: 7,
			OpenPulls: 8, Releases: 9, MirrorUpdated: mirrored,
		},
		{ID: 2, FullName: "o/mirror", Mirror: true, MirrorUpdated: mirrored, Archived: true},
		// A mirror that never synced, for example a push of a broken import.
		{ID: 3, FullName: "o/new-mirror", Mirror: true, Fork: true, Internal: true},
		// A rename between two pages can give a name two times.
		{ID: 4, FullName: "o/code"},
		{ID: 5, FullName: "o/secret"},
		{ID: 6, FullName: "x/other"},
	}}
	filter := RepositoryFilter{Include: regexp.MustCompile("^o/.*$"), Exclude: regexp.MustCompile("^o/secret$")}
	c := NewRepositories(NewShared(client, 4, time.Minute, filter), time.Minute)
	if n := testutil.CollectAndCount(c); n != 0 {
		t.Errorf("%d series before the first pass", n)
	}
	if err := c.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := seriesValues(t, c)
	for series, want := range map[string]float64{
		`forgejo_repository_size_bytes{repository="o/code"}`:                                                                  3072,
		`forgejo_repository_stars{repository="o/code"}`:                                                                       4,
		`forgejo_repository_forks{repository="o/code"}`:                                                                       5,
		`forgejo_repository_watchers{repository="o/code"}`:                                                                    6,
		`forgejo_repository_open_issues{repository="o/code"}`:                                                                 7,
		`forgejo_repository_open_pull_requests{repository="o/code"}`:                                                          8,
		`forgejo_repository_releases{repository="o/code"}`:                                                                    9,
		`forgejo_repository_info{archived="false",fork="false",mirror="false",repository="o/code",visibility="private"}`:      1,
		`forgejo_repository_info{archived="true",fork="false",mirror="true",repository="o/mirror",visibility="public"}`:       1,
		`forgejo_repository_info{archived="false",fork="true",mirror="true",repository="o/new-mirror",visibility="internal"}`: 1,
		`forgejo_repository_mirror_last_attempt_timestamp_seconds{repository="o/mirror"}`:                                     1000,
	} {
		if got[series] != want {
			t.Errorf("%s = %v, want %v", series, got[series], want)
		}
	}
	for series := range got {
		if strings.Contains(series, "secret") || strings.Contains(series, "x/other") {
			t.Errorf("the filter does not remove %s", series)
		}
	}
	if n := testutil.CollectAndCount(c, "forgejo_repository_mirror_last_attempt_timestamp_seconds"); n != 1 {
		t.Errorf("%d mirror times, want 1", n)
	}
	problems, err := testutil.CollectAndLint(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %s", p.Metric, p.Text)
	}
}

func TestRepositoriesStale(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := &listClient{fakeForgejo: newFakeForgejo(), repos: []forgejo.Repository{{ID: 1, FullName: "o/r"}}}
		c := NewRepositories(NewShared(client, 4, time.Minute, RepositoryFilter{}), time.Minute)
		if err := c.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}

		client.err = errors.New("down")
		time.Sleep(time.Minute)
		if err := c.Pass(t.Context()); !errors.Is(err, client.err) {
			t.Fatalf("Pass = %v", err)
		}
		time.Sleep(2*time.Minute - time.Second)
		if testutil.CollectAndCount(c) == 0 {
			t.Error("the gauges are gone before 3 intervals")
		}
		time.Sleep(time.Second)
		if n := testutil.CollectAndCount(c); n != 0 {
			t.Errorf("%d series after 3 intervals", n)
		}

		client.err = nil
		if err := c.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		if testutil.CollectAndCount(c) == 0 {
			t.Error("the gauges do not come back")
		}
	})
}
