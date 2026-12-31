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

The collectors `repositories` and `actions` are also there. See
[Repositories and Actions runs](#repositories-and-actions-runs). The flags of
the other collectors have no effect yet.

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

## Repositories and Actions runs

The exporter reads these data on a timer, not during a scrape. Thus a scrape
stays fast. The label `repository` is the full `owner/name`.

### Metrics of `repositories`

| Metric | Meaning |
| --- | --- |
| `forgejo_repository_size_bytes` | Size on disk, without LFS |
| `forgejo_repository_open_issues` | Open issues |
| `forgejo_repository_open_pull_requests` | Open pull requests |
| `forgejo_repository_stars` | Stars |
| `forgejo_repository_forks` | Forks |
| `forgejo_repository_watchers` | Watchers |
| `forgejo_repository_releases` | Releases |
| `forgejo_repository_info` | Always 1, with the labels `visibility`, `archived`, `fork`, `mirror` |
| `forgejo_repository_mirror_last_attempt_timestamp_seconds` | Time of the last sync attempt of a pull mirror, also of a failed attempt |

These gauges go away if there is no good pass for 3 intervals.

### Metrics of `actions`

The label `workflow` is the file name of the workflow. The label `status` is
`success`, `failure`, `cancelled` or `skipped`.

| Metric | Labels | Meaning |
| --- | --- | --- |
| `forgejo_actions_runs_completed_total` | `repository`, `workflow`, `status` | Completed runs since the exporter started |
| `forgejo_actions_run_duration_seconds` | `repository`, `workflow` | Histogram of the time from start to stop |
| `forgejo_actions_run_queue_seconds` | `repository` | Histogram of the time from creation to start |
| `forgejo_actions_workflow_last_run_success` | `repository`, `workflow` | 1 or 0, for the default branch |
| `forgejo_actions_workflow_last_run_timestamp_seconds` | `repository`, `workflow` | Time when that run stopped |
| `forgejo_exporter_runs_skipped_total` | | Runs that the exporter did not count |

The two `last_run` gauges show the newest run on the default branch that ended
with `success` or `failure`. A `cancelled` or `skipped` run does not change them,
because it does not tell if the branch is good. Runs of pull requests do not
change them. A re-run that turns a failed run green sets the gauge to 1.

The `last_run` gauges of a repository go away if the exporter cannot read the
repository for 3 times `--repositories.interval`. The counters and histograms
stay.

### How the exporter counts runs

Each `--repositories.interval`, a full pass reads all repositories that have
Actions, are not archived and are not empty. Each `--actions.interval`, a fast
pass reads only the active repositories: a job is in the queue, or a run is
newer than 24 hours.

For each repository, the exporter keeps the newest run ID that it saw and the
runs that are not complete. A run counts one time, when the exporter sees it
complete for the first time. A run counts only if it was open at the start of the
exporter, or if Forgejo created it after the start. Keep the clocks of both hosts
correct.

After a rename, the counters continue with the new name. For Prometheus, this is
a new series. A deleted repository loses its series. If one repository fails, the
others continue, and `forgejo_exporter_collector_success{collector="actions"}`
is 0.

### Limits

- A restart sets all counters to 0. Use `rate()` or `increase()`.
- A re-run does not count again. The exporter also does not see a re-run of a
  successful run.
- `increase()` can miss the first run of a new workflow, if the run is complete
  before the exporter sees the workflow.
- A run that is complete and deleted between two passes does not count.
- More than 1000 new runs in one repository between two passes are too many.
  `forgejo_exporter_runs_skipped_total` gives the number of runs that the
  exporter did not count.
- At the start, the `last_run` gauges come from the newest 10 runs only.
- A tag with the same name as the default branch looks like the default branch.
- After a transfer to a different owner, Forgejo does not list the old runs.

### Load on Forgejo

With `R` repositories that have Actions, `A` active repositories, and pages of 50
items:

| When | Requests |
| --- | --- |
| Each `--repositories.interval` (5 minutes) | 1 for each 50 repositories, then about 1 for each of the `R` repositories |
| Each `--actions.interval` (1 minute) | The job queue, then about 1 for each of the `A` repositories |

A repository needs 1 more request for each open run, 1 for each workflow that is
red on the default branch, and 1 for each page of new runs. The first read of a
repository with runs needs 3 or more requests.

The background requests use at most one place less than
`--forgejo.concurrency`, so a scrape does not wait for them. With many
repositories, set a longer interval or use `--repositories.include`.

## Storage, push mirrors and users

These collectors are off. Turn them on with `--collector.storage`,
`--collector.push_mirrors` and `--collector.users`. They read their data each
`--repositories.interval`. Their gauges go away if there is no good read for 3
intervals.

| Metric | Labels | Meaning |
| --- | --- | --- |
| `forgejo_owner_storage_bytes` | `owner`, `kind` | Storage of each user and organization |
| `forgejo_push_mirror_last_error` | `repository`, `remote_name` | 1 if the last push failed, 0 if it did not |
| `forgejo_push_mirror_last_update_timestamp_seconds` | `repository`, `remote_name` | Time of the last push attempt. Absent before the first one. |
| `forgejo_user_accounts` | `state` | Accounts that are `active`, `inactive` or `prohibited` |
| `forgejo_users_recent_login` | `window` | Accounts with a sign-in in the last 30 days (`30d`) |
| `forgejo_users_2fa_enabled` | | Accounts with two-factor authentication. Only Forgejo 17 and later. |

- `storage` needs `[quota] ENABLED = true` in Forgejo. `kind` is `repos_public`,
  `repos_private`, `lfs`, `artifacts`, `packages`, `issue_attachments` or
  `release_attachments`. It sends 1 request for each user and organization.
- `push_mirrors` sends 1 request for each repository that the repository filter
  selects. Forgejo does not sync the mirrors of an archived repository, so their
  values do not change. The error text and the remote address are never in a
  label or in a log.
- If quota (for `storage`) or mirrors (for `push_mirrors`) are off in Forgejo,
  the collector writes one warning, has no metrics, and asks again after 1 hour.
  `forgejo_exporter_collector_success` is 0, so the alert
  `ForgejoExporterCollectorFailing` starts. Turn the function on in Forgejo, or
  turn the collector off.
- `users` puts each account in one state. An account with a sign-in ban is
  `prohibited`, also if it is not activated. Of the others, an account that is
  not activated is `inactive`. A sign-in in the web interface counts, and the use
  of a token does not.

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
