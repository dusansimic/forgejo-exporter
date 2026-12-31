package collector

import (
	"context"
	"errors"
	"flag"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// The model test runs a fake Forgejo that changes while the tracker reads it,
// also between two requests of one read. At the end each counter must be equal
// to the truth.
//
//	go test -run TrackerModel -count=200 ./internal/collector/
//	go test -run TrackerModel/reruns/1234 ./internal/collector/ -model.seed=1234
var modelSeed = flag.Uint64("model.seed", 0, "first seed of the model test")

// modelSeedsPerRun is the number of seeds of each variant in one run. A run with
// -count continues with the next seeds.
const modelSeedsPerRun = 40

var modelRuns uint64

type modelOptions struct {
	// reruns and branches exclude each other. With both, a run that runs again
	// during a change of the branch is not the verdict until a newer run.
	reruns, branches bool
	// deleteRepos removes repositories with their counters.
	deleteRepos bool
	// pageLimit makes the reads end before lastID, so that runs are skipped.
	// A read that the limit ends during the first scan cannot know how many of
	// the runs that it did not read are old. So with a limit there are no new
	// repositories, and nothing happens before the first scans.
	pageLimit int
}

func TestTrackerModel(t *testing.T) {
	t.Parallel()
	first := *modelSeed + modelRuns*modelSeedsPerRun
	modelRuns++

	variants := map[string]modelOptions{
		"reruns":   {reruns: true, deleteRepos: true},
		"branches": {branches: true, deleteRepos: true},
		"limit":    {reruns: true, pageLimit: 2},
	}
	for name, options := range variants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var skippedRuns int64
			for seed := first; seed < first+modelSeedsPerRun; seed++ {
				t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
					m := newModel(t, seed, options)
					m.run()
					skippedRuns += m.tracker.skipped
				})
			}
			// Without a skipped run, the variant does not test the limit.
			if options.pageLimit > 0 && skippedRuns == 0 && !t.Failed() && *modelSeed == 0 {
				t.Error("no seed skipped a run")
			}
		})
	}
}

// truth is what the model knows about one run.
type truth struct {
	// must says that the run has to count when it completes.
	must bool
	// status is the status of its first completion.
	status forgejo.RunStatus
	// before is the status before a re-run.
	before forgejo.RunStatus
	// settled means that the tracker had a good read after the completion. Only
	// then the model deletes the run or starts it again: before that, the
	// tracker cannot know it.
	settled bool
}

type model struct {
	t       *testing.T
	rng     *rand.Rand
	options modelOptions
	f       *fakeForgejo
	tracker *RunTracker

	runs map[*fakeRun]*truth
	// history has all runs of each repository, also the deleted ones.
	history map[*fakeRepo][]*fakeRun
	// omitted is the repository that the last list did not have.
	omitted    *fakeRepo
	generation uint64
	names      int
	// calm stops the changes and the errors.
	calm      bool
	errorRate float64
}

var (
	modelWorkflows = []string{"a.yml", "b.yml"}
	modelRefs      = []string{"main", "main", "main", "dev", "#3"}
	openStates     = []forgejo.RunStatus{waiting, running, blocked}
	doneStates     = []forgejo.RunStatus{success, success, failure, failure, cancelled, skipped}
)

func pick[T any](rng *rand.Rand, items []T) T { return items[rng.IntN(len(items))] }

func newModel(t *testing.T, seed uint64, options modelOptions) *model {
	t.Helper()
	f := newFakeForgejo()
	m := &model{
		t: t, rng: rand.New(rand.NewPCG(seed, 1)), options: options, f: f,
		runs: map[*fakeRun]*truth{}, history: map[*fakeRepo][]*fakeRun{},
	}
	f.pageSize = 2 + m.rng.IntN(4)
	m.errorRate = 0.15 * m.rng.Float64()
	m.tracker = NewRunTracker(f, RepositoryFilter{}, epoch, 1<<62)
	m.tracker.maxPages = 1000
	if options.pageLimit > 0 {
		f.pageSize = 3
		m.tracker.maxPages = options.pageLimit
	}
	for range 1 + m.rng.IntN(3) {
		m.newRepo()
	}
	f.before = m.request
	return m
}

func (m *model) newRepo() {
	m.names++
	m.repoWithName("r" + strconv.Itoa(m.names))
}

