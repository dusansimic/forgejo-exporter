package collector

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// recordedVersions are the directories of internal/forgejo/testdata.
var recordedVersions = []string{"v15", "v17"}

// recordedClient makes a real client for a server that sends the recorded
// replies of one Forgejo version. jobs is the name of the reply for the queue.
func recordedClient(t *testing.T, version, jobs string) *forgejo.Client {
	t.Helper()
	files := map[string]string{
		"/api/v1/version":                    "version",
		"/api/healthz":                       "healthz",
		"/api/v1/settings/api":               "settings_api",
		"/api/v1/admin/actions/runners":      "runners",
		"/api/v1/admin/actions/runners/jobs": jobs,
		"/api/v1/admin/cron":                 "cron",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := os.ReadFile(filepath.Join("..", "forgejo", "testdata", version, name+".json"))
		if err != nil {
			t.Error(err)
		}
		var list []any
		if json.Unmarshal(body, &list) == nil {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(list)))
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	client, err := forgejo.NewClient(forgejo.Options{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}
