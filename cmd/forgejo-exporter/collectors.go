package main

import (
	"log/slog"

	"github.com/dusansimic/forgejo-exporter/internal/collector"
	"github.com/dusansimic/forgejo-exporter/internal/forgejo"
)

// optionalCollector is a collector that a flag turns on or off.
type optionalCollector struct {
	name        string
	onByDefault bool
	// data completes the help text "Collect ...".
	data string
	// live makes a collector that runs during the scrape, and background one
	// that runs on a timer. Each collector has one of the two.
	live       func(*forgejo.Client, *config) collector.LiveCollector
	background func(*collector.Shared, *config, *slog.Logger) collector.Background
}

var optionalCollectors = []optionalCollector{
	{
		name: "runners", onByDefault: true, data: "Actions runners and the job queue",
		live: func(c *forgejo.Client, _ *config) collector.LiveCollector { return collector.NewRunners(c) },
	},
	{
		name: "cron", onByDefault: true, data: "cron tasks",
		live: func(c *forgejo.Client, _ *config) collector.LiveCollector { return collector.NewCron(c) },
	},
	{name: "repositories", onByDefault: true, data: "data for each repository", background: newRepositories},
	{name: "actions", onByDefault: true, data: "Actions runs", background: newActions},
	{name: "storage", data: "storage use for each owner", background: newStorage},
	{name: "push_mirrors", data: "push mirror state", background: newPushMirrors},
	{name: "users", data: "user account numbers", background: newUsers},
}

// liveCollectors gives the live collectors that are on. The instance collector
// is always on.
func liveCollectors(client *forgejo.Client, cfg *config) []collector.LiveCollector {
	live := []collector.LiveCollector{collector.NewInstance(client)}
	for _, c := range optionalCollectors {
		if *cfg.collectors[c.name] && c.live != nil {
			live = append(live, c.live(client, cfg))
		}
	}
	return live
}

func newRepositories(shared *collector.Shared, cfg *config, _ *slog.Logger) collector.Background {
	return collector.NewRepositories(shared, cfg.repositoriesInterval)
}

func newActions(shared *collector.Shared, cfg *config, logger *slog.Logger) collector.Background {
	return collector.NewActions(shared, cfg.actionsInterval, cfg.repositoriesInterval, logger)
}

func newStorage(shared *collector.Shared, cfg *config, logger *slog.Logger) collector.Background {
	return collector.NewStorage(shared, cfg.repositoriesInterval, logger)
}

func newPushMirrors(shared *collector.Shared, cfg *config, logger *slog.Logger) collector.Background {
	return collector.NewPushMirrors(shared, cfg.repositoriesInterval, logger)
}

func newUsers(shared *collector.Shared, cfg *config, _ *slog.Logger) collector.Background {
	return collector.NewUsers(shared, cfg.repositoriesInterval)
}

// backgroundCollectors gives the background collectors that are on.
func backgroundCollectors(client *forgejo.Client, cfg *config, logger *slog.Logger) []collector.Background {
	shared := collector.NewShared(client, cfg.concurrency, cfg.repositoriesInterval,
		collector.RepositoryFilter{Include: cfg.include, Exclude: cfg.exclude})
	var background []collector.Background
	for _, c := range optionalCollectors {
		if *cfg.collectors[c.name] && c.background != nil {
			background = append(background, c.background(shared, cfg, logger))
		}
	}
	return background
}