// repoWithName adds a repository with some old runs.
func (m *model) repoWithName(name string) {
	r := m.f.addRepo(name)
	for range m.rng.IntN(14) {
		run := m.f.addOld(r, pick(m.rng, modelWorkflows), pick(m.rng, doneStates))
		run.ref = pick(m.rng, modelRefs)
		m.record(r, run, false)
	}
	for range m.rng.IntN(3) {
		run := m.f.addOld(r, pick(m.rng, modelWorkflows), pick(m.rng, openStates))
		run.ref = pick(m.rng, modelRefs)
		m.record(r, run, true)
	}
}

func (m *model) record(r *fakeRepo, run *fakeRun, must bool) {
	entry := &truth{must: must}
	if ended(run.status) {
		entry.status = run.status
	}
	m.runs[run] = entry
	m.history[r] = append(m.history[r], run)
}

func ended(status forgejo.RunStatus) bool {
	return status == success || status == failure || status == cancelled || status == skipped
}

// scanned reports whether the tracker had a good read of the repository, or has
// nothing to read.
func (m *model) scanned(r *fakeRepo) bool {
	m.tracker.mu.Lock()
	defer m.tracker.mu.Unlock()
	state := m.tracker.repos[r.id]
	return len(r.runs) == 0 || (state != nil && state.lastID > 0)
}

func (m *model) allScanned() bool {
	for _, r := range m.f.repos {
		if !m.scanned(r) {
			return false
		}
	}
	return true
}

// request runs before each request of the tracker.
func (m *model) request(call) error {
	if m.calm || (m.options.pageLimit > 0 && !m.allScanned()) {
		return nil
	}
	if m.rng.Float64() < 0.25 {
		m.change(false)
	}
	if m.rng.Float64() < m.errorRate {
		return errors.New("flaky")
	}
	return nil
}

// change does one random thing. between says that no request is on the way.
func (m *model) change(between bool) {
	if len(m.f.repos) == 0 {
		m.newRepo()
		return
	}
	r := pick(m.rng, m.f.repos)
	switch n := m.rng.IntN(100); {
	case n < 35:
		status := pick(m.rng, openStates)
		if m.rng.IntN(3) == 0 {
			status = pick(m.rng, doneStates)
		}
		count := 1
		// More runs than the pages can hold.
		if m.options.pageLimit > 0 && m.rng.IntN(5) == 0 {
			count = 5 + m.rng.IntN(10)
		}
		for range count {
			run := m.f.add(r, pick(m.rng, modelWorkflows), status)
			run.ref = pick(m.rng, modelRefs)
			m.record(r, run, true)
		}
	case n < 70:
		m.progress(r)
	case n < 78:
		m.deleteRun(r)
	case n < 86:
		if m.options.reruns {
			m.rerun(r)
		} else if m.options.branches {
			r.branch = pick(m.rng, []string{"main", "dev"})
		}
	case n < 90:
		m.names++
		old := r.name
		m.f.rename(r, "r"+strconv.Itoa(m.names))
		// A new repository takes the old name. Between the two requests of one
		// read, this is too fast for a person.
		if between && m.options.pageLimit == 0 && m.rng.IntN(2) == 0 {
			m.repoWithName(old)
		}
	case n < 93:
		if len(m.f.repos) < 5 && m.options.pageLimit == 0 {
			m.newRepo()
		}
	case n < 95:
		if m.options.deleteRepos {
			m.f.deleteRepo(r)
		}
	}
}

func (m *model) progress(r *fakeRepo) {
	var open []*fakeRun
	for _, run := range r.runs {
		// An old run that was not seen open is not the job of the tracker.
		if !ended(run.status) && (run.created.After(epoch) || m.scanned(r)) {
			open = append(open, run)
		}
	}
	if len(open) == 0 {
		return
	}
	run := pick(m.rng, open)
	if m.rng.IntN(4) == 0 {
		m.f.finish(run, running)
		return
	}
	m.complete(run, pick(m.rng, doneStates))
}

func (m *model) complete(run *fakeRun, status forgejo.RunStatus) {
	entry := m.runs[run]
	// A successful run that runs again stays successful: the tracker reads only
	// failed runs again. A failed run that runs again gets a result again: a
	// cancel keeps the old result in the tracker.
	switch {
	case entry.before == success:
		status = success
	case entry.before == failure && status != success:
		status = failure
	}
	m.f.finish(run, status)
	if entry.status == "" {
		entry.status = status
	}
}

