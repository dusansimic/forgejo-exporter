#!/bin/sh
# Usage: smoke.sh IMAGE VERSION
#
# Checks a built image: it reports VERSION, and it serves /metrics with
# forgejo_up 0 when there is no Forgejo.
set -eu

image=${1:?usage: smoke.sh IMAGE VERSION}
version=${2:?usage: smoke.sh IMAGE VERSION}

output=$(docker run --rm "$image" --version 2>&1)
printf '%s\n' "$output"
printf '%s\n' "$output" | grep -qF "version $version " || {
  echo "smoke: the image does not report version $version" >&2
  exit 1
}

# Nothing listens on port 1.
container=$(docker run --detach --read-only --cap-drop ALL \
  --publish 127.0.0.1::10070 \
  --env FORGEJO_EXPORTER_FORGEJO_URL=http://127.0.0.1:1 \
  --env FORGEJO_EXPORTER_TOKEN=smoke-test-token \
  "$image")
metrics=$(mktemp)
cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then docker logs "$container" >&2 || true; fi
  docker rm --force "$container" >/dev/null
  rm -f "$metrics"
}
trap cleanup EXIT

address=$(docker port "$container" 10070/tcp | head -n 1)
tries=0
# curl -f fails on a status of 400 or more.
until curl -fsS --max-time 10 -o "$metrics" "http://$address/metrics" 2>/dev/null; do
  tries=$((tries + 1))
  if [ "$tries" -ge 100 ]; then
    echo "smoke: /metrics gives no reply" >&2
    exit 1
  fi
  sleep 0.2
done
grep -qx 'forgejo_up 0' "$metrics" || {
  echo "smoke: /metrics has no line 'forgejo_up 0'" >&2
  exit 1
}
echo "smoke: $image passes"
