package forgejotest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSelectedVersion(t *testing.T) {
	versions, err := Versions()
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) < 2 {
		t.Fatalf("%d versions", len(versions))
	}

	t.Setenv(versionEnv, "")
	if v, err := SelectedVersion(); err != nil || v != versions[0] {
		t.Errorf("default = %+v, %v", v, err)
	}
	t.Setenv(versionEnv, "v17")
	if v, err := SelectedVersion(); err != nil || v.Name != "v17" {
		t.Errorf("v17 = %+v, %v", v, err)
	}
	t.Setenv(versionEnv, "v1")
	if _, err := SelectedVersion(); err == nil {
		t.Error("v1: want an error")
	}
}

func TestCandidates(t *testing.T) {
	t.Parallel()

	tests := map[string][]string{
		"codeberg.org/forgejo/forgejo:17.0.5": {
			"codeberg.org/forgejo/forgejo:17.0.5", "data.forgejo.org/forgejo/forgejo:17.0.5",
		},
		runnerImage:               {runnerImage, "data.forgejo.org/forgejo/runner:12"},
		"prom/prometheus:v3.17.0": {"prom/prometheus:v3.17.0"},
	}
	for image, want := range tests {
		if got := candidates(image); !slices.Equal(got, want) {
			t.Errorf("candidates(%q) = %v, want %v", image, got, want)
		}
	}
}

func TestRedact(t *testing.T) {
	t.Parallel()

	env := &Env{}
	env.AddSecret("hunter2-secret")
	env.AddSecret("")
	token := strings.Repeat("0a", 20)

	got := env.Redact("password hunter2-secret token " + token + " Authorization: token abc123 end")
	for _, secret := range []string{"hunter2-secret", token, "abc123"} {
		if strings.Contains(got, secret) {
			t.Errorf("Redact left %q in %q", secret, got)
		}
	}
	if !strings.HasSuffix(got, " end") || !strings.HasPrefix(got, "password ") {
		t.Errorf("Redact removed too much: %q", got)
	}
}

func TestEventually(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		calls := 0
		start := time.Now()
		err := Eventually(t.Context(), time.Minute, func(context.Context) error {
			calls++
			if calls < 3 {
				return errors.New("not yet")
			}
			return nil
		})
		if err != nil || calls != 3 || time.Since(start) != 2*PollInterval {
			t.Errorf("error %v, %d calls, %v", err, calls, time.Since(start))
		}

		last := errors.New("never")
		if err := Eventually(t.Context(), time.Second, func(context.Context) error { return last }); !errors.Is(err, last) {
			t.Errorf("error %v, want the last error", err)
		}

		// The check that runs into the deadline does not replace the real error.
		err = Eventually(t.Context(), time.Second, func(ctx context.Context) error {
			if deadline, _ := ctx.Deadline(); time.Until(deadline) <= PollInterval {
				<-ctx.Done()
				return ctx.Err()
			}
			return last
		})
		if !errors.Is(err, last) {
			t.Errorf("error %v, want %v", err, last)
		}
	})
}
