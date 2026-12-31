package collector

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

type rawRuns struct {
	TotalCount int               `json:"total_count"`
	Runs       []json.RawMessage `json:"workflow_runs"`
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}

// recordedForgejo answers with the recorded replies of a version. The runs and
// the push mirrors are those of root1/demo, and the other repositories have
// none. The storage is that of root1 and acme, and the other owners are gone.
func recordedForgejo(t *testing.T, version string) *forgejo.Client {
	t.Helper()
	read := func(name string) []byte {
		content, err := os.ReadFile(filepath.Join("..", "forgejo", "testdata", version, name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return content
	}
	parse := func(name string) rawRuns {
		var runs rawRuns
		if err := json.Unmarshal(read(name), &runs); err != nil {
			t.Fatal(err)
		}
		return runs
	}
	all, open := parse("runs"), parse("runs_open")
	page := func(w http.ResponseWriter, r *http.Request, runs rawRuns) {
		number, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		from := min((number-1)*limit, len(runs.Runs))
		writeJSON(t, w, rawRuns{TotalCount: runs.TotalCount, Runs: runs.Runs[from:min(from+limit, len(runs.Runs))]})
	}
	reply := func(name string) http.HandlerFunc {
		content := read(name)
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) }
	}

	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/settings/api", reply("settings_api"))
	mux.Handle("GET /api/v1/repos/search", reply("repos_search"))
	mux.Handle("GET /api/v1/admin/actions/runners/jobs", reply("jobs"))
	mux.Handle("GET /api/v1/version", reply("version"))
	mux.Handle("GET /api/v1/admin/orgs", reply("orgs"))
	mux.Handle("GET /api/v1/admin/users/root1/quota", reply("quota_user"))
	mux.Handle("GET /api/v1/admin/users/acme/quota", reply("quota_org"))
	// Only the status of this reply matters, so it has no recording.
	mux.HandleFunc("GET /api/v1/admin/quota/rules", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, []any{})
	})
	mux.HandleFunc("GET /api/v1/admin/users", func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.Query().Has("is_2fa_enabled") {
			reply("users")(w, r)
			return
		}
		// Version 15 has no recording, because the client must not ask.
		if version == "v15" {
			t.Error("version 15 gets a request with the 2FA filter")
		}
		var users []any
		if err := json.Unmarshal(read("users_2fa"), &users); err != nil {
			t.Error(err)
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(len(users)))
		writeJSON(t, w, users)
	})
	mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/push_mirrors", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("owner")+"/"+r.PathValue("repo") != "root1/demo" {
			writeJSON(t, w, []any{})
			return
		}
		reply("push_mirrors")(w, r)
	})
	mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.PathValue("owner")+"/"+r.PathValue("repo") != "root1/demo":
			writeJSON(t, w, rawRuns{})
		case r.URL.Query().Has("status"):
			page(w, r, open)
		default:
			page(w, r, all)
		}
	})
	mux.HandleFunc("GET /api/v1/repos/root1/demo/actions/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		i := slices.IndexFunc(all.Runs, func(raw json.RawMessage) bool {
			var run forgejo.Run
			return json.Unmarshal(raw, &run) == nil && strconv.FormatInt(run.ID, 10) == r.PathValue("id")
		})
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(all.Runs[i])
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := forgejo.NewClient(forgejo.Options{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type both []prometheus.Collector

func (b both) Describe(ch chan<- *prometheus.Desc) {
	for _, c := range b {
		c.Describe(ch)
	}
}

func (b both) Collect(ch chan<- prometheus.Metric) {
	for _, c := range b {
		c.Collect(ch)
	}
}

// Both versions give the same data, with different forms of times that are not
// set.
func TestBackgroundGolden(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"v15", "v17"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			shared := NewShared(recordedForgejo(t, version), 4, time.Minute, RepositoryFilter{})
			repos := NewRepositories(shared, time.Minute)
			actions := NewActions(shared, time.Minute, time.Minute, slog.New(slog.DiscardHandler))
			// Before the time of the recorded runs, so that they count.
			actions.tracker.start = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			for _, c := range []Background{repos, actions, actions} {
				if err := c.Pass(t.Context()); err != nil {
					t.Fatal(err)
				}
			}

			golden, err := os.Open(filepath.Join("testdata", "background.prom"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = golden.Close() }()
			collectors := both{repos, actions}
			if err := testutil.CollectAndCompare(collectors, golden); err != nil {
				t.Error(err)
			}
			problems, err := testutil.CollectAndLint(collectors)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range problems {
				t.Errorf("%s: %s", p.Metric, p.Text)
			}
		})
	}
}

// The metrics of the optional collectors. Only version 17 has the 2FA metric.
func TestOptionalGolden(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"v15", "v17"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			shared := NewShared(recordedForgejo(t, version), 4, time.Minute, RepositoryFilter{})
			logger := slog.New(slog.DiscardHandler)
			collectors := both{
				NewStorage(shared, time.Minute, logger),
				NewPushMirrors(shared, time.Minute, logger),
				NewUsers(shared, time.Minute),
			}
			for _, c := range collectors {
				background, ok := c.(Background)
				if !ok {
					t.Fatal("not a background collector")
				}
				if err := background.Pass(t.Context()); err != nil {
					t.Fatal(err)
				}
			}

			golden, err := os.Open(filepath.Join("testdata", version, "optional.prom"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = golden.Close() }()
			if err := testutil.CollectAndCompare(collectors, golden); err != nil {
				t.Error(err)
			}
			problems, err := testutil.CollectAndLint(collectors)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range problems {
				t.Errorf("%s: %s", p.Metric, p.Text)
			}
		})
	}
}

// A run that no runner took has no start. Version 15 sends the start of 1970,
// and version 17 sends null.
func TestTrackerUnsetTimes(t *testing.T) {
	t.Parallel()

	for version, unset := range map[string]string{"v15": `"1970-01-01T01:00:00+01:00"`, "v17": `null`} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"index_in_repo":1,` +
					`"repository":{"id":7},"workflow_id":"a.yml","status":"cancelled","prettyref":"main",` +
					`"created":"2026-07-01T00:00:00Z","started":` + unset + `,"stopped":` + unset + `}]}`))
			}))
			t.Cleanup(server.Close)
			client, err := forgejo.NewClient(forgejo.Options{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			tracker := NewRunTracker(client, RepositoryFilter{}, epoch, time.Hour)
			tracker.Sync(1, []forgejo.Repository{{
				ID: 7, FullName: "o/r", Name: "r", HasActions: true,
				DefaultBranch: "main", Owner: forgejo.Owner{Login: "o"},
			}})
			if err := tracker.Update(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			got := seriesValues(t, tracker)
			if got[completed("o/r", "a.yml", cancelled)] != 1 ||
				got[`forgejo_actions_run_queue_seconds_count{repository="o/r"}`] != 0 ||
				got[`forgejo_actions_run_duration_seconds_count{repository="o/r",workflow="a.yml"}`] != 0 {
				t.Errorf("got %v", got)
			}
		})
	}
}
