package collector

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// epoch is the start of the exporter in the tests of the tracker.
var epoch = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

type fakeRun struct {
	id, index                 int64
	workflow, ref             string
	status                    forgejo.RunStatus
	created, started, stopped time.Time
}

type fakeRepo struct {
	id                         int64
	owner, name, branch        string
	noActions, archived, empty bool
	// runs are in the order of their IDs.
	runs      []*fakeRun
	lastIndex int64
}

func (r *fakeRepo) fullName() string { return r.owner + "/" + r.name }

func (r *fakeRepo) repository() forgejo.Repository {
	return forgejo.Repository{
		ID: r.id, Name: r.name, FullName: r.fullName(), Owner: forgejo.Owner{Login: r.owner},
		DefaultBranch: r.branch, HasActions: !r.noActions, Archived: r.archived, Empty: r.empty,
	}
}

// fakeForgejo keeps repositories and runs in memory and answers like Forgejo.
type fakeForgejo struct {
	// BackgroundClient is nil. It gives the methods of the optional collectors,
	// which optionalForgejo has.
	BackgroundClient
	mu       sync.Mutex
	repos    []*fakeRepo
	pageSize int
	lastRun  int64
	lastRepo int64
	clock    time.Time
	// redirects has the old names of renamed repositories.
	redirects map[string]int64
	// before runs before each request, without the lock. The request fails if
	// it returns an error.
	before func(call) error
	calls  []call
	jobs   []forgejo.Job
}

// call is one request.
type call struct {
	// op is "list", "jobs", "runs" or "run".
	op, repo    string
	page, limit int
	open        bool
	id          int64
}

func newFakeForgejo() *fakeForgejo {
	return &fakeForgejo{pageSize: maxPageSizeOfForgejo, clock: epoch, redirects: map[string]int64{}}
}

const maxPageSizeOfForgejo = 50

var errNotFound = &forgejo.StatusError{StatusCode: http.StatusNotFound, Path: "x"}

// now moves the clock one second and returns it.
func (f *fakeForgejo) now() time.Time {
	f.clock = f.clock.Add(time.Second)
	return f.clock
}

func (f *fakeForgejo) addRepo(name string) *fakeRepo {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastRepo++
	r := &fakeRepo{id: f.lastRepo, owner: "o", name: name, branch: "main"}
	f.repos = append(f.repos, r)
	delete(f.redirects, r.fullName())
	return r
}

func (f *fakeForgejo) rename(r *fakeRepo, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redirects[r.fullName()] = r.id
	r.name = name
	delete(f.redirects, r.fullName())
}

func (f *fakeForgejo) deleteRepo(r *fakeRepo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos = slices.DeleteFunc(f.repos, func(other *fakeRepo) bool { return other == r })
}

// add makes a run on the branch main. A completed run has all its times.
func (f *fakeForgejo) add(r *fakeRepo, workflow string, status forgejo.RunStatus) *fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastRun++
	r.lastIndex++
	run := &fakeRun{id: f.lastRun, index: r.lastIndex, workflow: workflow, ref: "main", created: f.now()}
	f.setStatus(run, status)
	r.runs = append(r.runs, run)
	return run
}

// addOld makes a completed run from before the start of the exporter.
func (f *fakeForgejo) addOld(r *fakeRepo, workflow string, status forgejo.RunStatus) *fakeRun {
	run := f.add(r, workflow, status)
	f.mu.Lock()
	defer f.mu.Unlock()
	run.created = epoch.Add(-time.Hour)
	run.started = epoch.Add(-59 * time.Minute)
	if !run.stopped.IsZero() {
		run.stopped = epoch.Add(-58 * time.Minute)
	}
	return run
}

// setStatus sets the status and the times that go with it. The caller holds the
// lock.
func (f *fakeForgejo) setStatus(run *fakeRun, status forgejo.RunStatus) {
	run.status = status
	switch status {
	case forgejo.StatusRunning:
		if run.started.IsZero() {
			run.started = f.now()
		}
	case forgejo.StatusSuccess, forgejo.StatusFailure, forgejo.StatusCancelled, forgejo.StatusSkipped:
		if run.started.IsZero() {
			run.started = f.now()
		}
		run.stopped = f.now()
	case forgejo.StatusWaiting, forgejo.StatusBlocked, forgejo.StatusUnknown:
		run.started, run.stopped = time.Time{}, time.Time{}
	}
}

