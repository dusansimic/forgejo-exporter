package forgejo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// pager is a fake Forgejo for lists of users with the IDs in ids.
type pager struct {
	mu sync.Mutex
	// limit is max_response_items. 0 means that /settings/api fails.
	limit int
	// cap is the largest page that the server gives.
	cap int
	ids func(request int) []int
	// noTotal removes X-Total-Count.
	noTotal bool
	// queries has the query of each list request.
	queries []string
}

func (p *pager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if r.URL.Path == "/api/v1/settings/api" {
		if p.limit == 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, `{"max_response_items":%d}`, p.limit)
		return
	}
	p.queries = append(p.queries, r.URL.RawQuery)
	ids := p.ids(len(p.queries))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	limit = min(limit, p.cap)
	start := min((page-1)*limit, len(ids))
	items := []map[string]int{}
	for _, id := range ids[start:min(start+limit, len(ids))] {
		items = append(items, map[string]int{"id": id})
	}
	if !p.noTotal {
		w.Header().Set("X-Total-Count", strconv.Itoa(len(ids)))
	}
	_ = json.NewEncoder(w).Encode(items)
}

func (p *pager) requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queries)
}

// numbers gives 1 to n.
func numbers(n int) []int {
	ids := make([]int, n)
	for i := range ids {
		ids[i] = i + 1
	}
	return ids
}

func fixed(ids []int) func(int) []int { return func(int) []int { return ids } }

func userIDs(users []User) []int {
	ids := []int{}
	for _, u := range users {
		ids = append(ids, int(u.ID))
	}
	return ids
}

func TestPaging(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		pager        *pager
		want         []int
		wantRequests int
	}{
		{name: "empty", pager: &pager{limit: 50, cap: 50, ids: fixed(nil)}, want: []int{}, wantRequests: 1},
		{name: "one page", pager: &pager{limit: 50, cap: 50, ids: fixed(numbers(3))}, want: numbers(3), wantRequests: 1},
		{name: "exactly two pages", pager: &pager{limit: 50, cap: 50, ids: fixed(numbers(100))}, want: numbers(100), wantRequests: 2},
		{name: "never more than 50", pager: &pager{limit: 500, cap: 500, ids: fixed(numbers(120))}, want: numbers(120), wantRequests: 3},
		{name: "max_response_items 2", pager: &pager{limit: 2, cap: 2, ids: fixed(numbers(5))}, want: numbers(5), wantRequests: 3},
		{name: "no settings", pager: &pager{cap: 50, ids: fixed(numbers(60))}, want: numbers(60), wantRequests: 2},
		{name: "server caps lower", pager: &pager{limit: 50, cap: 2, ids: fixed(numbers(5))}, want: numbers(5), wantRequests: 3},
		{name: "no settings and a low cap", pager: &pager{cap: 2, ids: fixed(numbers(5))}, want: numbers(5), wantRequests: 3},
		{name: "no total", pager: &pager{limit: 2, cap: 2, ids: fixed(numbers(4)), noTotal: true}, want: numbers(4), wantRequests: 3},
		{
			// A new item at the front moves item 2 to the second page. The second
			// pass finds it and the new one.
			name: "list moves",
			pager: &pager{limit: 2, cap: 2, ids: func(request int) []int {
				if request == 1 {
					return []int{1, 2, 3}
				}
				return []int{9, 1, 2, 3}
			}},
			want:         []int{1, 2, 3, 9},
			wantRequests: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newTestClient(t, "", tt.pager.ServeHTTP)

			users, err := c.Users(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if got := userIDs(users); !slices.Equal(got, tt.want) {
				t.Errorf("IDs %v, want %v", got, tt.want)
			}
			if got := tt.pager.requests(); got != tt.wantRequests {
				t.Errorf("%d requests %v, want %d", got, tt.pager.queries, tt.wantRequests)
			}
		})
	}
}

// A server that ignores "page" gives the same page again and again.
func TestPagingStops(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	requests := 0
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/settings/api" {
			_, _ = io.WriteString(w, `{"max_response_items":2}`)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		requests++
		w.Header().Set("X-Total-Count", "1000")
		_, _ = io.WriteString(w, `[{"id":1},{"id":2}]`)
	})

	users, err := c.Users(t.Context())
	// Two pages for each of the two passes.
	if err != nil || len(users) != 2 || requests != 4 {
		t.Errorf("%d users after %d requests: %v", len(users), requests, err)
	}
}

// A list that always has new items must end with an error.
func TestPagingLimit(t *testing.T) {
	t.Parallel()

	p := &pager{limit: 2, cap: 2, noTotal: true, ids: func(request int) []int {
		return numbers(2 * request)
	}}
	c := newTestClient(t, "", p.ServeHTTP)
	c.maxPages = 5
	_, err := c.Users(t.Context())
	if err == nil || !strings.Contains(err.Error(), "more than 5 pages") || p.requests() != 5 {
		t.Errorf("Users = %v after %d requests", err, p.requests())
	}
}

