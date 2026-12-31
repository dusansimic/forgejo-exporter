//go:build integration

package integration

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// The paged instance has max_response_items = 2, so each list here needs some
// pages.
func TestPaging(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client, rec := recordingClient(t, paged)
	const admin, count = forgejotest.AdminUser, 5

	want := []string{}
	for i := range count {
		name := "repo-" + strconv.Itoa(i)
		check(t, paged.CreateRepo(ctx, name))
		check(t, paged.RegisterRunner(ctx, "runner-"+strconv.Itoa(i), ""))
		want = append(want, name)
	}
	const repo = "repo-0"
	check(t, paged.CreateWorkflow(ctx, admin, repo, "wait.yml", forgejotest.Workflow("wait", "nolabel", "true")))
	for range count {
		check(t, paged.DispatchWorkflow(ctx, admin, repo, "wait.yml"))
	}
	eventually(t, func() bool {
		page, err := client.Runs(ctx, admin, repo, 1, 1)
		check(t, err)
		return page.TotalCount == count
	})

	if got := client.PageSize(ctx); got != 2 {
		t.Fatalf("page size %d, want 2", got)
	}
	rec.take()

	repos, err := client.Repositories(ctx)
	check(t, err)
	names := []string{}
	for _, r := range repos {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, want) {
		t.Errorf("repositories %v, want %v", names, want)
	}
	if requests := rec.take(); len(requests) != 3 {
		t.Errorf("%d requests for %d repositories, want 3: %v", len(requests), count, queries(requests))
	}

	runners, err := client.Runners(ctx)
	check(t, err)
	names = names[:0]
	for _, r := range runners {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"runner-0", "runner-1", "runner-2", "runner-3", "runner-4"}) {
		t.Errorf("runners %v after %v", names, queries(rec.take()))
	}
	rec.take()

	// Forgejo has many cron tasks. Compare with the number that it reports.
	tasks, err := client.CronTasks(ctx)
	check(t, err)
	requests := rec.take()
	total, err := strconv.Atoi(requests[0].header.Get("X-Total-Count"))
	check(t, err)
	if len(tasks) != total || total < count || len(requests) != (total+1)/2 {
		t.Errorf("%d of %d cron tasks in %d requests", len(tasks), total, len(requests))
	}

	checkRunPages(ctx, t, client, repo, count)

	// Here, because this instance has the repositories and the functions off.
	checkFunctionsOff(t)
}

func queries(exchanges []exchange) []string {
	var out []string
	for _, e := range exchanges {
		out = append(out, fmt.Sprintf("%s?%s", e.path, e.query))
	}
	return out
}

// checkRunPages reads all runs, one page after the other.
func checkRunPages(ctx context.Context, t *testing.T, client *forgejo.Client, repo string, count int) {
	t.Helper()
	ids := []int64{}
	for page := 1; page <= count; page++ {
		runs, err := client.Runs(ctx, forgejotest.AdminUser, repo, page, 50)
		check(t, err)
		if len(runs.Runs) > 2 {
			t.Errorf("page %d has %d runs", page, len(runs.Runs))
		}
		if len(runs.Runs) == 0 {
			break
		}
		for _, r := range runs.Runs {
			ids = append(ids, r.ID)
		}
	}
	newestFirst := slices.IsSortedFunc(ids, func(a, b int64) int { return int(b - a) })
	if len(slices.Compact(ids)) != count || !newestFirst {
		t.Errorf("run IDs %v, want %d in the order of the newest", ids, count)
	}
}
