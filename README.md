# forgejo-exporter

A Prometheus exporter for [Forgejo](https://forgejo.org/). It reads the Forgejo
API and exports data that the `/metrics` endpoint of Forgejo does not have:
Actions runs, runners, the job queue, cron tasks, and data for each repository.

Do not use it in place of the Forgejo endpoint. Scrape both.

## Status

**Work in progress.** This version has these metrics, and those of the next
section:

| Metric | Meaning |
| --- | --- |
| `forgejo_up` | 1 if `/api/v1/version` gives a good reply |
| `forgejo_healthy` | 1 if `/api/healthz` passes |
| `forgejo_version_info` | Forgejo version, in the label `version` |
| `forgejo_exporter_collector_success` | Result of the last run of each collector |
| `forgejo_exporter_collector_duration_seconds` | Time of the last run of each collector |
| `forgejo_exporter_collector_last_success_timestamp_seconds` | Time of the last good run of each collector |
| `forgejo_exporter_build_info` | Version of the exporter |
| `forgejo_exporter_api_requests_total` | Requests to the Forgejo API, with the labels `endpoint` (route template) and `code` (HTTP status or `error`) |
| `forgejo_exporter_api_request_duration_seconds` | Histogram of the time of one request |

The flags for the other collectors are there, but they have no effect yet.

Supported Forgejo versions: 15 and 17.

## Runners, job queue and cron

These metrics come from Forgejo during the scrape.

| Metric | Labels | Meaning |
| --- | --- | --- |
| `forgejo_actions_runners` | `scope`, `status` | Number of runners, also the ephemeral ones. |
| `forgejo_actions_runner_online` | `runner_id`, `runner_name` | 1 if the runner is idle or active, 0 if it is offline. |
| `forgejo_actions_runner_info` | `runner_id`, `runner_name`, `version`, `scope`, `labels` | Data of a runner. Always 1. |
| `forgejo_actions_jobs` | `status`, `runs_on` | Number of waiting and running jobs. |
| `forgejo_actions_job_oldest_wait_seconds` | `runs_on` | Wait time of the oldest waiting job. 0 if no job waits. |
| `forgejo_cron_task_last_run_timestamp_seconds` | `task` | Last run. Absent if the task did not run since Forgejo started. |
| `forgejo_cron_task_next_run_timestamp_seconds` | `task` | Next run. Absent if the task has no schedule. |
| `forgejo_cron_task_executions_total` | `task` | Runs since Forgejo started. |

- `scope` is `instance`, `owner` (user or organization) or `repository`.
  `status` is `offline`, `idle` or `active`. All combinations are there, also
  with 0.
- A runner is offline after 1 minute with no contact. It is active if it worked
  in the last 10 seconds.
- Ephemeral runners are only in `forgejo_actions_runners`.
- `labels` and `runs_on` are sorted and joined with commas.
- Forgejo does not say when a job started to wait. The wait time starts when the
  exporter first sees the job, so it starts at 0 after a restart of the
  exporter.
- A `runs_on` value stays with 0 after its jobs are gone, so that an alert ends.
  The exporter keeps up to 100 values. A restart removes the values with no job.

Scrapes that arrive together share one set of requests, and the exporter uses
the result again for 5 seconds. The `forgejo_exporter_collector_*` metrics show
the run that made the result.

## Quick start

1. Make an API token of a site administrator. Give it the scopes `read:admin`
   and `read:repository`.
2. Write the token into a file.
3. Build the image and start it:

```sh
docker build -f deploy/Containerfile -t forgejo-exporter .
docker run --rm --read-only -p 10070:10070 \
  -e FORGEJO_EXPORTER_FORGEJO_URL=https://forgejo.example.com \
  -e FORGEJO_EXPORTER_TOKEN="$(cat token)" \
  forgejo-exporter
```

4. Point Prometheus at port 10070.

The alert rules are in [`deploy/alerts.yml`](deploy/alerts.yml). Some of them
use metrics that this version does not export yet.

## Configuration

Each flag has an environment variable: the prefix `FORGEJO_EXPORTER_`, then the
flag name in capital letters, with `_` in place of `.` and `-`.

| Flag | Default | Use |
| --- | --- | --- |
| `--forgejo.url` | required | Base URL of Forgejo. It can contain a sub-path. |
| `--forgejo.token-file` | | File that contains the token. |
| `--forgejo.concurrency` | `4` | Maximum number of parallel requests. |
| `--[no-]collector.<name>` | | `runners`, `cron`, `repositories`, `actions` are on. `storage`, `push_mirrors`, `users` are off. |
| `--repositories.interval` | `5m` | Time between two full passes. |
| `--actions.interval` | `1m` | Time between two checks of active repositories. |
| `--repositories.include`, `--repositories.exclude` | | Regular expression for the full `owner/name`. |
| `--web.listen-address` | `:10070` | Listen address. |
| `--web.config.file` | | [TLS and login for the web server](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md). |
| `--log.level`, `--log.format` | `info`, `logfmt` | Logs. |

There is no token flag, because other users can see process arguments. Set the
token with `--forgejo.token-file` or with `FORGEJO_EXPORTER_TOKEN`.

The exporter reads the token file again after a status 401. Thus you can change
the token without a restart. A token from `FORGEJO_EXPORTER_TOKEN` needs a
restart.

## Requests to Forgejo

A request can try up to three times after a network error, a status 429 or a
status 5xx. It obeys `Retry-After`, but waits 30 seconds at most. Requests
during a scrape try only one time, because a scrape has only a few seconds.

## Development

You need [mise](https://mise.jdx.dev/) and Docker. mise installs all other
tools.

```sh
mise trust
mise install
```

| Command | Use |
| --- | --- |
| `mise run dev` | Start Forgejo and Prometheus, then run the exporter. |
| `mise daemons start` | Start all development services, also Forgejo 17. |
| `mise daemons stop` | Stop them. Their data does not stay. |
| `mise run build` | Build `bin/forgejo-exporter`. |
| `mise run lint` | Run all linters. |
| `mise run test:unit` | Unit tests with the race detector. Coverage of `internal/` must be 80% or more. |
| `mise run test:rules` | Check and test the alert rules. |
| `mise run test:integration` | Test against a real Forgejo and runner. |
| `mise run test:e2e` | Test the image with Forgejo and Prometheus. |
| `mise run record-fixtures` | Record the API replies for the unit tests. It needs Docker. |
| `mise run check` | Lint, unit tests and rule tests. |
| `mise run check:all` | All checks and all tests. |

Each git worktree gets its own ports. `mise env` shows them.

The unit tests read the replies of a real Forgejo from
`internal/forgejo/testdata`. Run `mise run record-fixtures` after you add a
Forgejo version or a request. The recording removes the parts that change, such
as times, so a second run gives the same files.

The container tests use the first required version in
[`test/versions.json`](test/versions.json). Set `FORGEJO_VERSION` to use a
different one, for example `FORGEJO_VERSION=v17 mise run test:e2e`. If a test
fails, the container logs go to `TEST_LOG_DIR`, with no tokens.

## License

Apache-2.0. See [LICENSE](LICENSE).
