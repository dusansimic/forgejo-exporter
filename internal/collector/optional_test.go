package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// optionalForgejo adds the data of the optional collectors to the fake.
type optionalForgejo struct {
	*fakeForgejo

	quotaOff, mirrorsOff bool
	users                []forgejo.User
	orgs                 []string
	// used has the public repository size of each owner.
	used    map[string]int64
	mirrors map[string][]forgejo.PushMirror
	twoFA   int64
	// errs has the errors of requests, for example "quota alice" or "users".
	errs map[string]error
}

func newOptionalForgejo() *optionalForgejo {
	return &optionalForgejo{
		fakeForgejo: newFakeForgejo(), used: map[string]int64{},
		mirrors: map[string][]forgejo.PushMirror{}, errs: map[string]error{},
	}
}

// ask records a request and gives its error. The tests change the fields only
// between two passes.
func (f *optionalForgejo) ask(op, name string) error {
	if err := f.request(call{op: op, repo: name}); err != nil {
		return err
	}
	return f.errs[strings.TrimSpace(op+" "+name)]
}

func (f *optionalForgejo) Users(context.Context) ([]forgejo.User, error) {
	if err := f.ask("users", ""); err != nil {
		return nil, err
	}
	return slices.Clone(f.users), nil
}

func (f *optionalForgejo) Organizations(context.Context) ([]forgejo.Organization, error) {
	if err := f.ask("orgs", ""); err != nil {
		return nil, err
	}
	var orgs []forgejo.Organization
	for _, name := range f.orgs {
		orgs = append(orgs, forgejo.Organization{Name: name})
	}
	return orgs, nil
}

func (f *optionalForgejo) CountUsersWith2FA(context.Context) (int64, error) {
	if err := f.ask("2fa", ""); err != nil {
		return 0, err
	}
	return f.twoFA, nil
}

func (f *optionalForgejo) QuotaEnabled(context.Context) (bool, error) {
	if err := f.ask("rules", ""); err != nil {
		return false, err
	}
	return !f.quotaOff, nil
}

func (f *optionalForgejo) OwnerQuota(_ context.Context, name string) (forgejo.Quota, error) {
	var quota forgejo.Quota
	if err := f.ask("quota", name); err != nil {
		return quota, err
	}
	if f.quotaOff {
		return quota, errNotFound
	}
	quota.Used.Size.Repos.Public = f.used[name]
	return quota, nil
}

func (f *optionalForgejo) PushMirrors(_ context.Context, owner, repo string) ([]forgejo.PushMirror, error) {
	full := owner + "/" + repo
	if err := f.ask("mirrors", full); err != nil {
		return nil, err
	}
	if f.mirrorsOff {
		return nil, &forgejo.StatusError{StatusCode: http.StatusBadRequest, Path: "x"}
	}
	return f.mirrors[full], nil
}

func (f *optionalForgejo) addOwners(users []string, orgs ...string) {
	for _, name := range users {
		f.users = append(f.users, forgejo.User{Login: name, Active: true})
	}
	f.orgs = append(f.orgs, orgs...)
	for i, name := range append(users, orgs...) {
		f.used[name] = int64(i + 1)
	}
}

// logBuffer keeps the log lines of a level.
type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

func newLogger(level slog.Level) (*slog.Logger, *logBuffer) {
	b := &logBuffer{}
	return slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: level})), b
}

func storageSeries(owner string) string {
	return fmt.Sprintf(`forgejo_owner_storage_bytes{kind="repos_public",owner=%q}`, owner)
}

// owners gives the owners that have storage series.
func owners(t *testing.T, c prometheus.Collector) []string {
	t.Helper()
	var names []string
	for series := range seriesValues(t, c) {
		if rest, ok := strings.CutPrefix(series, `forgejo_owner_storage_bytes{kind="lfs",owner="`); ok {
			names = append(names, strings.TrimSuffix(rest, `"}`))
		}
	}
	slices.Sort(names)
	return names
}

func wantOwners(t *testing.T, c prometheus.Collector, want ...string) {
	t.Helper()
	if got := owners(t, c); !slices.Equal(got, want) {
		t.Errorf("owners %v, want %v", got, want)
	}
}

