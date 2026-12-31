package main

// Tests for the files that name metrics or hold PromQL: the dashboard, the alert
// rules and the README.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"

	"github.com/dusansimic/forgejo-exporter/internal/collector"
	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	dashboardFile = "../../deploy/grafana/dashboard.json"
	alertsFile    = "../../deploy/alerts.yml"
	readmeFile    = "../../README.md"
)

// The descriptions do not tell the type of a metric.
var histograms = []string{
	"forgejo_actions_run_duration_seconds",
	"forgejo_actions_run_queue_seconds",
	"forgejo_exporter_api_request_duration_seconds",
}

var (
	// A "*" at the end means all names with that prefix.
	metricPattern = regexp.MustCompile(`\bforgejo_[a-z0-9_]+\*?`)
	fqNamePattern = regexp.MustCompile(`fqName: "([^"]+)"`)
)

// exportedMetrics asks all collectors of the program, with all optional ones on,
// for their descriptions.
func exportedMetrics(t *testing.T) map[string]bool {
	t.Helper()
	t.Setenv(tokenEnv, "0123456789abcdef")
	cfg, err := parseConfig([]string{"--forgejo.url=http://forgejo.invalid"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, on := range cfg.collectors {
		*on = true
	}
	client, err := forgejo.NewClient(forgejo.Options{BaseURL: cfg.forgejoURL, Token: cfg.token, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	all := []prometheus.Collector{
		client.Metrics(),
		versioncollector.NewCollector("forgejo_exporter"),
		collector.NewLive(logger, collector.NewStatus(), collector.LiveTimeout, liveCollectors(client, cfg)...),
	}
	for _, c := range backgroundCollectors(client, cfg, logger) {
		all = append(all, c)
	}

	descs := make(chan *prometheus.Desc)
	go func() {
		defer close(descs)
		for _, c := range all {
			c.Describe(descs)
		}
	}()
	names := map[string]bool{}
	for desc := range descs {
		match := fqNamePattern.FindStringSubmatch(desc.String())
		if match == nil {
			t.Errorf("no name in %s", desc)
			continue
		}
		names[match[1]] = true
	}
	return names
}

// unknownMetrics gives the metric names in the text that nothing exports.
func unknownMetrics(text string, exported map[string]bool) []string {
	known := map[string]bool{}
	for name := range exported {
		known[name] = true
	}
	for _, name := range histograms {
		for _, suffix := range []string{"_bucket", "_count", "_sum"} {
			known[name+suffix] = true
		}
	}

	var unknown []string
	for _, name := range metricPattern.FindAllString(text, -1) {
		if prefix, wildcard := strings.CutSuffix(name, "*"); wildcard {
			if hasPrefix(known, prefix) {
				continue
			}
		} else if known[name] {
			continue
		}
		unknown = append(unknown, name)
	}
	slices.Sort(unknown)
	return slices.Compact(unknown)
}

func hasPrefix(names map[string]bool, prefix string) bool {
	for name := range names {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// dashboardStrings gives all values of the key in the JSON value, at any depth.
func dashboardStrings(value any, key string) []string {
	var found []string
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			if s, ok := child.(string); ok && k == key {
				found = append(found, s)
				continue
			}
			found = append(found, dashboardStrings(child, key)...)
		}
	case []any:
		for _, child := range v {
			found = append(found, dashboardStrings(child, key)...)
		}
	}
	return found
}

func readDashboard(t *testing.T) any {
	t.Helper()
	content, err := os.ReadFile(dashboardFile)
	if err != nil {
		t.Fatal(err)
	}
	var dashboard any
	if err := json.Unmarshal(content, &dashboard); err != nil {
		t.Fatalf("%s is not valid JSON: %v", dashboardFile, err)
	}
	return dashboard
}

func TestMetricNames(t *testing.T) {
	exported := exportedMetrics(t)
	for _, name := range histograms {
		if !exported[name] {
			t.Errorf("the program does not export the histogram %s", name)
		}
	}

	dashboard := readDashboard(t)
	queries := append(dashboardStrings(dashboard, "expr"), dashboardStrings(dashboard, "definition")...)
	queries = append(queries, dashboardStrings(dashboard, "query")...)
	texts := map[string]string{dashboardFile: strings.Join(queries, "\n")}
	for _, file := range []string{alertsFile, readmeFile} {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		texts[file] = string(content)
	}

	for file, text := range texts {
		if !metricPattern.MatchString(text) {
			t.Errorf("%s names no metric", file)
		}
		if unknown := unknownMetrics(text, exported); len(unknown) > 0 {
			t.Errorf("%s names metrics that the program does not export: %s", file, strings.Join(unknown, ", "))
		}
	}
}

// promtool has the parser of Prometheus. Thus go.mod does not need Prometheus.
func promtoolCheckRules(t *testing.T, file string) {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "promtool", "check", "rules", file).CombinedOutput()
	if err != nil {
		t.Errorf("promtool check rules %s: %v (mise installs promtool)\n%s", file, err, output)
	}
}

func TestPromQL(t *testing.T) {
	t.Run("alert rules", func(t *testing.T) {
		promtoolCheckRules(t, alertsFile)
	})

	t.Run("dashboard", func(t *testing.T) {
		exprs := dashboardStrings(readDashboard(t), "expr")
		if len(exprs) == 0 {
			t.Fatal("the dashboard has no query")
		}
		// Grafana replaces these variables before it sends a query. The
		// variables in label matchers can stay, because they are in strings.
		grafana := strings.NewReplacer("$__rate_interval", "5m", "$__interval", "5m", "$__range", "6h")

		// Each query becomes a recording rule, so that promtool can read it.
		var rules bytes.Buffer
		rules.WriteString("groups:\n  - name: dashboard\n    rules:\n")
		for i, expr := range exprs {
			// A JSON string is also a YAML string.
			quoted, err := json.Marshal(grafana.Replace(expr))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&rules, "      - record: dashboard:query_%d\n        expr: %s\n", i, quoted)
		}
		file := filepath.Join(t.TempDir(), "dashboard.yml")
		if err := os.WriteFile(file, rules.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		promtoolCheckRules(t, file)
	})
}

// The import of a dashboard asks only for the variable "datasource". A fixed
// data source would not exist on a different Grafana.
func TestDashboardDataSource(t *testing.T) {
	uids := dashboardStrings(readDashboard(t), "uid")
	for _, uid := range uids {
		if uid != "${datasource}" && uid != "forgejo-exporter" {
			t.Errorf("uid %q: use the variable ${datasource}", uid)
		}
	}
}
