package collector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	success   = forgejo.StatusSuccess
	failure   = forgejo.StatusFailure
	cancelled = forgejo.StatusCancelled
	skipped   = forgejo.StatusSkipped
	waiting   = forgejo.StatusWaiting
	running   = forgejo.StatusRunning
	blocked   = forgejo.StatusBlocked
)

// harness drives a tracker against a fake Forgejo.
type harness struct {
	t          *testing.T
	forgejo    *fakeForgejo
	tracker    *RunTracker
	generation uint64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	f := newFakeForgejo()
	return &harness{t: t, forgejo: f, tracker: NewRunTracker(f, RepositoryFilter{}, epoch, time.Hour)}
}

// pass is a full pass. It returns the errors of the updates.
func (h *harness) pass() error {
	h.t.Helper()
	repos, err := h.forgejo.Repositories(h.t.Context())
	if err != nil {
		return err
	}
	h.generation++
	var failures []error
	for _, id := range h.tracker.Sync(h.generation, repos) {
		failures = append(failures, h.tracker.Update(h.t.Context(), id))
	}
	return errors.Join(failures...)
}

func (h *harness) mustPass() {
	h.t.Helper()
	if err := h.pass(); err != nil {
		h.t.Fatal(err)
	}
}

func completed(repo, workflow string, status forgejo.RunStatus) string {
	return fmt.Sprintf("forgejo_actions_runs_completed_total{repository=%q,status=%q,workflow=%q}",
		repo, status, workflow)
}

func green(repo, workflow string) string {
	return fmt.Sprintf("forgejo_actions_workflow_last_run_success{repository=%q,workflow=%q}", repo, workflow)
}

func greenTime(repo, workflow string) string {
	return fmt.Sprintf("forgejo_actions_workflow_last_run_timestamp_seconds{repository=%q,workflow=%q}",
		repo, workflow)
}

const skippedTotal = "forgejo_exporter_runs_skipped_total{}"

// expect compares some series. -1 means that the series is absent.
func (h *harness) expect(want map[string]float64) {
	h.t.Helper()
	got := seriesValues(h.t, h.tracker)
	for _, series := range slices.Sorted(maps.Keys(want)) {
		value, ok := got[series]
		switch {
		case want[series] == -1 && ok:
			h.t.Errorf("%s = %v, want no series", series, value)
		case want[series] != -1 && !ok:
			h.t.Errorf("%s is absent, want %v", series, want[series])
		case ok && value != want[series]:
			h.t.Errorf("%s = %v, want %v", series, value, want[series])
		}
	}
}

// total is the sum of all completed counters.
func (h *harness) total() int {
	h.t.Helper()
	sum := 0.0
	for series, value := range seriesValues(h.t, h.tracker) {
		if regexp.MustCompile(`^forgejo_actions_runs_completed_total`).MatchString(series) {
			sum += value
		}
	}
	return int(sum)
}

func TestTrackerStartup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")

	f.addOld(r, "old.yml", success)
	// This run is open and older than the newest 10.
	stuck := f.addOld(r, "stuck.yml", blocked)
	for range 9 {
		f.addOld(r, "good.yml", success)
	}
	broken := f.addOld(r, "bad.yml", failure)

	h.mustPass()
	h.expect(map[string]float64{
		completed("o/r", "good.yml", success):  0,
		completed("o/r", "good.yml", failure):  0,
		completed("o/r", "bad.yml", cancelled): 0,
		completed("o/r", "bad.yml", skipped):   0,
		completed("o/r", "stuck.yml", success): 0,
		// Outside of the newest 10 and not open.
		completed("o/r", "old.yml", success):                        -1,
		green("o/r", "good.yml"):                                    1,
		green("o/r", "bad.yml"):                                     0,
		greenTime("o/r", "bad.yml"):                                 float64(broken.stopped.Unix()),
		`forgejo_actions_run_queue_seconds_count{repository="o/r"}`: 0,
		skippedTotal: 0,
	})

	f.finish(stuck, success)
	h.mustPass()
	h.mustPass()
	h.expect(map[string]float64{
		completed("o/r", "stuck.yml", success): 1,
		green("o/r", "stuck.yml"):              1,
		completed("o/r", "good.yml", success):  0,
	})
	if got := h.total(); got != 1 {
		t.Errorf("%d runs counted, want 1", got)
	}
}

