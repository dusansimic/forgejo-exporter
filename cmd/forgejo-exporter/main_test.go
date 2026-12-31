package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef01234567"

// safeBuffer is a buffer that the program and the test can use at the same time.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// clearEnv removes the variables of the developer, so that they do not change
// the result of a test.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "FORGEJO_EXPORTER_") {
			t.Setenv(name, "")
		}
	}
}

func TestDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv(tokenEnv, testToken)

	cfg, err := parseConfig([]string{"--forgejo.url=http://forgejo:3000"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	on := map[string]bool{
		"runners": true, "cron": true, "repositories": true, "actions": true,
		"storage": false, "push_mirrors": false, "users": false,
	}
	if len(cfg.collectors) != len(on) {
		t.Errorf("%d collectors, want %d", len(cfg.collectors), len(on))
	}
	for name, want := range on {
		if got := cfg.collectors[name]; got == nil || *got != want {
			t.Errorf("collector.%s: want %v", name, want)
		}
	}
	if cfg.repositoriesInterval != 5*time.Minute || cfg.actionsInterval != time.Minute || cfg.concurrency != 4 {
		t.Errorf("intervals %v and %v, concurrency %d",
			cfg.repositoriesInterval, cfg.actionsInterval, cfg.concurrency)
	}
	if cfg.include != nil || cfg.exclude != nil {
		t.Error("want no repository filter")
	}
	if got := *cfg.web.WebListenAddresses; len(got) != 1 || got[0] != ":10070" {
		t.Errorf("listen address %v", got)
	}
	if cfg.token != testToken {
		t.Error("the token is not from the environment")
	}
}

func TestEnvironmentVariables(t *testing.T) {
	clearEnv(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"FORGEJO_EXPORTER_FORGEJO_URL":           "https://example.com/git",
		"FORGEJO_EXPORTER_FORGEJO_TOKEN_FILE":    tokenFile,
		"FORGEJO_EXPORTER_FORGEJO_CONCURRENCY":   "2",
		"FORGEJO_EXPORTER_COLLECTOR_CRON":        "false",
		"FORGEJO_EXPORTER_COLLECTOR_USERS":       "true",
		"FORGEJO_EXPORTER_REPOSITORIES_INTERVAL": "2s",
		"FORGEJO_EXPORTER_ACTIONS_INTERVAL":      "3s",
		"FORGEJO_EXPORTER_REPOSITORIES_INCLUDE":  "acme/.*",
		"FORGEJO_EXPORTER_REPOSITORIES_EXCLUDE":  "a|b",
		"FORGEJO_EXPORTER_WEB_LISTEN_ADDRESS":    ":1234",
		"FORGEJO_EXPORTER_LOG_LEVEL":             "debug",
		// These two are not variables of the program.
		"FORGEJO_EXPORTER_VERSION": "1.2.3",
		"FORGEJO_EXPORTER_HELP":    "x",
	} {
		t.Setenv(name, value)
	}

	cfg, err := parseConfig(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.forgejoURL != "https://example.com/git" || cfg.token != testToken || cfg.concurrency != 2 {
		t.Errorf("URL %q, concurrency %d", cfg.forgejoURL, cfg.concurrency)
	}
	if *cfg.collectors["cron"] || !*cfg.collectors["users"] {
		t.Error("the collector variables have no effect")
	}
	if cfg.repositoriesInterval != 2*time.Second || cfg.actionsInterval != 3*time.Second {
		t.Errorf("intervals %v and %v", cfg.repositoriesInterval, cfg.actionsInterval)
	}
	if !cfg.include.MatchString("acme/demo") || cfg.include.MatchString("x-acme/demo") {
		t.Errorf("include %v must match the full name", cfg.include)
	}
	// Without a group, "^a|b$" also matches "ab".
	if cfg.exclude.MatchString("ab") {
		t.Errorf("exclude %v must match the full name", cfg.exclude)
	}
	if got := (*cfg.web.WebListenAddresses)[0]; got != ":1234" {
		t.Errorf("listen address %q", got)
	}
	if got := cfg.log.Level.String(); got != "debug" {
		t.Errorf("log level %q", got)
	}
}

func TestTokenReloader(t *testing.T) {
	clearEnv(t)
	file := filepath.Join(t.TempDir(), "token")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("old\n")
	cfg, err := parseConfig([]string{"--forgejo.url=http://forgejo:3000", "--forgejo.token-file=" + file}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	write("new\n")
	if token, err := cfg.tokenReloader()(); err != nil || token != "new" {
		t.Errorf("reload = %q, %v", token, err)
	}
	write("")
	if _, err := cfg.tokenReloader()(); err == nil {
		t.Error("an empty file must be an error")
	}
	// A token from the environment cannot change.
	if (&config{}).tokenReloader() != nil {
		t.Error("want no reload")
	}
}

func TestBadConfiguration(t *testing.T) {
	emptyFile := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(emptyFile, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const url = "--forgejo.url=http://forgejo:3000"

	tests := []struct {
		name  string
		args  []string
		token string
		want  string
	}{
		{name: "no URL", token: testToken, want: "forgejo.url"},
		{name: "bad URL", args: []string{"--forgejo.url=forgejo"}, token: testToken, want: "--forgejo.url"},
		{name: "no token", args: []string{url}, want: "no token"},
		{name: "two tokens", args: []string{url, "--forgejo.token-file=" + emptyFile}, token: testToken, want: "only one"},
		{name: "empty token file", args: []string{url, "--forgejo.token-file=" + emptyFile}, want: "no token"},
		{name: "absent token file", args: []string{url, "--forgejo.token-file=/does/not/exist"}, want: "token file"},
		{name: "token with a space", args: []string{url}, token: testToken + " x", want: "spaces"},
		{name: "token flag", args: []string{url, "--forgejo.token=x"}, token: testToken, want: "unknown long flag"},
		{name: "concurrency", args: []string{url, "--forgejo.concurrency=0"}, token: testToken, want: "concurrency"},
		{name: "repositories interval", args: []string{url, "--repositories.interval=0s"}, token: testToken, want: "repositories.interval"},
		{name: "actions interval", args: []string{url, "--actions.interval=-1s"}, token: testToken, want: "actions.interval"},
		{name: "include", args: []string{url, "--repositories.include=("}, token: testToken, want: "repositories.include"},
		{name: "exclude", args: []string{url, "--repositories.exclude=)("}, token: testToken, want: "repositories.exclude"},
		{name: "web config", args: []string{url, "--web.config.file=/does/not/exist"}, token: testToken, want: "web.config.file"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(tokenEnv, tt.token)

			var output safeBuffer
			// A wrong configuration must stop the program before it listens.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if code := run(ctx, tt.args, &output); code != 1 {
				t.Errorf("exit code %d, want 1", code)
			}
			if !strings.Contains(output.String(), tt.want) {
				t.Errorf("output %q does not contain %q", output.String(), tt.want)
			}
			if strings.Contains(output.String(), testToken) {
				t.Error("the output contains the token")
			}
		})
	}
}

func TestRejectedToken(t *testing.T) {
	clearEnv(t)
	t.Setenv(tokenEnv, testToken)
	forgejo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(forgejo.Close)

	var output safeBuffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	code := run(ctx, []string{"--forgejo.url=" + forgejo.URL, "--web.listen-address=127.0.0.1:0"}, &output)
	if code != 1 || !strings.Contains(output.String(), "rejects the token") {
		t.Errorf("exit code %d, output %q", code, output.String())
	}
	if strings.Contains(output.String(), testToken) {
		t.Error("the output contains the token")
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	var config net.ListenConfig
	l, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func get(t *testing.T, url string) (int, string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

// startExporter runs the program and waits until it listens.
func startExporter(t *testing.T, forgejoURL string) (base string, output *safeBuffer, stop func() int) {
	t.Helper()
	address := freeAddress(t)
	output = &safeBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{"--forgejo.url=" + forgejoURL, "--web.listen-address=" + address}, output)
	}()

	base = "http://" + address
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, _, err := get(t, base+"/"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the exporter does not listen: %s", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	return base, output, func() int {
		cancel()
		select {
		case code := <-exit:
			return code
		case <-time.After(10 * time.Second):
			t.Fatal("the exporter does not stop")
			return -1
		}
	}
}

func TestForgejoUnreachable(t *testing.T) {
	clearEnv(t)
	t.Setenv(tokenEnv, testToken)
	forgejo := httptest.NewServer(http.NotFoundHandler())
	forgejo.Close()

	base, output, stop := startExporter(t, forgejo.URL)

	status, body, err := get(t, base+"/metrics")
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET /metrics = %d, %v", status, err)
	}
	for _, want := range []string{
		"\nforgejo_up 0\n",
		"\nforgejo_healthy 0\n",
		`forgejo_exporter_collector_success{collector="instance"} 0`,
		"forgejo_exporter_build_info{",
		// The request at startup. The request of this scrape can come later.
		`forgejo_exporter_api_requests_total{code="error",endpoint="/api/v1/version"}`,
		"go_goroutines",
		"process_start_time_seconds",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics does not contain %q", want)
		}
	}
	if strings.Contains(body, "forgejo_version_info") {
		t.Error("/metrics must not contain forgejo_version_info")
	}

	status, body, err = get(t, base+"/")
	if err != nil || status != http.StatusOK || !strings.Contains(body, "Forgejo Exporter") {
		t.Errorf("landing page: %d, %v", status, err)
	}
	if status, _, _ := get(t, base+"/nothing"); status != http.StatusNotFound {
		t.Errorf("unknown path: %d, want 404", status)
	}

	if code := stop(); code != 0 {
		t.Errorf("exit code %d, want 0: %s", code, output.String())
	}
	if strings.Contains(output.String(), testToken) {
		t.Error("the log contains the token")
	}
}

func TestStartupVersion(t *testing.T) {
	tests := []struct {
		version string
		want    string
	}{
		{version: "17.0.5+gitea-1.22.0", want: "connected to Forgejo"},
		{version: "14.0.0+gitea-1.22.0", want: "too old"},
	}

	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(tokenEnv, testToken)
			forgejo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/version" {
					_, _ = io.WriteString(w, `{"version":"`+tt.version+`"}`)
				}
			}))
			t.Cleanup(forgejo.Close)

			base, output, stop := startExporter(t, forgejo.URL)
			_, body, err := get(t, base+"/metrics")
			if err != nil || !strings.Contains(body, "\nforgejo_up 1\n") {
				t.Errorf("want forgejo_up 1, error %v", err)
			}
			if code := stop(); code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
			if !strings.Contains(output.String(), tt.want) {
				t.Errorf("log %q does not contain %q", output.String(), tt.want)
			}
		})
	}
}

func TestListenError(t *testing.T) {
	clearEnv(t)
	t.Setenv(tokenEnv, testToken)

	var output safeBuffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	code := run(ctx, []string{"--forgejo.url=http://127.0.0.1:1", "--web.listen-address=bad:address:1"}, &output)
	if code != 1 {
		t.Errorf("exit code %d, want 1: %s", code, output.String())
	}
}