// verdict is the newest run of the branch with a result.
func (m *model) verdict(r *fakeRepo, workflow, branch string) *fakeRun {
	for _, run := range slices.Backward(r.runs) {
		if run.workflow == workflow && run.ref == branch && (run.status == success || run.status == failure) {
			return run
		}
	}
	return nil
}

func (m *model) settledRuns(r *fakeRepo) []*fakeRun {
	var out []*fakeRun
	for _, run := range r.runs {
		if ended(run.status) && m.runs[run].settled {
			out = append(out, run)
		}
	}
	return out
}

func (m *model) deleteRun(r *fakeRepo) {
	runs := m.settledRuns(r)
	if len(runs) == 0 {
		return
	}
	// The check of the verdicts at the end needs the newest result of each
	// branch that can be the default.
	run := pick(m.rng, runs)
	if m.verdict(r, run.workflow, "main") != run && m.verdict(r, run.workflow, "dev") != run {
		m.f.delete(r, run)
	}
}

func (m *model) rerun(r *fakeRepo) {
	runs := m.settledRuns(r)
	if len(runs) == 0 {
		return
	}
	if run := pick(m.rng, runs); run.status == success || run.status == failure {
		m.runs[run].before = run.status
		m.f.finish(run, pick(m.rng, openStates))
	}
}

func (m *model) update(ids []int64) {
	for _, id := range ids {
		var r *fakeRepo
		for _, other := range m.f.repos {
			if other.id == id {
				r = other
			}
		}
		var done []*fakeRun
		if r != nil {
			for _, run := range r.runs {
				if ended(run.status) {
					done = append(done, run)
				}
			}
		}
		before := m.lastOK(id)
		err := m.tracker.Update(context.Background(), id)
		if err != nil && m.calm {
			m.t.Fatalf("update: %v", err)
		}
		if m.lastOK(id) != before {
			m.settle(id, done)
		}
		m.checkNotTooMany()
	}
}

// settle marks the runs that the tracker saw as completed. A good read of an
// empty repository under an old name sees none.
func (m *model) settle(id int64, done []*fakeRun) {
	m.tracker.mu.Lock()
	defer m.tracker.mu.Unlock()
	state := m.tracker.repos[id]
	for _, run := range done {
		if _, open := state.open[run.id]; !open && run.id <= state.lastID {
			m.runs[run].settled = true
		}
	}
}

func (m *model) lastOK(id int64) int64 {
	m.tracker.mu.Lock()
	defer m.tracker.mu.Unlock()
	if state := m.tracker.repos[id]; state != nil && !state.lastOK.IsZero() {
		return state.lastOK.UnixNano()
	}
	return 0
}

func (m *model) fullPass() {
	var omit *fakeRepo
	// One list can miss a repository, but not two lists in a row.
	if !m.calm && len(m.f.repos) > 0 && m.rng.IntN(8) == 0 {
		if r := pick(m.rng, m.f.repos); r != m.omitted {
			omit = r
		}
	}
	repos, err := m.f.Repositories(context.Background())
	if err != nil {
		return
	}
	m.omitted = omit
	if omit != nil {
		for i := range repos {
			if repos[i].ID == omit.id {
				repos = append(repos[:i], repos[i+1:]...)
				break
			}
		}
	}
	m.generation++
	m.update(m.tracker.Sync(m.generation, repos))
}

func (m *model) fastPass() {
	m.f.jobs = nil
	for _, r := range m.f.repos {
		for _, run := range r.runs {
			if !ended(run.status) {
				m.f.jobs = append(m.f.jobs, forgejo.Job{RepoID: r.id})
			}
		}
	}
	m.update(m.tracker.Active(m.f.jobs))
}

type key struct {
	workflow string
	status   forgejo.RunStatus
}

// expected counts the runs of a repository that must be in the counters.
func (m *model) expected(r *fakeRepo) map[key]int {
	out := map[key]int{}
	for _, run := range m.history[r] {
		if entry := m.runs[run]; entry.must && entry.status != "" {
			out[key{run.workflow, entry.status}]++
		}
	}
	return out
}

