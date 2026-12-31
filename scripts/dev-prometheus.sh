#!/bin/sh
# Writes the configuration of the development Prometheus. The port of the
# exporter is different in each git worktree.
set -eu

mkdir -p .data/prometheus
cp deploy/alerts.yml .data/prometheus/alerts.yml
cat > .data/prometheus/prometheus.yml <<CONFIG
global:
  scrape_interval: 15s
rule_files:
  - alerts.yml
scrape_configs:
  - job_name: forgejo-exporter
    static_configs:
      - targets: ["host.docker.internal:${EXPORTER_PORT}"]
CONFIG