// finish changes the status of a run. It is also a re-run if the status is open.
func (f *fakeForgejo) finish(run *fakeRun, status forgejo.RunStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setStatus(run, status)
}

func (f *fakeForgejo) delete(r *fakeRepo, run *fakeRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.runs = slices.DeleteFunc(r.runs, func(other *fakeRun) bool { return other == run })
}

func (f *fakeForgejo) request(c call) error {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	before := f.before
	f.mu.Unlock()
	if before != nil {
		return before(c)
	}
	return nil
}

// count gives the number of requests with the operation.
func (f *fakeForgejo) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.op == op {
			n++
		}
	}
	return n
}

func (f *fakeForgejo) Repositories(context.Context) ([]forgejo.Repository, error) {
	if err := f.request(call{op: "list"}); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []forgejo.Repository
	for _, r := range f.repos {
		out = append(out, r.repository())
	}
	return out, nil
}

func (f *fakeForgejo) Jobs(context.Context) ([]forgejo.Job, error) {
	if err := f.request(call{op: "jobs"}); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs), nil
}

// lookup finds a repository by its name or by an old name. The caller holds the
// lock.
func (f *fakeForgejo) lookup(fullName string) *fakeRepo {
	for _, r := range f.repos {
		if r.fullName() == fullName {
			return r
		}
	}
	for _, r := range f.repos {
		if r.id == f.redirects[fullName] {
			return r
		}
	}
	return nil
}

func (run *fakeRun) reply(repo int64) forgejo.Run {
	return forgejo.Run{
		ID: run.id, Index: run.index, Repository: forgejo.RunRepository{ID: repo},
		WorkflowID: run.workflow, Status: run.status, PrettyRef: run.ref,
		Created: forgejo.Time{Time: run.created}, Started: forgejo.Time{Time: run.started},
		Stopped: forgejo.Time{Time: run.stopped},
	}
}

func (f *fakeForgejo) Runs(
	_ context.Context, owner, repo string, page, limit int, statuses ...forgejo.RunStatus,
) (forgejo.RunPage, error) {
	full := owner + "/" + repo
	if err := f.request(call{op: "runs", repo: full, page: page, limit: limit, open: len(statuses) > 0}); err != nil {
		return forgejo.RunPage{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.lookup(full)
	if r == nil || r.noActions {
		return forgejo.RunPage{}, errNotFound
	}
	var all []forgejo.Run
	for _, run := range slices.Backward(r.runs) {
		if len(statuses) == 0 || slices.Contains(statuses, run.status) {
			all = append(all, run.reply(r.id))
		}
	}
	limit = min(limit, f.pageSize)
	from := min((page-1)*limit, len(all))
	return forgejo.RunPage{Runs: all[from:min(from+limit, len(all))], TotalCount: int64(len(all))}, nil
}

func (f *fakeForgejo) Run(_ context.Context, owner, repo string, id int64) (forgejo.Run, error) {
	full := owner + "/" + repo
	if err := f.request(call{op: "run", repo: full, id: id}); err != nil {
		return forgejo.Run{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.lookup(full)
	if r != nil && !r.noActions {
		if i, ok := slices.BinarySearchFunc(r.runs, id, func(run *fakeRun, id int64) int {
			return cmp.Compare(run.id, id)
		}); ok {
			return r.runs[i].reply(r.id), nil
		}
	}
	return forgejo.Run{}, errNotFound
}

// values gathers a collector. The key is the text form of a series. A histogram
// gives _count and _sum.
func seriesValues(tb testing.TB, c prometheus.Collector) map[string]float64 {
	tb.Helper()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(c)
	families, err := registry.Gather()
	if err != nil {
		tb.Fatal(err)
	}
	out := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", l.GetName(), l.GetValue()))
			}
			set := "{" + strings.Join(labels, ",") + "}"
			switch {
			case m.GetHistogram() != nil:
				out[family.GetName()+"_count"+set] = float64(m.GetHistogram().GetSampleCount())
				out[family.GetName()+"_sum"+set] = m.GetHistogram().GetSampleSum()
			case m.GetCounter() != nil:
				out[family.GetName()+set] = m.GetCounter().GetValue()
			default:
				out[family.GetName()+set] = m.GetGauge().GetValue()
			}
		}
	}
	return out
}