// checkNotTooMany finds a run that counts two times as soon as it happens.
func (m *model) checkNotTooMany() {
	for _, r := range m.f.repos {
		want := m.expected(r)
		m.tracker.mu.Lock()
		if state := m.tracker.repos[r.id]; state != nil {
			for name, w := range state.workflows {
				for i, status := range doneStatuses {
					if got := int(w.completed[i]); got > want[key{name, status}] {
						m.tracker.mu.Unlock()
						m.t.Fatalf("repository %d, %s %s: %d counted, only %d completed",
							r.id, name, status, got, want[key{name, status}])
					}
				}
			}
		}
		m.tracker.mu.Unlock()
	}
}

func (m *model) run() {
	for range 100 {
		if m.fullPass(); m.options.pageLimit == 0 || m.allScanned() {
			break
		}
	}
	for range 60 {
		for range m.rng.IntN(5) {
			m.change(true)
		}
		if m.rng.IntN(3) == 0 {
			m.fullPass()
		} else {
			m.fastPass()
		}
	}

	// All runs complete and Forgejo is calm.
	m.calm = true
	for _, r := range m.f.repos {
		for _, run := range r.runs {
			if !ended(run.status) && run.created.After(epoch) {
				m.complete(run, pick(m.rng, doneStates))
			}
		}
	}
	m.fullPass()
	for _, r := range m.f.repos {
		for _, run := range r.runs {
			if !ended(run.status) {
				m.complete(run, pick(m.rng, doneStates))
			}
		}
	}
	for range 3 {
		m.fullPass()
	}
	m.check()
}

func (m *model) check() {
	t := m.t
	got := seriesValues(t, m.tracker)
	series := 0
	total, counted := 0, 0
	for _, r := range m.f.repos {
		want := m.expected(r)
		m.tracker.mu.Lock()
		state := m.tracker.repos[r.id]
		open := -1
		if state != nil {
			open = len(state.open)
		}
		m.tracker.mu.Unlock()
		if open != 0 {
			t.Fatalf("repository %d: %d open runs at the end", r.id, open)
		}
		for _, workflow := range modelWorkflows {
			for _, status := range doneStatuses {
				value, ok := got[completed(r.fullName(), workflow, status)]
				if ok {
					series++
				}
				total += want[key{workflow, status}]
				counted += int(value)
				if m.options.pageLimit == 0 && int(value) != want[key{workflow, status}] {
					t.Errorf("%s %s %s: %v counted, want %d",
						r.fullName(), workflow, status, value, want[key{workflow, status}])
				}
			}
			m.checkVerdict(r, workflow, got)
		}
	}
	// No series of a deleted repository or of an old name stays.
	all := 0
	for name := range got {
		if len(name) > len(runsCompleted) && name[:len(runsCompleted)] == runsCompleted {
			all++
		}
	}
	if all != series {
		t.Errorf("%d counters, but only %d belong to a repository", all, series)
	}
	skippedRuns := int(got[skippedTotal])
	switch {
	case m.options.pageLimit == 0 && skippedRuns != 0:
		t.Errorf("%d runs skipped, want 0", skippedRuns)
	case m.options.pageLimit > 0 && counted+skippedRuns != total:
		// Each run is in a counter or in the number of skipped runs.
		t.Errorf("%d counted + %d skipped, want %d", counted, skippedRuns, total)
	}
}

const runsCompleted = "forgejo_actions_runs_completed_total"

func (m *model) checkVerdict(r *fakeRepo, workflow string, got map[string]float64) {
	value, ok := got[green(r.fullName(), workflow)]
	want := m.verdict(r, workflow, r.branch)
	switch {
	case want == nil:
		if ok {
			m.t.Errorf("%s %s: a verdict, but no run has a result", r.fullName(), workflow)
		}
	// The tracker must know a run that was one of the newest 10, unless it was
	// skipped. It cannot know all older ones.
	case !ok:
		if want.index > r.lastIndex-baselineRuns && m.options.pageLimit == 0 {
			m.t.Errorf("%s %s: no verdict, want the result of run %d", r.fullName(), workflow, want.id)
		}
	case want.index > r.lastIndex-baselineRuns && m.options.pageLimit == 0:
		if (value == 1) != (want.status == success) {
			m.t.Errorf("%s %s: verdict %v, run %d is %s", r.fullName(), workflow, value, want.id, want.status)
		}
	}
}
