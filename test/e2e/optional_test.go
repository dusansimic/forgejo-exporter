//go:build e2e

package e2e

// Steps of TestExporter for the collectors "storage", "push_mirrors" and
// "users".

import (
	"fmt"
	"testing"

	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

// testOptionalCollectors checks one series of each collector. It runs after
// runsAreCounted, which makes the repository.
func testOptionalCollectors(t *testing.T) {
	if err := server.AddFailingPushMirror(t.Context(), forgejotest.AdminUser, runsRepo); err != nil {
		t.Fatal(err)
	}
	await(t, fmt.Sprintf("forgejo_owner_storage_bytes{owner=%q,kind=%q} > bool 0",
		forgejotest.AdminUser, "repos_private"), "1")
	await(t, fmt.Sprintf("forgejo_push_mirror_last_error{repository=%q}", runsName), "1")
	// The administrator is the only account.
	await(t, `forgejo_user_accounts{state="active"}`, "1")
	for _, name := range []string{"storage", "push_mirrors", "users"} {
		await(t, `forgejo_exporter_collector_success{collector="`+name+`"}`, "1")
	}
}
