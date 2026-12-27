# Monitoring and alerts

This page covers what docker-renovate-scheduler reports, how to get alerts from it, its Grafana dashboard and who tells you when it stops. docker-renovate-scheduler writes one `run finished` record per run to its log and can serve a Prometheus metrics page. The same alerts ship twice, in [`alerts/promql.yaml`](../alerts/promql.yaml) for a metric store and in [`alerts/logql.yaml`](../alerts/logql.yaml) for Loki. Load one of the two.

## What you get

| You run | You get | You set up |
| --- | --- | --- |
| Prometheus, Mimir or VictoriaMetrics, with Alertmanager | Three alerts, `RenovateDown` included, and the [dashboard](#dashboard) | `METRICS_LISTEN_ADDR`, a scrape job named `renovate`, and `alerts/promql.yaml` |
| Loki and Alertmanager, no metric store | Three alerts, `RenovateDaemonStopped` in place of `RenovateDown` | `alerts/logql.yaml`, with `LOG_LEVEL` left at `info` |
| Grafana-managed alerting only | The same alerts, as Grafana rules | One of the two files imported into Grafana, with its data source |
| Docker or Unraid only | The container log and Docker's health status, which notify nobody | `METRICS_LISTEN_ADDR` and an uptime prober on `/healthz`, or something that watches Docker health |

## Metrics

Set `METRICS_LISTEN_ADDR` to an address such as `:9470`, and reach it over a private network. The container then serves Prometheus metrics at `/metrics`, a health check at `/healthz` and a readiness check at `/readyz` on it. Left unset, the image opens no port. The page has no login, so keep the port on your network. `ALLOWED_HOSTS` lists the `Host` names it serves: a request whose `Host` is not listed gets `403` with the code `host_not_allowed`. Only a request made inside the container to a loopback name or address (`localhost`, any `127.0.0.0/8` address or `::1`), or to the container's own address, passes unlisted. Unset, a scraper is refused until you list the name it scrapes, such as `renovate` for a target of `renovate:9470`. An entry that is not a bare host name or IP address with an optional port is dropped with one start warning, and the other entries still apply. An address the container cannot listen on stops it at start with `cannot start the ops listener`.

Every series starts with `renovate_scheduler_`. `scope` is `full` for a run over every repository and `scoped` for a run that named repositories, and a scope's run series appear at its first completed run. After a restart, the counters start again from 0, and the full scope's last success comes back from `/data`.

| Series | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `runs_total` | counter | `scope`, `result` | Completed runs by how they ended |
| `last_run_ok` | gauge | `scope` | 1 when the scope's last completed run passed, a tolerated failure included, else 0 |
| `last_run_result` | gauge | `scope`, `result` | 1 for how the scope's last completed run ended, 0 for the other results |
| `last_run_exit_code` | gauge | `scope` | Renovate's exit code in that run, -1 when Renovate did not run or a signal ended it |
| `last_run_timestamp_seconds` | gauge | `scope` | Unix time that run ended |
| `last_run_duration_seconds` | gauge | `scope` | How long that run took |
| `last_success_timestamp_seconds` | gauge | `scope` | Unix time the scope's last complete run ended |
| `failing_since_timestamp_seconds` | gauge | `scope` | Unix time the current series of tolerated failures began, 0 when runs are not failing |
| `trigger_rejected_total` | counter | `reason` | Run requests refused, `full` for a full queue and `closing` during shutdown |
| `condition` | gauge | `code`, `id` | 1 while something stands open that a run could use beyond its own repository. `data_reach_wide` names a file or folder others can reach: `app_key:file`, `data_dir:folder` for `/data`, `state_root:folder` for `/data/drs`. `github_token_in_run` names a variable in `RUN_KEEP_ENV` that holds a GitHub token, such as `env:gh_token`. Each also writes one warning at the start. The scheduler looks once, at the start, so restart it after a repair |
| `info` | gauge | `mode`, `auth` | Always 1, with labels that name the scheduling mode (`built-in` or `external`) and the GitHub auth (`token` or `app`) |
| `run_deadline_timestamp_seconds` | gauge | | Unix time by which the next complete full run is due: the last one on record on `/data`, or the start when there is none, plus twice the sum of `RUN_INTERVAL` and `RUN_TIMEOUT`, 14 hours at the defaults. Only a complete full run moves it, so failed, tolerated and scoped runs leave it where it was. 0 with `RUN_INTERVAL=off` |
| `next_run_timestamp_seconds` | gauge | | Unix time the built-in schedule next starts a full run, one `RUN_INTERVAL` after the last scheduled run, and the start itself while a startup run is due. A triggered run does not move it. 0 while `RUN_INTERVAL` is off |
| `build_info` | gauge | `version` | Always 1. `version` is the release the image was built from |

`result` is one of `complete`, `failed`, `aborted`, `timed_out`, `start_failed`, `repository_error`, `token_unavailable`, `token_failed`, `preflight_failed`, `contained`, `discovery_failed` and `discovery_empty`. The page also carries the Go runtime and process families (`go_*`, `process_*`) under the names Go's official Prometheus client uses, so stock Go dashboards work.

## Logs

The scheduler writes every line as logfmt with UTC times, whatever the container's `TZ`. Each line Renovate prints becomes one `renovate output` record with the text in `line`, so nothing a repository prints can pass for a line of the scheduler. A text over 64 KiB is cut into several records, numbered in `part`. Secrets are replaced with `[redacted]`, as [Security](hardening.md#what-the-log-hides) explains.

With `LOG_FORMAT=json`, which a run gets when `RUN_KEEP_ENV` lists it, `line` holds Renovate's JSON. In Loki, `{container="renovate"} |= "renovate output" | logfmt line | line_format "{{.line}}" | json` reads its fields.

The records of Renovate's output have the lowest level the scheduler writes, so `LOG_LEVEL` drops none of them. Every run, scheduled or started with `docker exec`, runs inside the scheduler, so all of it reaches the container log in both scheduling modes.

### The records the log rules read

The log alert rules read two records and no other line. They need `LOG_LEVEL` at `info` or `debug`. The metric rules work at any level.

Each completed run writes one `run finished` record at INFO. A run cancelled by shutdown, or refused after a halt, did not complete and writes none.

| Field | Meaning |
| --- | --- |
| `trigger` | `startup` or `interval` for a scheduled run, `external` for a `run` command |
| `scope` | `full`, or `scoped` for a run that named repositories |
| `result` | How the run ended, one of the `result` values above |
| `ok` | 1 or 0, as the `run` command reports it, so a tolerated failure is 1 |
| `tolerated` | 1 when the run failed in a way an outage causes and the failure is still tolerated, else 0 |
| `exit_code` | Renovate's exit code in the repository that ended worst, or -1 when Renovate did not run or a signal ended it |
| `repositories`, `complete` | How many repositories the run went through, and how many of them ended complete |
| `duration_ms` | How long the run took, including any wait for a rate-limited GitHub App token |

When the scheduler stops with an error, it writes one `daemon stopped` record at ERROR and exits. Its `error` field names the cause, such as invalid GitHub App settings, a key file every run could read, a data folder the scheduler cannot use, an address `METRICS_LISTEN_ADDR` cannot use, or a process that survived a run. A normal shutdown writes none.

### Other lines

These lines are for reading a run by hand. No alert rule reads them.

| Message | Level | Fields worth reading |
| --- | --- | --- |
| `container started` | INFO | `mode`, `interval`, `timeout`, `state_dir`, `socket`, `startup_run` |
| `github app key refused` | ERROR | `path`, `hint`. Every run could read the App's private key. The container stops |
| `repository not run: the github app key is not closed to it` | ERROR | `repository`, `error`, `fix`. That repository's user could read the key |
| `every run can read the github app key` | WARN | `path`, `fix`. The same with `ALLOW_READABLE_APP_KEY=true` |
| `data directory writable by others` | WARN | `path`, `hint`. Others can write to `/data` and so put a folder of their own in the place of the scheduler's |
| `state directory reachable by others` | WARN | `path`, `reach`, `hint`. Others can open `/data/drs` |
| `renovate runs do not inherit these variables` | INFO, or WARN for a request's variables | `source`, `settings`, `fix`. GitHub App mode only. Variables that are not in `RUN_KEEP_ENV` |
| `renovate runs do not get this variable` | WARN | `source`, `setting`, `fix`. `RENOVATE_TOKEN` is set beside a GitHub App |
| `a variable RUN_KEEP_ENV names is passed to renovate runs: each repository's code can read it` | WARN | `setting`, `holds`. The variable holds a GitHub token or a Redis login |
| `RUN_UID_RANGE refused`, `UID table refused`, `state directory lock refused` | ERROR | `error`, `hint`. The container stops |
| `ops listener started` | INFO | `address` |
| `httpserver: dropped the ops host entries no Host can match; the Host check stays active` | WARN | `setting` (`ALLOWED_HOSTS`), `positions`, each dropped entry's position counting from 1, never its text. The other entries still apply |
| `httpserver: host not allowed` | WARN | `host`, `reason`, `remote`, `request_id`. A request whose `Host` is not in `ALLOWED_HOSTS` got `403`, so add the name if it is your scraper or prober |
| `ops listener stopped` | ERROR | `address`, `error`. `/metrics`, `/healthz` and `/readyz` stop answering, while the scheduler keeps running |
| `github auth mode` | INFO | `mode` (`app` or `token`), and `app_id` and `installation_id` for an App |
| `github app configuration invalid` | ERROR | `error`, `hint`. The container stops |
| `github app installation resolved` | INFO | `installation_id`. Logged when `GITHUB_APP_INSTALLATION_ID` is unset, with the first token, and again with the first token after a reinstall gives the installation a new ID |
| `github app installation token issued` | INFO | `trigger`, `installation_id`, `expires_at` |
| `github app token request failed` | ERROR | `trigger`, `error`, `hint`. The run fails and Renovate does not start |
| `github app installation token not revoked; it ends at its expiry` | WARN | `trigger`, `expires_at`, `error`. GitHub did not take back a finished run's token, which stays good until `expires_at` |
| `github app installation repositories not listed` | ERROR, or WARN while an outage is tolerated | `trigger`, `error`, `hint` |
| `repository not in the github app installation` | ERROR | `trigger`, `repository`, `fix` |
| `renovate run delayed: github app token rate-limited` | WARN | `trigger`, `error`, `retry_after`. GitHub rate-limited the token request. The run asks again after `retry_after` and starts then. The wait is not a failure |
| `renovate run skipped: github app token unavailable` | WARN, or ERROR once such failures have lasted 2h | `trigger`, `error`, `failing_for`. GitHub kept failing or did not answer the token request, see [Repository errors](#repository-errors) |
| `forgeapi credential refresh` | INFO or WARN | `family`, `instance`, `state`, `status`, `failure`. One line per token request the scheduler sends, after its retries, with the final status, `0` when GitHub never answered. WARN when no token came of it, except a rate-limited request, which logs INFO. After a reinstall the line also carries `installation` (the old ID) and `found` (the new one) |
| `forgeapi request` | WARN | `op`, `status`, `kind`, `attempt`, `error` and forgeapi's other request fields. One line per failed request to GitHub during a token request or installation lookup, each retry included. A request that succeeds logs below WARN |
| `startup run skipped: the last scheduled run succeeded within the interval` | INFO | `last_success`, `interval` |
| `renovate run starting` | INFO | `trigger`, `repos`, `timeout` |
| `renovate run complete` | INFO | `trigger`, `duration_ms` |
| `repository finished` | INFO | `trigger`, `repository`, `result`, `exit_code`, `duration_ms`. One line per repository |
| `discovery gave no repository list` | ERROR | `trigger`, `error`. Renovate could not list your repositories, so the run failed |
| `discovery listed no repository` | WARN | `trigger`, `fix`. The run ends well with `result=discovery_empty` |
| `discovery uses this filter; each repository's run gets one that names it alone` | INFO | `trigger`, `setting` |
| `drs replaces this setting on the pass's runs` | WARN | `trigger`, `setting`. See [Renovate's own settings](configuration.md#renovates-own-settings) |
| `renovate pass ran out of time` | ERROR | `trigger`, `timeout`, `repos_left`, the repositories the next full run begins with |
| `repository state removed` | INFO | `trigger`, `repository`, `uid`. The App is no longer installed on that repository, so its folder went |
| `repositories whose last run was contained run last` | INFO | `trigger`, `repositories`, how many |
| `cannot record the complete run; after a restart the last-success metric starts from the last record the volume kept` | WARN | `path`, `error` |
| `cannot record the run outcome; the next boot judges the schedule by the last record the volume kept` | WARN | `path`, `error` |
| `renovate run failed` | ERROR | `trigger`, `duration_ms`, `error`, and `likely_cause` and `fix` after a heap exhaustion |
| `renovate run ended in a repository error` | WARN, or ERROR once such failures have lasted 2h | `trigger`, `duration_ms`, `error`, `likely_cause`, `fix`, `failing_for`. See [Repository errors](#repository-errors) |
| `renovate runs recovered` | INFO | `trigger`, `scope`, `failing_for`. The first good run after repository errors or token outages |
| `renovate run timed out` | ERROR | `trigger`, `duration_ms`, `timeout` |
| `state directory preflight failed`, `runtime directory preflight failed`, `repository state directory preflight failed` | ERROR | `path`, `error`, `hint`. The container stops |
| `repository state folder preflight failed` | ERROR | `trigger`, `repository`, `error`, `fix`. That repository did not run |
| `cannot start the ops listener` | ERROR | `error`. The container stops |
| `halting run admission: a run's processes were not proven gone` | ERROR | `trigger`, `error`. The container stops, and its restart ends what was left |
| `trigger request rejected` | WARN | `repos`, `reason` |
| `run cancelled by shutdown` | WARN | `stage`, `trigger`, `repos` |
| `http` | INFO, or DEBUG for `/metrics`, `/healthz` and `/readyz` | `method`, `path`, `status`, `duration_ms`, `request_id`. One line per request to the metrics listener |

A `docker exec` run's own command writes `triggered run accepted`, `triggered run started`, then `triggered run complete`, `triggered run tolerated a failure` (WARN, exit 0) or `triggered run failed`. It writes them to the log of whatever ran it and exits with the run's result.

## Alerting

Load `alerts/promql.yaml` into Prometheus or the Mimir ruler, or `alerts/logql.yaml` into Loki's ruler, not both. They hold the same alerts under the same names, so both loaded would notify twice. `RenovateDown` exists only in `alerts/promql.yaml`, and covers a stopped scheduler too. `RenovateDaemonStopped` exists only in `alerts/logql.yaml`, where it covers a scheduler that stopped with an error. [Loading metric alert rules](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#loading-metric-alert-rules) and [Loading an app's alert rules](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#loading-an-apps-alert-rules) show how. Both files work with the built-in schedule and with your own scheduler, because every run happens in the scheduler.

| Alert | Fires when | Severity |
| --- | --- | --- |
| `RenovateDown` | Prometheus has not scraped the metrics page for 5 minutes | warning |
| `RenovateRunFailed` | the latest run of a scope, full or scoped, failed | warning |
| `RenovateNoRecentRun` | in `alerts/promql.yaml`, no complete full run by `renovate_scheduler_run_deadline_timestamp_seconds` plus 15 minutes, or, while that deadline is 0, none in 14 hours. In `alerts/logql.yaml`, no complete full run in 14 hours | warning |
| `RenovateDaemonStopped` | the scheduler logged `daemon stopped` and exited | warning |

Thresholds and the `severity` labels are starting points. The 14-hour window of `RenovateNoRecentRun` applies in `alerts/logql.yaml` always, and in `alerts/promql.yaml` only while the run deadline reads 0, so with the built-in schedule the metric rule needs no change. Set the window to at least twice the sum of your `RUN_INTERVAL` and `RUN_TIMEOUT`. With your own scheduler, use twice its cadence plus `RUN_TIMEOUT`. In `alerts/promql.yaml` it is written as `50400` seconds. Change the `container` selector to the label your log collector sets, and keep the scrape job name `renovate` that `RenovateDown` reads. `RenovateNoRecentRun` finds the scheduler's targets through `renovate_scheduler_build_info`, under any job name.

### Notes on each alert

`RenovateRunFailed` fires while the latest run of a scope failed and clears with the next good run of that scope. Full runs and scoped runs are watched apart, so a good scoped run does not clear a failed full run. A tolerated failure counts as good, as [Repository errors](#repository-errors) explains. The record's `result` field, or the `renovate_scheduler_last_run_result` series, names the cause, and the run's ERROR line has the detail. A normal shutdown lets the current run finish, so a redeploy fires it only if that run then fails. In `alerts/promql.yaml` it also clears at a restart, because a scope's series come back only with its next run.

`RenovateNoRecentRun` fires when no complete full run has finished in time. Runs scoped to repositories do not count, so frequent scoped runs cannot hide a full pass that stopped. A tolerated run is not a complete run, so one such run doubles the gap the rule sees. In `alerts/promql.yaml` it has two arms, and `renovate_scheduler_run_deadline_timestamp_seconds` picks one. While the deadline is above 0, which is the built-in schedule, the rule turns pending 15 minutes after the deadline passes and fires after its 30-minute `for`. The scheduler works the deadline out from `RUN_INTERVAL` and `RUN_TIMEOUT`, so this arm has no window to change. The deadline holds two intervals, so one failed or tolerated full run between two complete ones does not reach it. While the deadline reads 0, with `RUN_INTERVAL=off`, the rule fires when no complete full run has finished in 14 hours, and a container with no complete full run on record counts from its start. Load the rule file of the release you run, because an older image serves no deadline and neither arm can fire. `alerts/logql.yaml` has the 14-hour window only. The window arms fire on silence, so they also catch a scheduler of your own that stopped calling `run` and, in `alerts/logql.yaml`, logs that stopped reaching Loki.

`RenovateDaemonStopped` fires once per stop, at the `daemon stopped` record. A stop with no record, such as a killed container, leaves it quiet, and `RenovateNoRecentRun` reports that later. `RenovateDown` covers both cases in `alerts/promql.yaml`.

## Dashboard

[`grafana-dashboard.json`](../grafana-dashboard.json) imports as the Renovate Scheduler dashboard. It reads the metrics above from a Prometheus data source and needs Grafana 13.2 or newer. Its charts and run tiles need no setting beyond `METRICS_LISTEN_ADDR` and a scrape of the page, under any job name. When you run more than one scheduler, the Scheduler variable picks the instance to show. It has one page of three rows:

- Needs attention appears only while `RenovateRunFailed`, `RenovateNoRecentRun` or `RenovateDown` fires, with one tile per rule. Each tile reads its rule's `ALERTS` series, which Prometheus and the Mimir ruler store beside your metrics. The row stays hidden while those rules are not loaded. `RenovateDown` matches the job name `renovate`, so name your scrape job that or edit the rule.
- Runs shows whether the latest full run passed and when the last complete one ended. It also shows when the next scheduled full run starts, when the next complete one is due and since when full runs have been failing. Its Last run of each scope table has one row per scope. It shows how the latest run ended, Renovate's exit code, the run time and the end time.
- History charts the completed runs by scope and result, one bar per hour or a longer slot on a long range, with the totals for the selected range in the legend. A slot near a container restart, a failed scrape or a scrape outage can show fewer or more than happened. It also charts how long the latest run of each scope took.

The panels read `last_run_ok`, `last_run_result`, `last_run_exit_code`, `last_run_duration_seconds`, `last_run_timestamp_seconds`, `last_success_timestamp_seconds`, `failing_since_timestamp_seconds`, `next_run_timestamp_seconds`, `run_deadline_timestamp_seconds` and `runs_total`. The Scheduler variable reads `build_info`.

The Runs by result chart in History also reads `process_start_time_seconds` to find a container restart. Keep the `process_*` series in your scrape, or the slot of a restart shows fewer runs than happened.

After a start, the Last full run tile reads No run yet and each scope's table row stays empty until that scope's first completed run. With `RUN_INTERVAL=off`, Next full run and Next full run due read No schedule, because your own scheduler sets the pace. Next full run reads a time in the past while a full run runs. A tile that reads Not scraped means Prometheus has no fresh sample from the scheduler.

The dashboard is versioned with the image, and the `grafana-dashboard.json` of release `<tag>` matches the metrics that image serves. Each release attaches it with its checksum at `https://github.com/cplieger/docker-renovate-scheduler/releases/download/<tag>/grafana-dashboard.json`. Each image publish also pushes it as the OCI artifact `ghcr.io/cplieger/docker-renovate-scheduler/dashboard:<tag>`.

[Importing an app's dashboard](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#importing-an-apps-dashboard) shows how to load it into Grafana. The file sets `metadata.name` to `docker-renovate-scheduler`, which Grafana uses as the dashboard UID. Importing a newer copy over the old one updates it in place.

## Repository errors

The scheduler runs Renovate with `RENOVATE_EXIT_CODE_FOR_ERRORS=true`, so a repository that ends in an error exits with a code that names it. The other repositories still run, so their updates land:

| Exit code | The repository ended in |
| --- | --- |
| 3 | a Renovate system error, such as a full disk |
| 4 | a platform error, such as a rate limit or credentials the platform rejected |
| 5 | a configuration error |
| 6 | a temporary error |
| 7 | an external host error, a lockfile error or missing credentials, such as a platform outage or a clone or push the platform refused |
| 8 | an unknown error |

A platform outage causes most of these, so one is not yet a failure. The scheduler logs `renovate run ended in a repository error` at WARN with that `likely_cause`, leaves health as it was, and the `run` command exits 0. A GitHub App token request that GitHub keeps failing or does not answer is treated the same way, logged as `renovate run skipped: github app token unavailable`. A rate-limited token request is not a failure at all: the run waits out the rate limit and then starts, logged as `renovate run delayed: github app token rate-limited`. A rejected key, a missing installation or a proxy that refuses its login still fails at once. So does an outage that stops Renovate before its first repository, during its own start-up calls to the platform: Renovate exits 1 then, like any other Renovate failure.

Each of these lines carries `failing_for`, how long such failures have lasted. Once that reaches 2 hours with no good run in between, the same line is written at ERROR instead, and that run fails: health turns unhealthy, the `run` command exits 1 and `RenovateRunFailed` fires. Each failing run after it fails too, until a good one. The first failing run of a series is always a warning, however long it ran. At an hourly cadence the third failing run is the first to fail, or the second when the built-in schedule's first two failing runs take an hour or more together. With the 6-hour default it is the second. Full runs and runs scoped to repositories keep separate clocks, so frequent good scoped runs cannot reset the full run's clock: its ERROR line and exit code still report the fault. Health follows the last run, though, so a good scoped run turns it healthy again. A restart starts the clock again. The first good run after such failures logs `renovate runs recovered` with how long they lasted.

Renovate's `Repository finished` line names the repository and its `result`, such as `external-host-error`.

## Knowing the app is alive

| Route | Method | Port | Login | Answers |
| --- | --- | --- | --- | --- |
| `/healthz` | `GET`, `HEAD` | `METRICS_LISTEN_ADDR`, unset by default | none | `200 {"status":"ok"}`, or `503 {"status":"unhealthy","reasons":[...]}` |
| `/readyz` | `GET`, `HEAD` | the same port | none | `200 {"status":"ok"}` once the container has started, whether or not GitHub answers, or `503 {"status":"unhealthy","reasons":[...]}` from the start of a shutdown |
| `/metrics` | `GET` | the same port | none, so keep the port on your network | Prometheus text format |

**What healthy means.** The last completed run succeeded, or failed in a way that is still tolerated, and the container is not shutting down. With the built-in schedule, the container is also unhealthy from start until a due startup run succeeds. It is unhealthy too when no run has finished for twice `RUN_INTERVAL` plus `RUN_TIMEOUT`, 13 hours at the defaults. `/healthz` names which of these failed in `reasons`. GitHub being unreachable makes the container unhealthy only once the failures it causes have lasted 2 hours. [How it works](how-it-works.md#health) explains how the container decides.

**Docker health.** The image checks itself every 30 seconds with `docker-renovate-scheduler health`, which reads the health file the app refreshes at `/run/drs/healthy`. Docker marks the container unhealthy after 3 failures, and allows 10 minutes after a start. Docker's health status notifies nobody on its own, and Docker does not restart an unhealthy container.

**Who is told.**

| You run | A dead app | A wedged app |
| --- | --- | --- |
| Prometheus with this app's rules | `RenovateDown` | `RenovateNoRecentRun`, and `/healthz` turns 503 |
| Loki only | `RenovateDaemonStopped` when it stopped with an error, else `RenovateNoRecentRun` | `RenovateNoRecentRun` |
| Docker or Unraid only | an uptime prober on `/healthz`, or something that watches Docker health | the same |

**Probing from outside.** The app opens no port unless `METRICS_LISTEN_ADDR` is set, so nothing outside the container can probe it until then. Watch Docker health, or set `METRICS_LISTEN_ADDR` and probe its `/healthz`. Check `GET http://<host>:<port>/healthz` and pass on status 200 only, without matching the body. Use a 5-second timeout, check every 60 seconds, alert after 3 failures, and wait 10 minutes after a first start.

**With your own scheduler**, no deadline applies, because the container cannot know your schedule. Alert on your scheduler's own job result: the `run` command exits 1 when the run fails.
