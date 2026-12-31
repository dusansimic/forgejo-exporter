// Command forgejo-exporter gives Prometheus the data that Forgejo does not
// export itself.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"

	"github.com/dusansimic/forgejo-exporter/internal/collector"
	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

const (
	minForgejoMajor = 15
	// shutdownTimeout is shorter than the 10 s that Docker waits before SIGKILL.
	shutdownTimeout = 5 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}

// run is the program. It returns the exit code. It stops when ctx ends.
func run(ctx context.Context, args []string, output io.Writer) int {
	cfg, err := parseConfig(args, output)
	if err != nil {
		_, _ = fmt.Fprintf(output, "%s: error: %v\n", programName, err)
		return 1
	}
	logger := promslog.New(&cfg.log)

	if err := serve(ctx, cfg, logger); err != nil {
		logger.Error("the exporter stops", "err", err)
		return 1
	}
	return 0
}

func serve(ctx context.Context, cfg *config, logger *slog.Logger) error {
	logger.Info("starting "+programName, "version", version.Info(), "build_context", version.BuildContext())

	if err := web.Validate(*cfg.web.WebConfigFile); err != nil {
		return fmt.Errorf("--web.config.file: %w", err)
	}
	client, err := forgejo.NewClient(forgejo.Options{
		BaseURL:     cfg.forgejoURL,
		Token:       cfg.token,
		ReloadToken: cfg.tokenReloader(),
		UserAgent:   userAgent(),
		Concurrency: cfg.concurrency,
	})
	if err != nil {
		return err
	}
	if err := checkForgejo(ctx, client, logger); err != nil {
		return err
	}

	status := collector.NewStatus()
	background := backgroundCollectors(client, cfg, logger)
	handler, err := newHandler(newRegistry(client, cfg, logger, status, background), logger)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	// The passes end before serve returns, also if the web server fails.
	backgroundCtx, stopBackground := context.WithCancel(ctx)
	var passes sync.WaitGroup
	defer func() {
		stopBackground()
		passes.Wait()
	}()
	passes.Go(func() {
		collector.RunBackground(backgroundCtx, logger, status, collector.StartDelay, background...)
	})

	serveErr := make(chan error, 1)
	go func() { serveErr <- web.ListenAndServe(server, cfg.web, logger) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	// ctx has ended, so the shutdown needs a context that has not.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Warn("some requests did not end in time", "err", err)
		_ = server.Close()
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// checkForgejo finds configuration errors at startup. An instance that is not
// available is not an error: the exporter then reports forgejo_up 0.
func checkForgejo(ctx context.Context, client *forgejo.Client, logger *slog.Logger) error {
	// Retries would delay the start of the web server.
	v, err := client.Version(forgejo.WithoutRetry(ctx))
	switch {
	case forgejo.IsUnauthorized(err):
		return fmt.Errorf("the server rejects the token: %w", err)
	case err != nil:
		logger.Warn("cannot read the Forgejo version; the exporter continues", "err", err)
	case v.Major < minForgejoMajor:
		logger.Warn("this Forgejo version is too old; some data can be wrong or absent",
			"version", v.Raw, "minimum", minForgejoMajor)
	default:
		logger.Info("connected to Forgejo", "version", v.Raw)
	}
	return nil
}

func userAgent() string {
	v := version.Version
	if v == "" {
		v = "dev"
	}
	return programName + "/" + v
}

func newRegistry(
	client *forgejo.Client, cfg *config, logger *slog.Logger,
	status *collector.Status, background []collector.Background,
) *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		versioncollector.NewCollector("forgejo_exporter"),
		client.Metrics(),
		collector.NewLive(logger, status, collector.LiveTimeout,
			liveCollectors(client, cfg, logger)...),
	)
	for _, c := range background {
		registry.MustRegister(c)
	}
	return registry
}

func newHandler(registry *prometheus.Registry, logger *slog.Logger) (http.Handler, error) {
	landing, err := web.NewLandingPage(web.LandingConfig{
		Name:        "Forgejo Exporter",
		Description: "Prometheus exporter for Forgejo",
		Version:     version.Info(),
		Links:       []web.LandingLinks{{Address: "/metrics", Text: "Metrics"}},
		Profiling:   "false",
	})
	if err != nil {
		return nil, fmt.Errorf("make the landing page: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		ErrorLog:      slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ErrorHandling: promhttp.ContinueOnError,
		Registry:      registry,
	}))
	mux.Handle("/", landing)
	return mux, nil
}
