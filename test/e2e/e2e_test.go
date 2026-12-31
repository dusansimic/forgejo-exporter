//go:build e2e

// Package e2e tests the exporter image. It asks Prometheus, not the exporter.
package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/dusansimic/forgejo-exporter/test/forgejotest"
)

const (
	prometheusImage = "prom/prometheus:v3.17.0"
	job             = "forgejo-exporter"
	queryTimeout    = time.Minute

	prometheusConfig = `global:
  scrape_interval: 2s
  scrape_timeout: 2s
scrape_configs:
  - job_name: ` + job + `
    static_configs:
      - targets: ["exporter:10070"]
`
)

var (
	server        *forgejotest.Forgejo
	exporter      *testcontainers.DockerContainer
	prometheus    *testcontainers.DockerContainer
	exporterImage string
	prometheusURL string
)

func TestMain(m *testing.M) {
	os.Exit(forgejotest.Main(m, setup))
}

func setup(ctx context.Context, env *forgejotest.Env) error {
	var err error
	if exporterImage, err = buildImage(ctx, env); err != nil {
		return err
	}
	// The push mirror uses a local address.
	options := forgejotest.ForgejoOptions{Env: forgejotest.LocalMirrorEnv()}
	if server, err = env.StartForgejo(ctx, options); err != nil {
		return err
	}
	token, err := server.CreateToken(ctx, "read:admin", "read:repository")
	if err != nil {
		return err
	}

	exporter, err = env.Run(ctx, "exporter", exporterImage,
		testcontainers.WithEnv(map[string]string{
			"FORGEJO_EXPORTER_FORGEJO_URL":            server.InternalURL(),
			"FORGEJO_EXPORTER_TOKEN":                  token,
			"FORGEJO_EXPORTER_REPOSITORIES_INTERVAL":  "2s",
			"FORGEJO_EXPORTER_ACTIONS_INTERVAL":       "2s",
			"FORGEJO_EXPORTER_COLLECTOR_STORAGE":      "true",
			"FORGEJO_EXPORTER_COLLECTOR_PUSH_MIRRORS": "true",
			"FORGEJO_EXPORTER_COLLECTOR_USERS":        "true",
		}),
		testcontainers.WithExposedPorts("10070/tcp"),
		testcontainers.WithHostConfigModifier(func(host *container.HostConfig) {
			host.ReadonlyRootfs = true
			host.CapDrop = []string{"ALL"}
		}),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute,
			wait.ForHTTP("/metrics").WithPort("10070/tcp").WithPollInterval(forgejotest.PollInterval)),
	)
	if err != nil {
		return err
	}

	prometheus, err = env.Run(ctx, "prometheus", prometheusImage,
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader:            strings.NewReader(prometheusConfig),
			ContainerFilePath: "/etc/prometheus/prometheus.yml",
			FileMode:          0o644,
		}),
		testcontainers.WithExposedPorts("9090/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute,
			wait.ForHTTP("/-/ready").WithPort("9090/tcp").WithPollInterval(forgejotest.PollInterval)),
	)
	if err != nil {
		return err
	}
	prometheusURL, err = prometheus.PortEndpoint(ctx, "9090/tcp", "http")
	return err
}

// buildImage builds the image the same way as a user does, with docker build.
func buildImage(ctx context.Context, env *forgejotest.Env) (string, error) {
	root, err := forgejotest.RepoRoot()
	if err != nil {
		return "", err
	}
	// The name is unique, so that parallel test runs do not share an image.
	image := "forgejo-exporter:e2e-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	build := exec.CommandContext(ctx, "docker", "build", "-f", "deploy/Containerfile", "-t", image, ".")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("docker build: %w\n%s", err, output)
	}
	env.AddCleanup(func(ctx context.Context) error {
		output, err := exec.CommandContext(ctx, "docker", "image", "rm", image).CombinedOutput()
		if err != nil {
			return fmt.Errorf("docker image rm: %w\n%s", err, output)
		}
		return nil
	})
	return image, nil
}

type sample struct {
	labels map[string]string
	value  string
}

// query asks the HTTP API of Prometheus.
func query(ctx context.Context, expr string) ([]sample, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		prometheusURL+"/api/v1/query?query="+url.QueryEscape(expr), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	var reply struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return nil, err
	}
	if reply.Status != "success" {
		return nil, fmt.Errorf("query %q: status %s", expr, reply.Status)
	}
	samples := make([]sample, 0, len(reply.Data.Result))
	for _, r := range reply.Data.Result {
		value, ok := r.Value[1].(string)
		if !ok {
			return nil, errors.New("the value is not a string")
		}
		samples = append(samples, sample{labels: r.Metric, value: value})
	}
	return samples, nil
}