func TestPageError(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("X-Total-Count", "100")
		_, _ = io.WriteString(w, `[{"id":1}]`)
	})
	// A part of a list is not a result.
	if users, err := c.Users(t.Context()); !IsForbidden(err) || users != nil {
		t.Errorf("Users = %v, %v", users, err)
	}

	c = newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{`)
	})
	if _, err := c.Users(t.Context()); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("Users = %v", err)
	}
}

func TestPageSize(t *testing.T) {
	t.Parallel()

	for setting, want := range map[int]int{2: 2, 50: 50, 100: 50} {
		p := &pager{limit: setting, cap: 50, ids: fixed(nil)}
		c := newTestClient(t, "", p.ServeHTTP)
		if got := c.PageSize(t.Context()); got != want {
			t.Errorf("max_response_items %d: page size %d, want %d", setting, got, want)
		}
	}

	// A failure is not stored. A good value is.
	var mu sync.Mutex
	replies := []string{"", `{"max_response_items":0}`, `{"max_response_items":7}`, `{"max_response_items":9}`}
	c := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = io.WriteString(w, replies[0])
		replies = replies[1:]
	})
	for i, want := range []int{50, 50, 7, 7} {
		if got := c.PageSize(t.Context()); got != want {
			t.Errorf("call %d: page size %d, want %d", i, got, want)
		}
	}
}

// Without "page", Forgejo ignores "limit" and sends all rows.
func TestEveryListRequestHasPage(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	seen := map[string]string{}
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/settings/api":
			_, _ = io.WriteString(w, `{"max_response_items":50}`)
			return
		case "/api/v1/version":
			_, _ = io.WriteString(w, versionBody)
			return
		}
		query := r.URL.Query()
		for _, name := range []string{"page", "limit"} {
			if n, err := strconv.Atoi(query.Get(name)); err != nil || n < 1 {
				t.Errorf("%s: %s = %q", r.URL.Path, name, query.Get(name))
			}
		}
		seen[r.URL.Path] = r.URL.RawQuery
		w.Header().Set("X-Total-Count", "0")
		if strings.HasSuffix(r.URL.Path, "/search") || strings.HasSuffix(r.URL.Path, "/runs") {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, `null`)
	})

	ctx := t.Context()
	calls := []func(context.Context) error{
		func(ctx context.Context) error { _, err := c.Runners(ctx); return err },
		func(ctx context.Context) error { _, err := c.CronTasks(ctx); return err },
		func(ctx context.Context) error { _, err := c.Repositories(ctx); return err },
		func(ctx context.Context) error { _, err := c.Runs(ctx, "o", "r", 0, 0); return err },
		func(ctx context.Context) error { _, err := c.Users(ctx); return err },
		func(ctx context.Context) error { _, err := c.Organizations(ctx); return err },
		func(ctx context.Context) error { _, err := c.PushMirrors(ctx, "o", "r"); return err },
		func(ctx context.Context) error { _, err := c.CountUsersWith2FA(ctx); return err },
	}
	for _, call := range calls {
		if err := call(ctx); err != nil {
			t.Error(err)
		}
	}
	// Runners without "visible" are only those of the full instance.
	for path, want := range map[string]string{
		"/api/v1/admin/actions/runners":  "limit=50&page=1&visible=true",
		"/api/v1/admin/cron":             "limit=50&page=1",
		"/api/v1/repos/search":           "limit=50&order=asc&page=1&sort=id",
		"/api/v1/repos/o/r/actions/runs": "limit=1&page=1",
		"/api/v1/admin/users":            "is_2fa_enabled=true&limit=1&page=1",
		"/api/v1/admin/orgs":             "limit=50&page=1",
		"/api/v1/repos/o/r/push_mirrors": "limit=50&page=1",
	} {
		if seen[path] != want {
			t.Errorf("%s: query %q, want %q", path, seen[path], want)
		}
	}
}

func TestPathParameters(t *testing.T) {
	t.Parallel()

	var got string
	c := newTestClient(t, "/git", func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.EscapedPath()
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := c.OwnerQuota(t.Context(), "a b/../c?d"); err != nil {
		t.Fatal(err)
	}
	if want := "/git/api/v1/admin/users/a%20b%2F..%2Fc%3Fd/quota"; got != want {
		t.Errorf("path %q, want %q", got, want)
	}

	for _, name := range []string{"", ".", ".."} {
		if _, err := c.Run(t.Context(), "o", name, 1); err == nil {
			t.Errorf("Run with the name %q: want an error", name)
		}
		if _, err := c.PushMirrors(t.Context(), name, "r"); err == nil {
			t.Errorf("PushMirrors with the owner %q: want an error", name)
		}
		if _, err := c.Runs(t.Context(), name, "r", 1, 1); err == nil {
			t.Errorf("Runs with the owner %q: want an error", name)
		}
	}
	for _, template := range []string{"/a/{b}/{c}", "/a"} {
		if _, err := buildPath(template, "x"); err == nil {
			t.Errorf("buildPath(%q) with one parameter: want an error", template)
		}
	}
}
