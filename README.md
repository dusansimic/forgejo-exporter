# forgejo-exporter

A Prometheus exporter for [Forgejo](https://forgejo.org/). It reads the Forgejo
API and exports data that Forgejo does not export itself.

- [What it is](#what-it-is)
- [Quick start](#quick-start)
- [Token](#token)
- [Configuration](#configuration)
- [Metrics](#metrics)
- [Optional collectors](#optional-collectors)
- [Prometheus, alerts and dashboard](#prometheus-alerts-and-dashboard)
- [Cardinality and load](#cardinality-and-load)
- [How the exporter counts runs](#how-the-exporter-counts-runs)
- [Development](#development)
- [Release](#release)

## What it is

It gives these data:

- Actions runs: counts, results, duration and queue time.
- Actions runners and the job queue.
- Cron tasks.
- Data of each repository: size, open issues, pull requests, mirrors.

It is not a replacement for the `/metrics` endpoint of Forgejo. That endpoint has
the instance totals and the data of the Forgejo process. This exporter does not
repeat them. **Scrape both.** See
[Prometheus, alerts and dashboard](#prometheus-alerts-and-dashboard).

The Forgejo API does not give HTTP latency, internal queues, webhook failures or
pull mirror errors. Thus this exporter cannot give them.

One exporter process monitors one Forgejo instance.

### Supported versions

| Forgejo | State |
| --- | --- |
| 15 | Tested on each change |
| 17 | Tested on each change |
| 18 (development image) | Tested each week |
| Older than 15 | Not supported. The exporter writes a warning and continues. |

[`test/versions.json`](test/versions.json) has the exact images.

## Quick start

First, make a [token](#token) and write it into the file `token`.

### Container image

The image is `ghcr.io/dusansimic/forgejo-exporter`, for amd64 and arm64. The
tags are `vX.Y.Z`, `X.Y` and `latest`. A pre-release has only its `vX.Y.Z-...`
tag.

```sh
docker run -d --name forgejo-exporter --read-only --cap-drop ALL \
  -p 10070:10070 \
  -v "$PWD/token:/run/secrets/forgejo-token:ro" \
  -e FORGEJO_EXPORTER_FORGEJO_URL=https://forgejo.example.com \
  -e FORGEJO_EXPORTER_FORGEJO_TOKEN_FILE=/run/secrets/forgejo-token \
  ghcr.io/dusansimic/forgejo-exporter:latest
```

The process in the container runs as user 65532. That user must be able to read
the token file. If it cannot, the exporter stops with `permission denied`. Run
`sudo chown 65532 token`, or make the file readable for all and keep it in a
directory that only you can open.

### Binary

The [releases](https://github.com/dusansimic/forgejo-exporter/releases) have
binaries for Linux on amd64 and arm64.

```sh
VERSION=0.1.0
base=https://github.com/dusansimic/forgejo-exporter/releases/download/v$VERSION
curl -fLO "$base/forgejo-exporter_${VERSION}_linux_amd64.tar.gz"
curl -fLO "$base/checksums.txt"
sha256sum --check --ignore-missing checksums.txt
tar xzf "forgejo-exporter_${VERSION}_linux_amd64.tar.gz" forgejo-exporter
./forgejo-exporter --forgejo.url=https://forgejo.example.com --forgejo.token-file=token
```

To check where a binary comes from, run
`gh attestation verify <archive> --repo dusansimic/forgejo-exporter`.

### Compose

[`deploy/compose.yaml`](deploy/compose.yaml) starts the exporter and a
Prometheus with the alert rules, for a Forgejo that you run already.

```sh
git clone https://github.com/dusansimic/forgejo-exporter
cd forgejo-exporter
# Write the token into deploy/token.
FORGEJO_URL=https://forgejo.example.com docker compose -f deploy/compose.yaml up -d
```

Prometheus is then on <http://127.0.0.1:9090>.

### Check

Open `http://<host>:10070/metrics`. `forgejo_up 1` means that the exporter can
read Forgejo.

The output contains the names of private repositories and workflows. Do not make
the port public. `--web.config.file` adds TLS and a password.

## Token

The token must belong to a **site administrator**. Give it two scopes:

| Scope | The exporter needs it for |
| --- | --- |
| `read:admin` | Runners, job queue, cron tasks, storage, users |
| `read:repository` | Repository list, Actions runs, push mirrors |

With only one of them, a part of the collectors fails. The other collectors
continue, and `forgejo_exporter_collector_success` shows which one fails.

Make the token in the web interface (Settings, Applications), or on the server:

```sh
forgejo admin user generate-access-token --username <admin> \
  --token-name exporter --scopes read:admin,read:repository --raw
```

The exporter sends only read requests. It never writes the token to a log.

## Configuration

Each flag, but not `--version` and `--help`, has an environment variable: the prefix `FORGEJO_EXPORTER_`, then the
flag name in capital letters, with `_` in place of `.` and `-`. For example,
`--forgejo.url` is `FORGEJO_EXPORTER_FORGEJO_URL`.

| Flag | Default | Use |
| --- | --- | --- |
| `--forgejo.url` | required | Base URL of Forgejo. It can contain a sub-path. |
| `--forgejo.token-file` | | File that contains the token. |
| `--forgejo.concurrency` | `4` | Maximum number of parallel requests. |
| `--[no-]collector.runners` | on | Runners and the job queue. |
| `--[no-]collector.cron` | on | Cron tasks. |
| `--[no-]collector.repositories` | on | Data of each repository. |
| `--[no-]collector.actions` | on | Actions runs. |
| `--[no-]collector.storage` | off | [Storage use of each owner](#optional-collectors). |
| `--[no-]collector.push_mirrors` | off | [Push mirror state](#optional-collectors). |
| `--[no-]collector.users` | off | [User account numbers](#optional-collectors). |
| `--repositories.interval` | `5m` | Time between two full passes over all repositories. |
| `--actions.interval` | `1m` | Time between two checks of the active repositories. |
| `--repositories.include` | | Regular expression. Only repositories whose full `owner/name` matches it get metrics. |
| `--repositories.exclude` | | Regular expression. Repositories whose full `owner/name` matches it get no metrics. |
| `--web.listen-address` | `:10070` | Listen address. You can give the flag more than one time. |
| `--web.config.file` | | [TLS and login for the web server](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md). |
| `--web.systemd-socket` | off | Use systemd socket activation. |
| `--log.level` | `info` | `debug`, `info`, `warn` or `error`. |
| `--log.format` | `logfmt` | `logfmt` or `json`. |
| `--version`, `--help` | | Print and stop. |

There is no token flag, because other users can see process arguments. Set the
token with `--forgejo.token-file` or with `FORGEJO_EXPORTER_TOKEN`, not with
both.

The exporter reads the token file again after a status 401. Thus you can change
the token without a restart. A token from `FORGEJO_EXPORTER_TOKEN` needs a
restart.

If Forgejo is not available at the start, the exporter starts and reports
`forgejo_up 0`. If the configuration is incorrect or Forgejo rejects the token,
the exporter stops with a message.

## Metrics

### Instance and exporter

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

### Runners, job queue and cron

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

### Repositories

The exporter reads these data and the Actions runs on a timer, not during a
scrape. Thus a scrape stays fast. The label `repository` is the full
`owner/name`.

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

### Actions runs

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

## Optional collectors

These collectors are off by default, because they make more requests to Forgejo.
They read their data each `--repositories.interval`. Their gauges go away if
there is no good read for 3 intervals. They need no other token scopes.

| Flag | Data | Cost and needs |
| --- | --- | --- |
| `--collector.storage` | Storage use of each user and organization, by kind | 1 request for each owner. Forgejo needs `[quota] ENABLED = true`. |
| `--collector.push_mirrors` | Last error and last update of each push mirror | 1 request for each repository that the filter selects |
| `--collector.users` | Number of user accounts by state, recent logins, two-factor users | 1 request for each 50 users, and 1 for the two-factor number on Forgejo 17 or newer |

| Metric | Labels | Meaning |
| --- | --- | --- |
| `forgejo_owner_storage_bytes` | `owner`, `kind` | Storage of each user and organization |
| `forgejo_push_mirror_last_error` | `repository`, `remote_name` | 1 if the last push failed, 0 if it did not |
| `forgejo_push_mirror_last_update_timestamp_seconds` | `repository`, `remote_name` | Time of the last push attempt. Absent before the first one. |
| `forgejo_user_accounts` | `state` | Accounts that are `active`, `inactive` or `prohibited` |
| `forgejo_users_recent_login` | `window` | Accounts with a sign-in in the last 30 days (`30d`) |
| `forgejo_users_2fa_enabled` | | Accounts with two-factor authentication. Only Forgejo 17 and later. |

- `storage`: `kind` is `repos_public`, `repos_private`, `lfs`, `artifacts`,
  `packages`, `issue_attachments` or `release_attachments`.
- `push_mirrors`: Forgejo does not sync the mirrors of an archived repository, so
  their values do not change. The error text and the remote address are never in
  a label or in a log.
- `users` puts each account in one state. An account with a sign-in ban is
  `prohibited`, also if it is not activated. Of the others, an account that is
  not activated is `inactive`. A sign-in in the web interface counts, and the use
  of a token does not.
- If quota (for `storage`) or mirrors (for `push_mirrors`) are off in Forgejo,
  the collector writes one warning, has no metrics, and asks again after 1 hour.
  `forgejo_exporter_collector_success` is 0, so the alert
  `ForgejoExporterCollectorFailing` starts. Turn the function on in Forgejo, or
  turn the collector off.

## Prometheus, alerts and dashboard

### Scrape both endpoints

In the `app.ini` file of Forgejo, turn on its metrics:

```ini
[metrics]
ENABLED = true
TOKEN = <a long random text>
```

Then scrape the exporter and Forgejo:

```yaml
scrape_configs:
  - job_name: forgejo-exporter
    static_configs:
      - targets: ["forgejo-exporter:10070"]

  - job_name: forgejo
    scheme: https
    authorization:
      # A file that contains the TOKEN of the section [metrics].
      credentials_file: /etc/prometheus/forgejo-metrics-token
    static_configs:
      - targets: ["forgejo.example.com"]
```

The metrics of Forgejo have the prefix `gitea_`.

### Alerts

Load [`deploy/alerts.yml`](deploy/alerts.yml) with `rule_files`. Change the
limits to fit your instance.

| Alert | Fires when |
| --- | --- |
| `ForgejoDown` | The exporter cannot read the Forgejo API for 2 minutes. |
| `ForgejoRunnerOffline` | A runner is offline for 5 minutes. |
| `ForgejoJobsStuck` | A job waits for more than 15 minutes, for 5 minutes. |
| `ForgejoDefaultBranchRed` | A workflow fails on the default branch for 10 minutes. |
| `ForgejoExporterStale` | A collector has no success for 30 minutes. |
| `ForgejoExporterCollectorFailing` | A collector fails for 15 minutes. |

These rules do not tell you that the exporter itself is down. Use your usual
`up == 0` alert for that.

### Grafana dashboard

Import [`deploy/grafana/dashboard.json`](deploy/grafana/dashboard.json)
(Dashboards, New, Import) and select your Prometheus data source. It has the
variables `instance` and `repository`. The row "Optional collectors" is closed.
Open it if you use those collectors.

## Cardinality and load

### Number of series

| Source | Series |
| --- | --- |
| Each repository (`repositories`) | 8, or 9 for a pull mirror |
| Each repository with runs (`actions`) | 11, plus 17 for each workflow |
| Each runner that is not ephemeral | 2 |
| Each `runs_on` value | 3 |
| Each cron task | 3 or less |
| The exporter itself | some hundreds |

For example, 200 repositories, of which 20 have 3 workflows each, give about
2,800 series. Use `--repositories.include` and `--repositories.exclude` to make
the number smaller.

### Load on Forgejo

With `R` repositories that have Actions, `A` active repositories, and pages of 50
items:

| When | Requests |
| --- | --- |
| Each scrape | About 5: version, health, runners, job queue, cron |
| Each `--repositories.interval` (5 minutes) | 1 for each 50 repositories, then about 1 for each of the `R` repositories |
| Each `--actions.interval` (1 minute) | The job queue, then about 1 for each of the `A` repositories |

A repository needs 1 more request for each open run, 1 for each workflow that is
red on the default branch, and 1 for each page of new runs. The first read of a
repository with runs needs 3 or more requests.

The background requests use at most one place less than
`--forgejo.concurrency`, so a scrape does not wait for them. With many
repositories, set a longer interval or use `--repositories.include`.

A background request can try up to three times after a network error, a status
429 or a status 5xx. It obeys `Retry-After`, but waits 30 seconds at most.
Requests during a scrape try only one time, because a scrape has only a few
seconds.

## How the exporter counts runs

Forgejo gives a list of runs, not a counter. The exporter makes the counter.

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
| `mise run test:rules` | Check and test the alert rules and `deploy/prometheus.yml`. |
| `mise run test:integration` | Test against a real Forgejo and runner. |
| `mise run test:e2e` | Test the image with Forgejo and Prometheus. |
| `mise run test:fuzz` | Fuzz each target. `FUZZTIME` is 1 minute by default. |
| `mise run vuln` | Look for known vulnerabilities. |
| `mise run record-fixtures` | Record the API replies for the unit tests. It needs Docker. |
| `mise run release:snapshot` | Build the release files into `dist/`, with no publish. |
| `mise run check` | Lint, unit tests and rule tests. |
| `mise run check:all` | All checks and all tests. |

Each git worktree gets its own ports. `mise env` shows them.

The unit tests read the replies of a real Forgejo from
`internal/forgejo/testdata`. Run `mise run record-fixtures` after you add a
Forgejo version or a request. The recording removes the parts that change, such
as times, so a second run gives the same files.

The unit tests also check that each metric name in the dashboard, the alert
rules and this file exists, and that each query is correct PromQL. Run them
through mise, because they use `promtool`.

The container tests use the first required version in
[`test/versions.json`](test/versions.json). Set `FORGEJO_VERSION` to use a
different one, for example `FORGEJO_VERSION=v17 mise run test:e2e`. If a test
fails, the container logs go to `TEST_LOG_DIR`, with no tokens.

Commit messages use [Conventional Commits](https://www.conventionalcommits.org/),
because the release notes come from them. Each change to `main` goes through a
pull request, and the check `ci-ok` must pass.

| Workflow | When | Work |
| --- | --- | --- |
| `ci` | Pull request, push to `main` | Lint, unit and rule tests, integration and e2e for the required versions |
| `forward` | Each week, or by hand | Integration and e2e for the other versions, `govulncheck`, fuzz. It does not block a merge. |
| `release` | Tag `v*` | See below |

## Release

1. Make sure that `ci` passes on `main`.
2. Push a tag. Test a new version with a pre-release first, for example
   `v0.2.0-rc.1`.

   ```sh
   git tag -a v0.2.0 -m v0.2.0
   git push origin v0.2.0
   ```

3. The workflow `release` does these steps and stops at the first failure:
   1. It runs `ci`.
   2. It builds the image for amd64 and arm64 and pushes the tag `vX.Y.Z`.
   3. It starts the pushed image on an amd64 and on an arm64 runner.
   4. It makes the GitHub release with the binaries, the checksums and the
      notes.
   5. It moves the image tags `X.Y` and `latest`.
4. After the first release, make sure that the package on GitHub is public.

A pre-release is marked as such on GitHub and does not move `X.Y` or `latest`. A
release of an old version line does not move `latest`.

## License

Apache-2.0. See [LICENSE](LICENSE).