// await waits until the query gives exactly one series with the value.
func await(t *testing.T, expr, want string) map[string]string {
	t.Helper()
	var labels map[string]string
	err := forgejotest.Eventually(t.Context(), queryTimeout, func(ctx context.Context) error {
		samples, err := query(ctx, expr)
		if err != nil {
			return err
		}
		if len(samples) != 1 || samples[0].value != want {
			return fmt.Errorf("%s gives %v, want %s", expr, samples, want)
		}
		labels = samples[0].labels
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return labels
}

// testMetricsLint gives the real output of /metrics to promtool. The image of
// Prometheus has promtool, so no job needs to install it.
func testMetricsLint(t *testing.T) {
	// promtool accepts empty input, so the script first looks for a metric.
	script := "wget -qO /tmp/metrics http://exporter:10070/metrics && " +
		"grep -q '^forgejo_actions_runs_completed_total{' /tmp/metrics && " +
		"promtool check metrics < /tmp/metrics"
	code, reader, err := prometheus.Exec(t.Context(), []string{"sh", "-c", script}, tcexec.Multiplexed())
	if err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("promtool check metrics: exit code %d:\n%s", code, output)
	}
}

// The subtests are steps that run in order.
func TestExporter(t *testing.T) {
	upQuery := `up{job="` + job + `"}`

	t.Run("Prometheus gets the data", func(t *testing.T) {
		await(t, upQuery, "1")
		await(t, "forgejo_up", "1")
		await(t, "forgejo_healthy", "1")
		labels := await(t, "forgejo_version_info", "1")
		if major := strings.TrimPrefix(server.Version.Name, "v") + "."; !strings.HasPrefix(labels["version"], major) {
			t.Errorf("version %q, want %s", labels["version"], server.Version.Name)
		}
		await(t, `forgejo_exporter_collector_success{collector="instance"}`, "1")
		await(t, `forgejo_exporter_collector_success{collector="runners"}`, "1")
		await(t, `forgejo_exporter_collector_success{collector="cron"}`, "1")
		await(t, "count(forgejo_exporter_build_info)", "1")
	})

	// Forgejo shows a stopped runner as offline after about 1 minute. The other
	// steps run in that time.
	stoppedRunner := stopRunner(t)

	t.Run("a job that no runner can take waits", testWaitingJob)

	t.Run("the container has a read-only file system and is not root", func(t *testing.T) {
		inspect, err := exporter.Inspect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !inspect.HostConfig.ReadonlyRootfs {
			t.Error("the root file system is not read-only")
		}
		// The user comes from the image, not from the test.
		if user := inspect.Config.User; user == "" || user == "root" || strings.HasPrefix(user, "0") {
			t.Errorf("user %q, want a non-root user", user)
		}
	})

	t.Run("completed runs are counted", runsAreCounted)

	t.Run("the collectors that are off by default give data", testOptionalCollectors)

	// Here all collectors have data, so the output has all metrics.
	t.Run("promtool accepts the metrics", testMetricsLint)

	t.Run("Forgejo stops and starts again", func(t *testing.T) {
		if err := server.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
		await(t, "forgejo_up", "0")
		await(t, "forgejo_healthy", "0")
		await(t, upQuery, "1")
		await(t, "count(forgejo_version_info) or vector(0)", "0")
		countersStay(t)

		if err := server.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		await(t, "forgejo_up", "1")
		await(t, "forgejo_healthy", "1")
	})

	t.Run("runs are counted after the restart", runsAreCountedAfterRestart)

	t.Run("the stopped runner is offline", func(t *testing.T) {
		awaitFor(t, offlineTimeout, stoppedRunner, func(value float64) bool { return value == 0 })
	})

	t.Run("SIGTERM stops the exporter", func(t *testing.T) {
		// Docker sends SIGTERM, then SIGKILL after the timeout (exit code 137).
		timeout := 10 * time.Second
		if err := exporter.Stop(t.Context(), &timeout); err != nil {
			t.Fatal(err)
		}
		state, err := exporter.State(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if state.Running || state.ExitCode != 0 {
			t.Errorf("running %v, exit code %d, want 0", state.Running, state.ExitCode)
		}
	})
}
