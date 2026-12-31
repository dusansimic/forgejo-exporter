#!/bin/sh
# Runs each fuzz target of the module for FUZZTIME (default 1 minute). "go test"
# takes only one fuzz target for each run.
set -eu

fuzztime=${FUZZTIME:-1m}
for package in $(go list ./...); do
  for target in $(go test -list '^Fuzz' "$package" | grep '^Fuzz' || true); do
    echo "== $package $target ($fuzztime)"
    go test -run '^$' -fuzz "^${target}\$" -fuzztime "$fuzztime" "$package"
  done
done
