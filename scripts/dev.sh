#!/bin/sh
# Runs the exporter against the development Forgejo (daemon forgejo_lts). The
# first run makes an administrator and a token with read-only scopes.
set -eu

url="http://127.0.0.1:${FORGEJO_LTS_PORT}"
token_file=.data/dev-token

# The token in the file can be from a Forgejo that has no data now.
if ! { [ -s "$token_file" ] && curl -fsS -o /dev/null \
  -H "Authorization: token $(cat "$token_file")" "$url/api/v1/admin/cron"; }; then
  container=$(docker ps -q \
    --filter "label=dev.mise.project=$MISE_PROJECT_ROOT" \
    --filter "publish=${FORGEJO_LTS_PORT}")
  [ -n "$container" ] || { echo "dev: the forgejo_lts daemon does not run" >&2; exit 1; }
  forgejo() { docker exec -u git "$container" forgejo "$@"; }

  # The user can be there already. The next command fails if it is not.
  forgejo admin user create --admin --username dev --email dev@example.test \
    --password 'Dev-only-pass-1' --must-change-password=false >/dev/null 2>&1 || true
  mkdir -p .data
  (umask 077 && forgejo admin user generate-access-token --username dev \
    --token-name "dev-$(date +%s)" --scopes read:admin,read:repository --raw |
    tail -n 1 >"$token_file")
fi

echo "Forgejo: $url (user dev, password Dev-only-pass-1)"
exec go run ./cmd/forgejo-exporter \
  --forgejo.url="$url" \
  --forgejo.token-file="$token_file" \
  --web.listen-address=":${EXPORTER_PORT}"