// A run that is open at the start and completes during the first read counts.
func TestTrackerCompletesAtFirstRead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	run := f.addOld(r, "ci.yml", running)

	// Between the read of the open runs and the read of the newest runs.
	f.before = func(c call) error {
		if c.op == "runs" && !c.open && c.limit == baselineRuns {
			f.finish(run, success)
		}
		return nil
	}
	h.mustPass()
	f.before = nil
	h.expect(map[string]float64{completed("o/r", "ci.yml", success): 1})
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "ci.yml", success): 1, skippedTotal: 0})
}

func TestTrackerNewAndOpenRuns(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()

	open := f.add(r, "a.yml", waiting)
	f.add(r, "a.yml", success)
	f.add(r, "a.yml", skipped)
	h.mustPass()
	h.expect(map[string]float64{
		completed("o/r", "a.yml", success): 1,
		completed("o/r", "a.yml", skipped): 1,
		completed("o/r", "a.yml", failure): 0,
		green("o/r", "a.yml"):              1,
	})

	f.finish(open, running)
	h.mustPass()
	f.finish(open, failure)
	h.mustPass()
	h.mustPass()
	h.expect(map[string]float64{
		completed("o/r", "a.yml", success): 1,
		completed("o/r", "a.yml", failure): 1,
		// The newer successful run is the verdict.
		green("o/r", "a.yml"): 1,
	})

	// Start 1 s and stop 1 s after the clock of the run before.
	h.expect(map[string]float64{
		`forgejo_actions_run_queue_seconds_count{repository="o/r"}`:                     3,
		`forgejo_actions_run_duration_seconds_count{repository="o/r",workflow="a.yml"}`: 3,
	})
}

func TestTrackerHistograms(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()

	run := f.add(r, "a.yml", success)
	run.created, run.started, run.stopped = epoch.Add(time.Second), epoch.Add(31*time.Second), epoch.Add(91*time.Second)
	// A run that no runner took has no start.
	early := f.add(r, "a.yml", cancelled)
	early.started = time.Time{}
	h.mustPass()

	h.expect(map[string]float64{
		completed("o/r", "a.yml", cancelled):                                            1,
		`forgejo_actions_run_queue_seconds_count{repository="o/r"}`:                     1,
		`forgejo_actions_run_queue_seconds_sum{repository="o/r"}`:                       30,
		`forgejo_actions_run_duration_seconds_count{repository="o/r",workflow="a.yml"}`: 1,
		`forgejo_actions_run_duration_seconds_sum{repository="o/r",workflow="a.yml"}`:   60,
	})
}

// Only a success or a failure on the default branch says if the branch is red.
func TestTrackerVerdict(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()

	older := f.add(r, "a.yml", running)
	f.add(r, "a.yml", failure)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 0})

	f.add(r, "a.yml", cancelled)
	f.add(r, "a.yml", skipped)
	pr := f.add(r, "a.yml", success)
	pr.ref = "#12"
	other := f.add(r, "a.yml", success)
	other.ref = "feature"
	// An older run that ends later does not replace a newer one.
	f.finish(older, success)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 0, completed("o/r", "a.yml", success): 3})

	f.add(r, "a.yml", success)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 1})
}

func TestTrackerDuplicateOnTwoPages(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	f.pageSize = 2
	r := f.addRepo("r")
	f.addOld(r, "a.yml", success)
	h.mustPass()

	for range 4 {
		f.add(r, "a.yml", success)
	}
	added := false
	f.before = func(c call) error {
		// A new run moves the others to the next page.
		if c.op == "runs" && c.page == 2 && !added {
			added = true
			f.add(r, "a.yml", failure)
		}
		return nil
	}
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 4, completed("o/r", "a.yml", failure): 0})
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 4, completed("o/r", "a.yml", failure): 1})
}

// A deleted run moves the others back, and the next page can miss one.
func TestTrackerDeletionDuringPaging(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	f.pageSize = 2
	r := f.addRepo("r")
	first := f.addOld(r, "a.yml", success)
	h.mustPass()

	var runs []*fakeRun
	for range 5 {
		runs = append(runs, f.add(r, "a.yml", success))
	}
	h.mustPass()
	for range 5 {
		f.add(r, "a.yml", failure)
	}
	deleted := false
	f.before = func(c call) error {
		if c.op == "runs" && c.page == 2 && !deleted {
			deleted = true
			// The newest run is on page 1, which the read has already.
			f.delete(r, r.runs[len(r.runs)-1])
			f.delete(r, first)
		}
		return nil
	}
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 5, completed("o/r", "a.yml", failure): 5})
	if len(runs) != 5 || !deleted {
		t.Fatal("the test did not delete")
	}
}

func TestTrackerDeletedOpenRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	f.addOld(r, "a.yml", success)
	h.mustPass()

	open := f.add(r, "a.yml", running)
	h.mustPass()
	// The run completes and is deleted between two passes.
	f.delete(r, open)
	h.mustPass()
	requests := f.count("run")
	h.mustPass()
	if f.count("run") != requests {
		t.Error("the tracker still asks for the deleted run")
	}
	if got := h.total(); got != 0 {
		t.Errorf("%d runs counted, want 0", got)
	}
}

// Without a run in the list, the name is not proven. The 404 has an effect after
// a new repository list.
func TestTrackerAllRunsDeleted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	open := f.add(r, "a.yml", running)
	h.mustPass()

	f.delete(r, open)
	h.mustPass()
	h.mustPass()
	requests := f.count("run")
	h.mustPass()
	if f.count("run") != requests {
		t.Error("the tracker still asks for the deleted run")
	}
}

func TestTrackerRename(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("old")
	h.mustPass()
	open := f.add(r, "a.yml", running)
	f.add(r, "a.yml", success)
	h.mustPass()

	f.rename(r, "new")
	// Before the next list, Forgejo redirects the old name.
	f.finish(open, failure)
	if err := h.tracker.Update(t.Context(), r.id); err != nil {
		t.Fatal(err)
	}
	h.expect(map[string]float64{completed("o/old", "a.yml", failure): 1})

	f.add(r, "a.yml", success)
	h.mustPass()
	h.expect(map[string]float64{
		completed("o/new", "a.yml", success):                          2,
		completed("o/new", "a.yml", failure):                          1,
		completed("o/old", "a.yml", success):                          -1,
		green("o/old", "a.yml"):                                       -1,
		green("o/new", "a.yml"):                                       1,
		`forgejo_actions_run_queue_seconds_count{repository="o/new"}`: 3,
		`forgejo_actions_run_queue_seconds_count{repository="o/old"}`: -1,
	})
}

// A new repository takes the old name before the next list.
func TestTrackerNameReused(t *testing.T) {
	t.Parallel()

	for _, withRuns := range []bool{false, true} {
		t.Run(strconv.FormatBool(withRuns), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			f := h.forgejo
			r := f.addRepo("r")
			h.mustPass()
			open := f.add(r, "a.yml", running)
			f.add(r, "a.yml", failure)
			h.mustPass()

			f.rename(r, "backup")
			fresh := f.addRepo("r")
			if withRuns {
				f.add(fresh, "b.yml", success)
				f.add(fresh, "b.yml", success)
			}
			// The fast pass still has the old name.
			if err := h.tracker.Update(t.Context(), r.id); err != nil {
				t.Fatal(err)
			}
			h.expect(map[string]float64{
				completed("o/r", "b.yml", success): -1,
				green("o/r", "a.yml"):              0,
			})

			f.finish(open, success)
			h.mustPass()
			h.mustPass()
			want := map[string]float64{
				completed("o/backup", "a.yml", success): 1,
				completed("o/backup", "a.yml", failure): 1,
				completed("o/r", "a.yml", success):      -1,
			}
			if withRuns {
				want[completed("o/r", "b.yml", success)] = 2
			}
			h.expect(want)
		})
	}
}

// A repository that the list misses has no series if its name is in use.
func TestTrackerNameShadowed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	gone := f.addRepo("r")
	f.add(gone, "a.yml", success)
	h.mustPass()

	f.deleteRepo(gone)
	fresh := f.addRepo("r")
	f.add(fresh, "b.yml", success)
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): -1, completed("o/r", "b.yml", success): 1})
}

func TestTrackerTooManyRuns(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	f.addOld(r, "a.yml", success)
	h.mustPass()

	const extra = 7
	for range maxRunPages*maxPageSizeOfForgejo + extra {
		f.add(r, "a.yml", success)
	}
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 1000, skippedTotal: extra})
	pages := f.count("runs")
	h.mustPass()
	// Only the probe.
	if got := f.count("runs") - pages; got != 1 {
		t.Errorf("%d requests after the limit, want 1", got)
	}
}

// Exactly 20 pages of new runs lose nothing.
func TestTrackerExactlyAllPages(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	f.pageSize = 2
	r := f.addRepo("r")
	f.addOld(r, "a.yml", success)
	h.mustPass()
	for range 2 * maxRunPages {
		f.add(r, "a.yml", success)
	}
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 2 * maxRunPages, skippedTotal: 0})
}

