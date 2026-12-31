package collector

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

func newActions(shared *Shared) *Actions {
	a := NewActions(shared, time.Minute, 5*time.Minute, slog.New(slog.DiscardHandler))
	a.tracker.start = epoch
	return a
}

func (f *fakeForgejo) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// runReads gives the repositories that the fake read since call number from.
func (f *fakeForgejo) runReads(from int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls[from:] {
		if c.op == "runs" {
			out = append(out, c.repo)
		}
	}
	return out
}

// The full pass reads all repositories and the fast passes only the active ones.
// The two collectors read the list one time for each interval.
func TestBackgroundSchedule(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFakeForgejo()
		idle, queued := f.addRepo("idle"), f.addRepo("queued")
		f.add(idle, "a.yml", success).created = time.Now().Add(-48 * time.Hour)
		f.add(queued, "a.yml", success).created = time.Now().Add(-48 * time.Hour)
		f.jobs = []forgejo.Job{{RepoID: queued.id}}

		shared := NewShared(f, 4, 5*time.Minute, RepositoryFilter{})
		repos := NewRepositories(shared, 5*time.Minute)
		actions := newActions(shared)
		if got := actions.Interval(); got != time.Minute {
			t.Errorf("interval %v", got)
		}
		status := NewStatus()
		stop := runInBackground(t, status, time.Second, repos, actions)
		defer stop()

		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := f.count("list"); got != 1 {
			t.Errorf("%d lists at the start, want 1", got)
		}
		if got := f.count("jobs"); got != 0 {
			t.Errorf("%d job reads in the full pass", got)
		}

		before := f.callCount()
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if got := f.count("jobs"); got != 4 {
			t.Errorf("%d job reads, want 4", got)
		}
		reads := f.runReads(before)
		if len(reads) != 4 || strings.Contains(strings.Join(reads, " "), "idle") {
			t.Errorf("fast passes read %v", reads)
		}

		before = f.callCount()
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := f.count("list"); got != 2 {
			t.Errorf("%d lists after 5 minutes, want 2", got)
		}
		if reads := f.runReads(before); len(reads) != 2 {
			t.Errorf("the full pass read %v", reads)
		}
	})
}

// A full pass each time, if the actions interval is the larger one.
func TestActionsLargeInterval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFakeForgejo()
		a := NewActions(NewShared(f, 4, time.Minute, RepositoryFilter{}), time.Hour, time.Minute, slog.New(slog.DiscardHandler))
		for range 3 {
			if err := a.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(a.Interval())
		}
		if f.count("list") != 3 || f.count("jobs") != 0 {
			t.Errorf("%d lists, %d job reads", f.count("list"), f.count("jobs"))
		}
	})
}

func TestActionsErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFakeForgejo()
		r := f.addRepo("r")
		a := newActions(NewShared(f, 4, 5*time.Minute, RepositoryFilter{}))
		var mu sync.Mutex
		broken := map[string]bool{"list": true}
		f.before = func(c call) error {
			mu.Lock()
			defer mu.Unlock()
			if broken[c.op] {
				return errors.New(c.op + " is broken")
			}
			return nil
		}
		set := func(ops ...string) {
			mu.Lock()
			defer mu.Unlock()
			clear(broken)
			for _, op := range ops {
				broken[op] = true
			}
		}
		pass := func(want string) {
			t.Helper()
			err := a.Pass(t.Context())
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("Pass = %v, want %q", err, want)
			}
			time.Sleep(time.Minute)
		}

		pass("list is broken")
		// The next pass is a full one again.
		set()
		pass("")
		if f.count("list") != 2 || f.count("jobs") != 1 {
			t.Errorf("%d lists, %d job reads", f.count("list"), f.count("jobs"))
		}

		run := f.add(r, "a.yml", success)
		f.jobs = []forgejo.Job{{RepoID: r.id}}
		set("jobs")
		pass("read the job queue: jobs is broken")
		set()
		pass("")
		f.finish(run, success)

		// The full pass fails. The fast passes keep the error, because they do
		// not read all repositories.
		set("runs")
		time.Sleep(5 * time.Minute)
		pass("1 of 1 repositories failed")
		set()
		f.jobs = nil
		r.noActions = false
		pass("1 of 1 repositories failed")
		time.Sleep(5 * time.Minute)
		pass("")

		// The list fails later. The active repositories are still read.
		f.add(r, "a.yml", failure)
		set("list")
		time.Sleep(5 * time.Minute)
		pass("list is broken")
		if got := seriesValues(t, a)[completed("o/r", "a.yml", failure)]; got != 1 {
			t.Errorf("%v failed runs, want 1", got)
		}
	})
}

// A scrape always gets one of the places of the client.
func TestBackgroundConcurrency(t *testing.T) {
	t.Parallel()

	for concurrency, want := range map[int]int{1: 1, 2: 1, 4: 3} {
		synctest.Test(t, func(t *testing.T) {
			f := newFakeForgejo()
			for i := range 10 {
				f.add(f.addRepo("r"+string(rune('a'+i))), "a.yml", success)
			}
			var mu sync.Mutex
			running, peak := 0, 0
			f.before = func(call) error {
				mu.Lock()
				running++
				peak = max(peak, running)
				mu.Unlock()
				time.Sleep(time.Second)
				mu.Lock()
				running--
				mu.Unlock()
				return nil
			}
			shared := NewShared(f, concurrency, time.Minute, RepositoryFilter{})
			repos := NewRepositories(shared, time.Minute)
			actions := newActions(shared)

			var wg sync.WaitGroup
			wg.Go(func() {
				if err := actions.Pass(t.Context()); err != nil {
					t.Error(err)
				}
			})
			wg.Go(func() {
				time.Sleep(2 * time.Second)
				// The list is older than half of the interval in this case.
				shared.list.mu.Lock()
				shared.list.readAt = time.Time{}
				shared.list.mu.Unlock()
				if err := repos.Pass(t.Context()); err != nil {
					t.Error(err)
				}
			})
			wg.Wait()
			if peak != want {
				t.Errorf("concurrency %d: %d requests at the same time, want %d", concurrency, peak, want)
			}
		})
	}
}

func TestActionsCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFakeForgejo()
		for i := range 10 {
			f.addRepo("r" + string(rune('a'+i)))
		}
		ctx, cancel := context.WithCancel(t.Context())
		a := newActions(NewShared(f, 2, time.Minute, RepositoryFilter{}))
		f.before = func(c call) error {
			if c.op == "runs" {
				cancel()
			}
			return nil
		}
		if err := a.Pass(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("Pass = %v", err)
		}
		if got := f.count("runs"); got > 2 {
			t.Errorf("%d requests after the stop", got)
		}
	})
}

// A defect in the read of one repository does not end the program.
func TestActionsPanic(t *testing.T) {
	t.Parallel()
	f := newFakeForgejo()
	f.addRepo("r")
	a := newActions(NewShared(f, 4, time.Minute, RepositoryFilter{}))
	f.before = func(c call) error {
		if c.op == "runs" {
			panic("defect")
		}
		return nil
	}
	if err := a.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "panic: defect") {
		t.Errorf("Pass = %v", err)
	}
}