func TestStorageQuotaOff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newOptionalForgejo()
		f.addOwners([]string{"alice", "bob"}, "acme")
		logger, log := newLogger(slog.LevelInfo)
		c := NewStorage(NewShared(f, 4, time.Minute, RepositoryFilter{}), time.Minute, logger)
		status := NewStatus()
		pass := func() {
			runPass(t.Context(), logger, status, c)
			time.Sleep(time.Minute)
		}

		// Quota is on first, so that the pass can turn it off later.
		pass()
		wantOwners(t, c, "acme", "alice", "bob")

		f.quotaOff = true
		asked := f.count("quota")
		for range 5 {
			pass()
		}
		wantOwners(t, c)
		if got := f.count("rules"); got != 2 {
			t.Errorf("%d checks of the quota function, want 2", got)
		}
		if got := f.count("quota"); got != asked {
			t.Errorf("%d requests for owners while quota is off", got-asked)
		}
		if got := strings.Count(log.String(), "level="); got != 1 || !strings.Contains(log.String(), "quota is off") {
			t.Errorf("want one warning, got:\n%s", log)
		}
		if err := c.Pass(t.Context()); !errors.Is(err, ErrFeatureOff) {
			t.Errorf("Pass = %v", err)
		}

		time.Sleep(featureRetry)
		pass()
		if got := f.count("rules"); got != 3 {
			t.Errorf("%d checks after %v, want 3", got, featureRetry)
		}
		if got := strings.Count(log.String(), "level="); got != 1 {
			t.Errorf("a second warning:\n%s", log)
		}
		status.mu.Lock()
		success := status.results["storage"].success
		status.mu.Unlock()
		if success {
			t.Error("a collector with no data must not report success")
		}

		f.quotaOff = false
		time.Sleep(featureRetry)
		pass()
		wantOwners(t, c, "acme", "alice", "bob")
		if !strings.Contains(log.String(), "on again") {
			t.Errorf("log:\n%s", log)
		}
	})
}

func TestStorageOwnerGoneAndErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newOptionalForgejo()
		f.addOwners([]string{"alice", "bob", "carol"}, "acme")
		c := NewStorage(NewShared(f, 4, time.Minute, RepositoryFilter{}), time.Minute, slog.New(slog.DiscardHandler))
		pass := func() error {
			err := c.Pass(t.Context())
			time.Sleep(time.Minute)
			return err
		}
		if err := pass(); err != nil {
			t.Fatal(err)
		}

		// bob is deleted after the read of the list.
		f.errs["quota bob"] = errNotFound
		if err := pass(); err != nil {
			t.Errorf("a deleted owner is not an error: %v", err)
		}
		wantOwners(t, c, "acme", "alice", "carol")

		// alice fails. The other owners continue.
		down := errors.New("down")
		f.errs["quota alice"] = down
		f.used["carol"] = 100
		err := pass()
		if !errors.Is(err, down) || !strings.Contains(err.Error(), "1 of 4 owners failed") {
			t.Errorf("Pass = %v", err)
		}
		wantOwners(t, c, "acme", "alice", "carol")
		got := seriesValues(t, c)
		if got[storageSeries("alice")] != 1 || got[storageSeries("carol")] != 100 {
			t.Errorf("got %v", got)
		}

		// The old value of alice goes away 3 intervals after its read.
		if err := pass(); !errors.Is(err, down) {
			t.Errorf("Pass = %v", err)
		}
		wantOwners(t, c, "acme", "carol")

		// With no list of organizations, their old values stay, and the users
		// are read.
		delete(f.errs, "quota alice")
		f.errs["orgs"] = down
		f.used["alice"] = 50
		if err := pass(); !errors.Is(err, down) {
			t.Errorf("Pass = %v", err)
		}
		wantOwners(t, c, "acme", "alice", "carol")
		if got := seriesValues(t, c)[storageSeries("alice")]; got != 50 {
			t.Errorf("alice = %v", got)
		}

		// With no list of users, the organizations are read.
		delete(f.errs, "orgs")
		f.errs["users"] = down
		f.used["acme"] = 70
		if err := pass(); !errors.Is(err, down) {
			t.Errorf("Pass = %v", err)
		}
		if got := seriesValues(t, c)[storageSeries("acme")]; got != 70 {
			t.Errorf("acme = %v", got)
		}

		// A full list removes the owner that is not in it.
		delete(f.errs, "users")
		f.users = f.users[:2]
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		wantOwners(t, c, "acme", "alice")

		// Old data must not look new.
		f.errs["rules"] = down
		time.Sleep(time.Minute)
		if err := pass(); !errors.Is(err, down) {
			t.Errorf("Pass = %v", err)
		}
		time.Sleep(time.Minute)
		wantOwners(t, c)
	})
}

const (
	secretAddress = "https://user:hunter2@mirror.example/x.git"
	mirrorError   = "cannot push to " + secretAddress
)

func mirrorErrorSeries(repo, remote string) string {
	return fmt.Sprintf(`forgejo_push_mirror_last_error{remote_name=%q,repository=%q}`, remote, repo)
}

func TestPushMirrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newOptionalForgejo()
		for _, name := range []string{"good", "bad", "gone", "hidden", "none"} {
			f.addRepo(name)
		}
		// An archived and an empty repository can also have push mirrors.
		f.repos[0].archived, f.repos[1].empty = true, true
		updated := forgejo.Time{Time: time.Unix(1000, 0)}
		f.mirrors["o/good"] = []forgejo.PushMirror{{RemoteName: "m1", LastUpdate: updated}, {RemoteName: "new"}}
		f.mirrors["o/bad"] = []forgejo.PushMirror{{RemoteName: "m2", LastUpdate: updated, LastError: mirrorError}}
		f.mirrors["o/gone"] = []forgejo.PushMirror{{RemoteName: "m3"}}
		f.mirrors["o/hidden"] = []forgejo.PushMirror{{RemoteName: "m4"}}

		logger, log := newLogger(slog.LevelDebug)
		filter := RepositoryFilter{Exclude: regexp.MustCompile("^o/hidden$")}
		c := NewPushMirrors(NewShared(f, 4, time.Minute, filter), time.Minute, logger)
		status := NewStatus()
		pass := func() error {
			err := c.Pass(t.Context())
			status.Observe(c.Name(), 0, err)
			time.Sleep(time.Minute)
			return err
		}
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		got := seriesValues(t, c)
		for series, want := range map[string]float64{
			mirrorErrorSeries("o/good", "m1"):  0,
			mirrorErrorSeries("o/good", "new"): 0,
			mirrorErrorSeries("o/bad", "m2"):   1,
			mirrorErrorSeries("o/gone", "m3"):  0,
			`forgejo_push_mirror_last_update_timestamp_seconds{remote_name="m2",repository="o/bad"}`: 1000,
		} {
			if value, ok := got[series]; !ok || value != want {
				t.Errorf("%s = %v (%v), want %v", series, value, ok, want)
			}
		}
		// 4 errors, and no time for the mirrors that never pushed.
		if len(got) != 6 {
			t.Errorf("series %v", got)
		}
		if n := f.count("mirrors"); n != 4 {
			t.Errorf("%d requests, want one for each repository that the filter selects", n)
		}

		// A repository that is deleted after the read of the list is no error.
		// One that fails keeps its old values for 3 intervals.
		down := errors.New("down")
		f.errs["mirrors o/gone"], f.errs["mirrors o/bad"] = errNotFound, down
		err := pass()
		if !errors.Is(err, down) || !strings.Contains(err.Error(), "1 of 4 repositories failed") {
			t.Errorf("Pass = %v", err)
		}
		got = seriesValues(t, c)
		if _, ok := got[mirrorErrorSeries("o/gone", "m3")]; ok {
			t.Error("the deleted repository has a series")
		}
		if got[mirrorErrorSeries("o/bad", "m2")] != 1 {
			t.Errorf("got %v", got)
		}
		for range 2 {
			_ = pass()
		}
		if _, ok := seriesValues(t, c)[mirrorErrorSeries("o/bad", "m2")]; ok {
			t.Error("old data looks new")
		}
		if _, ok := seriesValues(t, c)[mirrorErrorSeries("o/good", "m1")]; !ok {
			t.Error("one failure removes the other repositories")
		}

		// The first request fails, and the others still go out.
		delete(f.errs, "mirrors o/bad")
		f.errs["mirrors o/good"] = down
		asked := f.count("mirrors")
		if err := pass(); !errors.Is(err, down) {
			t.Errorf("Pass = %v", err)
		}
		if n := f.count("mirrors") - asked; n != 4 {
			t.Errorf("%d requests, want 4", n)
		}
		delete(f.errs, "mirrors o/good")

		// A repository that left the list loses its series at once.
		f.deleteRepo(f.repos[1])
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		if _, ok := seriesValues(t, c)[mirrorErrorSeries("o/bad", "m2")]; ok {
			t.Error("the repository is not in the list")
		}

		var all strings.Builder
		for series := range seriesValues(t, c) {
			all.WriteString(series)
		}
		if text := all.String() + log.String(); strings.Contains(text, "hunter2") || strings.Contains(text, "mirror.example") {
			t.Errorf("the remote is visible: %s", text)
		}
	})
}