func TestTrackerNewRepository(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	h.mustPass()

	r := f.addRepo("new")
	// For example a repository that was not visible before.
	for range 12 {
		f.addOld(r, "a.yml", success)
	}
	stuck := f.addOld(r, "a.yml", waiting)
	for range 60 {
		f.add(r, "a.yml", success)
	}
	h.mustPass()
	h.expect(map[string]float64{completed("o/new", "a.yml", success): 60, skippedTotal: 0})
	f.finish(stuck, success)
	h.mustPass()
	h.expect(map[string]float64{completed("o/new", "a.yml", success): 61})
}

// A repository that had no run at the start can show old runs later, for example
// after a transfer to its old owner.
func TestTrackerOldRunsAppearLater(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	f.addOld(r, "a.yml", failure)
	f.addOld(r, "a.yml", success)
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 0, green("o/r", "a.yml"): 1})
}

func TestTrackerErrorInPaging(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	f.pageSize = 2
	r := f.addRepo("r")
	f.addOld(r, "a.yml", success)
	h.mustPass()
	open := f.add(r, "a.yml", running)
	h.mustPass()

	for range 6 {
		f.add(r, "a.yml", success)
	}
	f.finish(open, failure)
	broken := errors.New("broken")
	f.before = func(c call) error {
		if c.op == "runs" && c.page == 2 {
			return broken
		}
		return nil
	}
	if err := h.pass(); !errors.Is(err, broken) {
		t.Fatalf("pass = %v, want the error of the page", err)
	}
	// The open run does not depend on the pages.
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 0, completed("o/r", "a.yml", failure): 1})

	f.before = nil
	h.mustPass()
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 6, completed("o/r", "a.yml", failure): 1})
}

func TestTrackerErrorAtFirstScan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	open := f.addOld(r, "a.yml", running)
	f.before = func(c call) error {
		if c.op == "runs" && !c.open {
			return errors.New("broken")
		}
		return nil
	}
	if err := h.pass(); err == nil {
		t.Fatal("want an error")
	}
	f.before = nil
	f.add(r, "a.yml", success)
	h.mustPass()
	f.finish(open, success)
	h.mustPass()
	h.expect(map[string]float64{completed("o/r", "a.yml", success): 2})
}

// One repository with an error does not stop the others.
func TestTrackerOneBrokenRepository(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	broken, good := f.addRepo("broken"), f.addRepo("good")
	h.mustPass()
	f.add(broken, "a.yml", success)
	f.add(good, "a.yml", success)
	f.before = func(c call) error {
		if c.repo == "o/broken" {
			return errors.New("boom")
		}
		return nil
	}
	err := h.pass()
	if err == nil || err.Error() != "o/broken: boom" {
		t.Errorf("pass = %v", err)
	}
	h.expect(map[string]float64{completed("o/good", "a.yml", success): 1})
}

func TestTrackerRerun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	run := f.add(r, "a.yml", failure)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 0})

	f.finish(run, waiting)
	h.mustPass()
	f.finish(run, running)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 0})
	f.finish(run, success)
	h.mustPass()
	h.mustPass()
	h.expect(map[string]float64{
		green("o/r", "a.yml"):              1,
		greenTime("o/r", "a.yml"):          float64(run.stopped.Unix()),
		completed("o/r", "a.yml", failure): 1,
		completed("o/r", "a.yml", success): 0,
	})
}

func TestTrackerDeletedFailedRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	f.add(r, "a.yml", success)
	bad := f.add(r, "a.yml", failure)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 0})

	f.delete(r, bad)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 1, completed("o/r", "a.yml", failure): 1})
}

func TestTrackerDefaultBranch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	dev := f.addOld(r, "a.yml", failure)
	dev.ref = "dev"
	f.addOld(r, "a.yml", success)
	f.addOld(r, "only-main.yml", success)
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 1, green("o/r", "only-main.yml"): 1})

	r.branch = "dev"
	h.mustPass()
	h.expect(map[string]float64{
		green("o/r", "a.yml"):         0,
		green("o/r", "only-main.yml"): -1,
	})
	if got := h.total(); got != 0 {
		t.Errorf("%d runs counted, want 0", got)
	}

	// An error keeps the work for the next pass.
	r.branch = "main"
	f.before = func(c call) error {
		if c.op == "runs" && c.limit == baselineRuns {
			return errors.New("broken")
		}
		return nil
	}
	if err := h.pass(); err == nil {
		t.Fatal("want an error")
	}
	h.expect(map[string]float64{green("o/r", "a.yml"): -1})
	f.before = nil
	h.mustPass()
	h.expect(map[string]float64{green("o/r", "a.yml"): 1, green("o/r", "only-main.yml"): 1})
}

