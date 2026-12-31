package collector

// This file counts the Actions runs. Forgejo gives a list of runs, but a
// Prometheus counter needs each completed run exactly one time. For each
// repository ID the tracker keeps:
//
//   - lastID: all runs up to this ID were seen. It is 0 until the first read
//     that finds a run.
//   - open: seen runs that were not complete. All have an ID up to lastID.
//
// A run is counted when it is seen complete for the first time: as a new run
// (ID above lastID) or as an open run. A re-run keeps its ID, so it does not
// count again.
//
// A run cannot get visible with an ID below lastID after lastID is set. Forgejo
// locks the run index row of the repository until the transaction commits, so
// the runs of one repository get visible in the order of their IDs.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	// baselineRuns is the number of runs that give the first state.
	baselineRuns = 10
	runPageSize  = 50
	// maxRunPages limits the work of one repository in one pass.
	maxRunPages = 20
	// readAttempts is how often a list is read again after a deletion.
	readAttempts = 3
	// activeWindow is how long a repository with a run stays active.
	activeWindow = 24 * time.Hour
	// lostAfter is the number of repository lists without a repository after
	// which it is gone. One list can miss it because the pages move.
	lostAfter = 2
)

var (
	// errStaleName means that the name now is a different repository.
	errStaleName = errors.New("the name belongs to a different repository")
	errMoving    = errors.New("the list of runs changes too fast")

	doneStatuses = [...]forgejo.RunStatus{
		forgejo.StatusSuccess, forgejo.StatusFailure, forgejo.StatusCancelled, forgejo.StatusSkipped,
	}
	openStatuses = []forgejo.RunStatus{forgejo.StatusWaiting, forgejo.StatusRunning, forgejo.StatusBlocked}

	durationBuckets = [...]float64{10, 30, 60, 120, 300, 600, 1800, 3600}
	queueBuckets    = [...]float64{1, 5, 15, 30, 60, 300, 900, 3600}
)

// RunSource reads the runs of a repository. forgejo.Client is a RunSource.
type RunSource interface {
	Runs(ctx context.Context, owner, repo string, page, limit int, statuses ...forgejo.RunStatus) (forgejo.RunPage, error)
	Run(ctx context.Context, owner, repo string, id int64) (forgejo.Run, error)
}

// histogram counts observations in the buckets of one of the arrays above.
type histogram struct {
	buckets [len(durationBuckets)]uint64
	count   uint64
	sum     float64
}

func (h *histogram) observe(bounds [len(durationBuckets)]float64, d time.Duration) {
	seconds := max(0, d.Seconds())
	if i, _ := slices.BinarySearch(bounds[:], seconds); i < len(bounds) {
		h.buckets[i]++
	}
	h.count++
	h.sum += seconds
}

// verdict is the newest run of a workflow on the default branch that ended with
// success or failure.
type verdict struct {
	id      int64
	success bool
	stopped time.Time
}

type workflow struct {
	// completed has one counter for each of doneStatuses.
	completed [len(doneStatuses)]uint64
	duration  histogram
	last      *verdict
}

type trackedRepo struct {
	// busy stops two updates of one repository at the same time. The fields
	// below are guarded by RunTracker.mu.
	busy sync.Mutex

	id            int64
	owner, name   string
	fullName      string
	defaultBranch string

	// eligible is false for a repository that has no Actions, is archived or
	// empty, or does not match the filter. Its state stays.
	eligible bool
	// missing counts the lists without the repository.
	missing int
	// shadowed means that a different repository has the name now.
	shadowed bool
	// gone means that the last request for the runs gave 404.
	gone bool

	lastID    int64
	lastIndex int64
	// open holds for each open run the list generation at its first 404, or 0.
	open      map[int64]uint64
	workflows map[string]*workflow
	queue     histogram
	newestRun time.Time
	lastOK    time.Time
	// staleVerdicts means that the verdicts must be read again.
	staleVerdicts bool
}

func (r *trackedRepo) visible() bool { return r.eligible && !r.shadowed && !r.gone }

