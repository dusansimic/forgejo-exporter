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
	// live makes the collector. It is nil if this version does not have the
	// collector yet.
	live func(*forgejo.Client, *config) collector.LiveCollector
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
	{name: "repositories", onByDefault: true, data: "data for each repository"},
	{name: "actions", onByDefault: true, data: "Actions runs"},
	{name: "storage", data: "storage use for each owner"},
	{name: "push_mirrors", data: "push mirror state"},
	{name: "users", data: "user account numbers"},
}

// liveCollectors gives the live collectors that are on. The instance collector
// is always on.
func liveCollectors(client *forgejo.Client, cfg *config, logger *slog.Logger) []collector.LiveCollector {
	live := []collector.LiveCollector{collector.NewInstance(client)}
	for _, c := range optionalCollectors {
		switch {
		case !*cfg.collectors[c.name]:
		case c.live == nil:
			logger.Info("this version does not have the collector yet", "collector", c.name)
		default:
			live = append(live, c.live(client, cfg))
		}
	}
	return live
}