func TestTrackerLostRepository(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	f.add(r, "a.yml", success)
	h.mustPass()
	series := completed("o/r", "a.yml", success)

	// One list can miss a repository because the pages move.
	f.deleteRepo(r)
	h.mustPass()
	h.expect(map[string]float64{series: 1})
	f.repos = append(f.repos, r)
	h.mustPass()
	f.deleteRepo(r)
	h.mustPass()
	h.expect(map[string]float64{series: 1})
	// The same list again does not count.
	h.tracker.Sync(h.generation, nil)
	h.expect(map[string]float64{series: 1})
	h.mustPass()
	h.expect(map[string]float64{series: -1})
}

// A 404 removes the series at once. The state stays, so that nothing counts two
// times if the repository comes back.
func TestTrackerNotFound(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	f.add(r, "a.yml", success)
	h.mustPass()
	series := completed("o/r", "a.yml", success)

	r.noActions = true
	if err := h.tracker.Update(t.Context(), r.id); err != nil {
		t.Fatalf("a 404 is not an error: %v", err)
	}
	h.expect(map[string]float64{series: -1})
	if ids := h.tracker.Active(nil); len(ids) != 0 {
		t.Errorf("active %v", ids)
	}

	r.noActions = false
	h.mustPass()
	h.expect(map[string]float64{series: 1})
}

func TestTrackerEligible(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.tracker.filter = RepositoryFilter{Exclude: regexp.MustCompile("^o/hidden$")}
	f := h.forgejo
	r := f.addRepo("r")
	noActions, archived, empty, hidden := f.addRepo("a"), f.addRepo("b"), f.addRepo("c"),
		f.addRepo("hidden")
	noActions.noActions, archived.archived, empty.empty = true, true, true
	f.add(r, "a.yml", success)
	f.add(hidden, "a.yml", success)
	h.mustPass()
	if got := f.count("runs"); got != 3 {
		t.Errorf("%d requests, want 3 for one repository", got)
	}
	series := completed("o/r", "a.yml", success)

	r.archived = true
	h.mustPass()
	h.expect(map[string]float64{series: -1})
	r.archived = false
	h.mustPass()
	h.expect(map[string]float64{series: 1})

	f.rename(r, "hidden2")
	f.rename(hidden, "x")
	f.rename(r, "hidden")
	h.mustPass()
	h.expect(map[string]float64{series: -1, completed("o/hidden", "a.yml", success): -1})
}

func TestTrackerActive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		f := h.forgejo
		recent, idle, queued := f.addRepo("recent"), f.addRepo("idle"), f.addRepo("queued")
		f.add(recent, "a.yml", success).created = time.Now().Add(-23 * time.Hour)
		f.add(idle, "a.yml", success).created = time.Now().Add(-25 * time.Hour)
		h.mustPass()

		got := h.tracker.Active([]forgejo.Job{{RepoID: queued.id}, {RepoID: 999}})
		if want := []int64{recent.id, queued.id}; !slices.Equal(got, want) {
			t.Errorf("active %v, want %v", got, want)
		}
		time.Sleep(2 * time.Hour)
		if got := h.tracker.Active(nil); len(got) != 0 {
			t.Errorf("active %v, want none", got)
		}
	})
}

// Old verdicts go away. The counters stay.
func TestTrackerStaleVerdicts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		f := h.forgejo
		r := f.addRepo("r")
		h.mustPass()
		f.add(r, "a.yml", success)
		h.mustPass()

		f.before = func(call) error { return errors.New("down") }
		time.Sleep(time.Hour - time.Second)
		h.expect(map[string]float64{green("o/r", "a.yml"): 1})
		time.Sleep(time.Second)
		h.expect(map[string]float64{
			green("o/r", "a.yml"):              -1,
			greenTime("o/r", "a.yml"):          -1,
			completed("o/r", "a.yml", success): 1,
		})

		f.before = nil
		h.mustPass()
		h.expect(map[string]float64{green("o/r", "a.yml"): 1})
	})
}

func TestTrackerCancelledContext(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	f := h.forgejo
	r := f.addRepo("r")
	h.mustPass()
	open := f.add(r, "a.yml", running)
	h.mustPass()
	f.finish(open, success)

	ctx, cancel := context.WithCancel(t.Context())
	f.before = func(call) error {
		cancel()
		return nil
	}
	if err := h.tracker.Update(ctx, r.id); !errors.Is(err, context.Canceled) {
		t.Errorf("Update = %v", err)
	}
}