// RunTracker counts the runs of all repositories. It is safe for concurrent use.
type RunTracker struct {
	source RunSource
	filter RepositoryFilter
	// start is the start of the exporter. Runs before it are old.
	start time.Time
	// staleAfter hides the verdicts of a repository that was not read.
	staleAfter time.Duration
	// Tests make this smaller.
	maxPages int

	mu         sync.Mutex
	generation uint64
	repos      map[int64]*trackedRepo
	skipped    int64
}

// NewRunTracker makes a tracker. Runs that were created before start are old.
func NewRunTracker(source RunSource, filter RepositoryFilter, start time.Time, staleAfter time.Duration) *RunTracker {
	return &RunTracker{
		source:     source,
		filter:     filter,
		start:      start,
		staleAfter: staleAfter,
		maxPages:   maxRunPages,
		repos:      map[int64]*trackedRepo{},
	}
}

// Sync takes a new list of repositories. generation is different for each read
// of the list. It returns the IDs of the repositories to read.
func (t *RunTracker) Sync(generation uint64, repos []forgejo.Repository) []int64 {
	t.mu.Lock()
	defer t.mu.Unlock()

	if generation != t.generation {
		t.generation = generation
		t.apply(repos)
	}
	var ids []int64
	for id, r := range t.repos {
		if r.missing == 0 && r.eligible && !r.shadowed {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (t *RunTracker) apply(repos []forgejo.Repository) {
	listed := map[int64]bool{}
	for _, repo := range repos {
		listed[repo.ID] = true
		eligible := repo.HasActions && !repo.Archived && !repo.Empty && t.filter.Match(repo.FullName)
		r := t.repos[repo.ID]
		if r == nil {
			if !eligible {
				continue
			}
			r = &trackedRepo{
				id: repo.ID, defaultBranch: repo.DefaultBranch,
				open: map[int64]uint64{}, workflows: map[string]*workflow{},
			}
			t.repos[repo.ID] = r
		}
		r.owner, r.name, r.fullName = repo.Owner.Login, repo.Name, repo.FullName
		r.eligible, r.missing = eligible, 0
		if r.defaultBranch != repo.DefaultBranch {
			r.defaultBranch = repo.DefaultBranch
			// The verdicts are about the old branch.
			for _, w := range r.workflows {
				w.last = nil
			}
			r.staleVerdicts = r.lastID > 0
		}
	}
	for id, r := range t.repos {
		if listed[id] {
			continue
		}
		if r.missing++; r.missing >= lostAfter {
			delete(t.repos, id)
		}
	}
	t.claimNames()
}

// claimNames makes sure that no two repositories export the same name. A name
// belongs first to a repository of the newest list.
func (t *RunTracker) claimNames() {
	ordered := slices.SortedFunc(maps.Values(t.repos), func(a, b *trackedRepo) int {
		if a.missing != b.missing {
			return a.missing - b.missing
		}
		return int(b.id - a.id)
	})
	taken := map[string]bool{}
	for _, r := range ordered {
		r.shadowed = taken[r.fullName]
		taken[r.fullName] = true
	}
}

// Active returns the IDs of the repositories that have a job in the queue or
// had a run in the last 24 hours.
func (t *RunTracker) Active(jobs []forgejo.Job) []int64 {
	queued := map[int64]bool{}
	for _, job := range jobs {
		queued[job.RepoID] = true
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	var ids []int64
	for id, r := range t.repos {
		if r.visible() && (queued[id] || time.Since(r.newestRun) < activeWindow) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// target is a copy of the state of a repository, to use it without the lock.
type target struct {
	repo          *trackedRepo
	id            int64
	owner, name   string
	lastID        int64
	lastIndex     int64
	open          []int64
	failed        map[string]int64
	staleVerdicts bool
}

func (t *RunTracker) target(r *trackedRepo) target {
	t.mu.Lock()
	defer t.mu.Unlock()
	failed := map[string]int64{}
	for name, w := range r.workflows {
		if w.last != nil && !w.last.success {
			failed[name] = w.last.id
		}
	}
	return target{
		repo: r, id: r.id, owner: r.owner, name: r.name,
		lastID: r.lastID, lastIndex: r.lastIndex,
		open: slices.Sorted(maps.Keys(r.open)), failed: failed, staleVerdicts: r.staleVerdicts,
	}
}

// Update reads the runs of one repository. An error leaves the state so that the
// next update counts each run one time.
func (t *RunTracker) Update(ctx context.Context, id int64) error {
	t.mu.Lock()
	r := t.repos[id]
	t.mu.Unlock()
	if r == nil {
		return nil
	}
	r.busy.Lock()
	defer r.busy.Unlock()

	tg := t.target(r)
	var err error
	if tg.lastID > 0 {
		err = t.follow(ctx, tg)
	} else {
		err = t.firstScan(ctx, tg)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case err == nil:
		r.gone, r.lastOK = false, time.Now()
	case errors.Is(err, errStaleName):
		// The next repository list has the new name.
		return nil
	case forgejo.IsNotFound(err):
		// The repository is deleted, or its Actions are off. The state stays
		// until the list confirms it, so that no run counts again.
		r.gone = true
		return nil
	default:
		return fmt.Errorf("%s/%s: %w", tg.owner, tg.name, err)
	}
	return nil
}

func isDone(run forgejo.Run) bool { return slices.Contains(doneStatuses[:], run.Status) }

// old reports whether a run was created before the exporter started.
func (t *RunTracker) old(run forgejo.Run) bool { return !run.Created.After(t.start) }

// firstScan reads a repository that has no known run. It does not count old
// runs, but it keeps the open ones.
func (t *RunTracker) firstScan(ctx context.Context, tg target) error {
	// One small request for a repository without runs. It does not prove that
	// the name is right: a new repository can have an old name. So the state
	// stays empty, and the next read starts here again.
	probe, err := t.readPage(ctx, tg, 1, 1)
	if err != nil || len(probe.Runs) == 0 {
		return err
	}
	// The open runs come first. A run that completes between the two reads is
	// then in both, and it counts.
	open, err := t.readRuns(ctx, tg, runQuery{limit: runPageSize, statuses: openStatuses})
	if err != nil {
		return err
	}
	// The newest runs give lastID and the verdicts.
	newest, err := t.readRuns(ctx, tg, runQuery{
		limit: baselineRuns, minimum: baselineRuns,
		stop: func(forgejo.Run) bool { return true },
	})
	if err != nil {
		return err
	}
	// All of them are new: there can be more runs since the start.
	truncated := false
	if len(newest.runs) > 0 && !slices.ContainsFunc(slices.Collect(maps.Values(newest.runs)), t.old) &&
		int64(len(newest.runs)) < newest.total {
		more, err := t.readRuns(ctx, tg, runQuery{limit: runPageSize, stop: t.old})
		if err != nil {
			return err
		}
		maps.Copy(newest.runs, more.runs)
		truncated = !more.complete
	}

	all := maps.Clone(open.runs)
	maps.Copy(all, newest.runs)
	var skipped int64
	switch {
	case truncated:
		skipped = unread(all, 0, 0)
	case !open.complete:
		// The open runs that the limit left out, without those that the other
		// read has.
		skipped = open.total - int64(len(open.runs))
		for id, run := range newest.runs {
			if _, ok := open.runs[id]; !ok && (!isDone(run) || !t.old(run)) {
				skipped--
			}
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	r := tg.repo
	r.staleVerdicts = false
	for id, run := range newest.runs {
		if id > r.lastID {
			r.lastID, r.lastIndex = id, run.Index
		}
	}
	t.skipped += max(0, skipped)
	for _, id := range slices.Sorted(maps.Keys(all)) {
		run := all[id]
		_, wasOpen := open.runs[id]
		t.see(r, run, wasOpen || !t.old(run))
	}
	return nil
}

// follow reads the new runs and the open runs of a known repository.
func (t *RunTracker) follow(ctx context.Context, tg target) error {
	probe, err := t.readPage(ctx, tg, 1, 1)
	if err != nil {
		return err
	}
	// With a run of this repository, the name is proven. Then a 404 for one run
	// means that the run is deleted.
	proven := len(probe.Runs) > 0

	var failures []error
	// seen are the runs that this update already has.
	seen := map[int64]bool{}
	if proven && probe.Runs[0].ID > tg.lastID {
		if err := t.readNew(ctx, tg, seen); err != nil {
			if errors.Is(err, errStaleName) || forgejo.IsNotFound(err) {
				return err
			}
			failures = append(failures, err)
		}
	}
	for _, id := range tg.open {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		seen[id] = true
		if err := t.checkOpen(ctx, tg, id, proven); err != nil {
			failures = append(failures, err)
		}
	}
	stale := tg.staleVerdicts
	// A re-run of a failed run can turn the branch green. It is not a new run
	// and not an open run, so read it again.
	for _, name := range slices.Sorted(maps.Keys(tg.failed)) {
		if id := tg.failed[name]; !seen[id] {
			deleted, err := t.checkFailed(ctx, tg, name, id, proven)
			if err != nil {
				failures = append(failures, err)
			}
			stale = stale || deleted
		}
	}
	if stale {
		if err := t.readVerdicts(ctx, tg); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// readNew reads the runs after lastID. It changes the state only if it can read
// all pages.
func (t *RunTracker) readNew(ctx context.Context, tg target, seen map[int64]bool) error {
	list, err := t.readRuns(ctx, tg, runQuery{
		limit: runPageSize,
		stop:  func(run forgejo.Run) bool { return run.ID <= tg.lastID },
	})
	if err != nil {
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	r := tg.repo
	if !list.complete {
		t.skipped += unread(list.runs, tg.lastID, tg.lastIndex)
	}
	for _, id := range slices.Sorted(maps.Keys(list.runs)) {
		if id <= tg.lastID {
			continue
		}
		seen[id] = true
		run := list.runs[id]
		r.lastID, r.lastIndex = id, run.Index
		t.see(r, run, true)
	}
	return nil
}

// checkOpen reads one open run.
func (t *RunTracker) checkOpen(ctx context.Context, tg target, id int64, proven bool) error {
	run, err := t.source.Run(ctx, tg.owner, tg.name, id)

	t.mu.Lock()
	defer t.mu.Unlock()
	r := tg.repo
	switch {
	case forgejo.IsNotFound(err):
		// An old name can give 404 for a run that exists. Without proof, wait
		// for a newer repository list.
		first := r.open[id]
		switch {
		case proven || (first != 0 && t.generation > first):
			delete(r.open, id)
		case first == 0:
			r.open[id] = t.generation
		}
		return nil
	case err != nil:
		return err
	}
	t.see(r, run, true)
	return nil
}

// checkFailed reads the run of a failure verdict again. It reports whether the
// run is deleted.
func (t *RunTracker) checkFailed(ctx context.Context, tg target, name string, id int64, proven bool) (bool, error) {
	run, err := t.source.Run(ctx, tg.owner, tg.name, id)

	t.mu.Lock()
	defer t.mu.Unlock()
	r := tg.repo
	switch {
	case forgejo.IsNotFound(err):
		if w := r.workflows[name]; proven && w.last != nil && w.last.id == id {
			w.last = nil
			r.staleVerdicts = true
			return true, nil
		}
		return false, nil
	case err != nil:
		return false, err
	}
	r.judge(run)
	return false, nil
}

// readVerdicts takes the verdicts from the newest runs. It counts nothing.
func (t *RunTracker) readVerdicts(ctx context.Context, tg target) error {
	list, err := t.readRuns(ctx, tg, runQuery{
		limit: baselineRuns, minimum: baselineRuns,
		stop: func(forgejo.Run) bool { return true },
	})
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, run := range list.runs {
		tg.repo.workflow(run.WorkflowID)
		tg.repo.judge(run)
	}
	tg.repo.staleVerdicts = false
	return nil
}

func (r *trackedRepo) workflow(name string) *workflow {
	w := r.workflows[name]
	if w == nil {
		w = &workflow{}
		r.workflows[name] = w
	}
	return w
}

// see records a run that is new or open. count says that a completed run goes
// into the counters. The caller holds the lock.
func (t *RunTracker) see(r *trackedRepo, run forgejo.Run, count bool) {
	// The counters of a workflow start at 0 before its first run is complete.
	w := r.workflow(run.WorkflowID)
	if run.Created.After(r.newestRun) {
		r.newestRun = run.Created.Time
	}
	status := slices.Index(doneStatuses[:], run.Status)
	if status < 0 {
		// A good read also ends the wait after a 404.
		if run.ID <= r.lastID {
			r.open[run.ID] = 0
		}
		return
	}
	delete(r.open, run.ID)
	r.judge(run)
	if !count {
		return
	}
	w.completed[status]++
	// A run that was cancelled before a runner took it has no start.
	if run.Started.IsZero() {
		return
	}
	if !run.Created.IsZero() {
		r.queue.observe(queueBuckets, run.Started.Sub(run.Created.Time))
	}
	if !run.Stopped.IsZero() {
		w.duration.observe(durationBuckets, run.Stopped.Sub(run.Started.Time))
	}
}

// judge takes the run as the verdict if it is a newer result of the default
// branch. A cancelled or skipped run says nothing about the branch, so it does
// not change the verdict. The caller holds the lock.
func (r *trackedRepo) judge(run forgejo.Run) {
	success := run.Status == forgejo.StatusSuccess
	if run.PrettyRef != r.defaultBranch || (!success && run.Status != forgejo.StatusFailure) {
		return
	}
	w := r.workflow(run.WorkflowID)
	if w.last == nil || run.ID >= w.last.id {
		w.last = &verdict{id: run.ID, success: success, stopped: run.Stopped.Time}
	}
}

// unread gives the number of runs after lastID that are not in runs. The index
// has no gaps, so it tells how many there are. They can be older than all runs
// that were read, or between them if the list was read again.
func unread(runs map[int64]forgejo.Run, lastID, lastIndex int64) int64 {
	var newest, read int64
	for id, run := range runs {
		if id > lastID {
			newest = max(newest, run.Index)
			read++
		}
	}
	return max(0, newest-lastIndex-read)
}

// runQuery says which part of the list of runs to read.
type runQuery struct {
	limit    int
	statuses []forgejo.RunStatus
	// stop says that a run is old enough. Nil reads to the end.
	stop func(forgejo.Run) bool
	// minimum is the number of runs to read before stop has an effect.
	minimum int
}

type runList struct {
	runs map[int64]forgejo.Run
	// total is the number of runs in the list of Forgejo.
	total int64
	// complete is false if the page limit ended the read.
	complete bool
}

// readPage reads one page and checks that the runs are of this repository.
func (t *RunTracker) readPage(
	ctx context.Context, tg target, page, limit int, statuses ...forgejo.RunStatus,
) (forgejo.RunPage, error) {
	p, err := t.source.Runs(ctx, tg.owner, tg.name, page, limit, statuses...)
	if err != nil {
		return p, err
	}
	for _, run := range p.Runs {
		// Forgejo redirects an old name, but a new repository can have it.
		if run.Repository.ID != 0 && run.Repository.ID != tg.id {
			return p, errStaleName
		}
	}
	return p, nil
}

// readRuns reads pages, the newest runs first. A new run moves the others to the
// next page, which gives only duplicates. A run that leaves the list moves them
// back, and a run can be missed. Then the total goes down, and the read starts
// again.
func (t *RunTracker) readRuns(ctx context.Context, tg target, q runQuery) (runList, error) {
	list := runList{runs: map[int64]forgejo.Run{}}
attempts:
	for range readAttempts {
		list.total, list.complete = 0, false
		read := map[int64]bool{}
		for page := 1; page <= t.maxPages; page++ {
			p, err := t.readPage(ctx, tg, page, q.limit, q.statuses...)
			if err != nil {
				return list, err
			}
			if p.TotalCount < list.total {
				continue attempts
			}
			list.total = p.TotalCount
			stopped := false
			for _, run := range p.Runs {
				list.runs[run.ID] = run
				read[run.ID] = true
				stopped = stopped || (q.stop != nil && q.stop(run))
			}
			if len(p.Runs) == 0 || int64(len(read)) >= p.TotalCount || (stopped && len(read) >= q.minimum) {
				list.complete = true
				return list, nil
			}
			// The limit can end the read after an old run.
			list.complete = list.complete || stopped
		}
		return list, nil
	}
	return list, errMoving
}