func TestPushMirrorsOff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newOptionalForgejo()
		for _, name := range []string{"a", "b", "c"} {
			f.addRepo(name)
			f.mirrors["o/"+name] = []forgejo.PushMirror{{RemoteName: "m"}}
		}
		logger, log := newLogger(slog.LevelInfo)
		c := NewPushMirrors(NewShared(f, 4, time.Minute, RepositoryFilter{}), time.Minute, logger)
		status := NewStatus()
		pass := func() {
			runPass(t.Context(), logger, status, c)
			time.Sleep(time.Minute)
		}
		pass()
		if n := testutil.CollectAndCount(c); n != 3 {
			t.Errorf("%d series", n)
		}

		f.mirrorsOff = true
		asked := f.count("mirrors")
		for range 5 {
			pass()
		}
		if n := f.count("mirrors") - asked; n != 1 {
			t.Errorf("%d requests while mirrors are off, want 1", n)
		}
		if n := testutil.CollectAndCount(c); n != 0 {
			t.Errorf("%d series", n)
		}
		if got := strings.Count(log.String(), "level="); got != 1 || !strings.Contains(log.String(), "mirrors are off") {
			t.Errorf("want one warning, got:\n%s", log)
		}

		time.Sleep(featureRetry)
		pass()
		if n := f.count("mirrors") - asked; n != 2 {
			t.Errorf("%d requests after %v, want 2", n, featureRetry)
		}

		f.mirrorsOff = false
		time.Sleep(featureRetry)
		pass()
		if n := testutil.CollectAndCount(c); n != 3 {
			t.Errorf("%d series after mirrors are on", n)
		}
	})
}

func TestUserStates(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	login := func(age time.Duration) forgejo.Time { return forgejo.Time{Time: now.Add(-age)} }
	got := countUsers([]forgejo.User{
		{Active: true, LastLogin: login(time.Hour)},
		{Active: true, LastLogin: login(30 * 24 * time.Hour)},
		{Active: true, LastLogin: login(30*24*time.Hour + time.Second)},
		// Never signed in.
		{Active: true},
		{LastLogin: login(time.Hour)},
		{Active: true, ProhibitLogin: true},
		// Prohibited is before inactive.
		{ProhibitLogin: true},
	}, now)
	if want := (userNumbers{active: 4, inactive: 1, prohibited: 2, recentLogin: 3}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestUsersErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newOptionalForgejo()
		f.addOwners([]string{"alice"})
		f.twoFA = 1
		c := NewUsers(NewShared(f, 4, time.Minute, RepositoryFilter{}), time.Minute)
		pass := func() error {
			err := c.Pass(t.Context())
			time.Sleep(time.Minute)
			return err
		}
		const twoFA, active = `forgejo_users_2fa_enabled{}`, `forgejo_user_accounts{state="active"}`
		if n := testutil.CollectAndCount(c); n != 0 {
			t.Errorf("%d series before the first pass", n)
		}
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		got := seriesValues(t, c)
		if got[twoFA] != 1 || got[active] != 1 || len(got) != 5 {
			t.Errorf("got %v", got)
		}

		// The list fails. The 2FA number is new.
		down := errors.New("down")
		f.errs["users"], f.twoFA = down, 2
		for range 2 {
			if err := pass(); !errors.Is(err, down) {
				t.Errorf("Pass = %v", err)
			}
		}
		got = seriesValues(t, c)
		if got[twoFA] != 2 || got[active] != 0 || len(got) != 1 {
			t.Errorf("after 3 intervals without the list: %v", got)
		}

		// The 2FA number fails. The list is new.
		delete(f.errs, "users")
		f.errs["2fa"] = down
		if err := pass(); !errors.Is(err, down) {
			t.Errorf("Pass = %v", err)
		}
		if got := seriesValues(t, c); got[twoFA] != 2 || got[active] != 1 {
			t.Errorf("got %v", got)
		}
		for range 2 {
			_ = pass()
		}
		if _, ok := seriesValues(t, c)[twoFA]; ok {
			t.Error("old data looks new")
		}

		// A version that cannot count them is no error.
		delete(f.errs, "2fa")
		if err := pass(); err != nil {
			t.Fatal(err)
		}
		f.errs["2fa"] = &forgejo.UnsupportedError{}
		if err := pass(); err != nil {
			t.Errorf("Pass = %v", err)
		}
		if _, ok := seriesValues(t, c)[twoFA]; ok {
			t.Error("the metric must be absent")
		}
	})
}

// storage and users read the user list one time for each interval.
func TestSharedUserList(t *testing.T) {
	t.Parallel()
	f := newOptionalForgejo()
	f.addOwners([]string{"alice"})
	shared := NewShared(f, 4, time.Minute, RepositoryFilter{})
	for _, c := range []Background{
		NewStorage(shared, time.Minute, slog.New(slog.DiscardHandler)),
		NewUsers(shared, time.Minute),
	} {
		if err := c.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count("users"); n != 1 {
		t.Errorf("%d reads of the users", n)
	}
}
