# How docker-renovate-scheduler works

This page explains how the image is built, how a run goes through your repositories one by one, how runs are started and queued, what happens when the container stops and when it reports unhealthy. It is for readers who want to know why the container behaved as it did. The settings are in [Configuration](configuration.md).

## Built on Renovate's own image

Renovate is a Node.js application that runs `git` and, to update lockfiles, the package managers of each language. So this image starts from the official `renovate/renovate` image, the default variant Renovate recommends for most users, and adds the scheduler binary.

It also adds Go, Node.js with npm, and Python with uv. The image is read-only while it runs, so Renovate cannot install a tool then and uses the ones in the image. [The tools in the image](configuration.md#the-tools-in-the-image) shows how to add another one.

The image removes the `docker` command-line tool that the base image carries. Renovate uses it only with `binarySource=docker`, which is [deprecated upstream](https://github.com/renovatebot/renovate/discussions/40742) and not supported by this image. Removing the unused program also removes the security findings that image scanners report against it.

## One pass, one Renovate per repository

A full run first asks which repositories there are, then goes through them one after the other:

1. The scheduler starts Renovate once to list your repositories, by your own autodiscover settings or your fixed list. This start updates nothing.
2. For each repository it makes sure of the user number and the folder, and in GitHub App mode gets a token for that repository alone.
3. It starts Renovate for that repository as that user, waits for the end, ends every process that is left and withdraws the token.
4. At the end it writes one `run finished` record for the whole pass, with the number of repositories and how many ended complete.

A run that names repositories skips the first step. [Security](hardening.md) explains why the repositories are kept apart and what stays shared.

`RUN_TIMEOUT` is the time for the whole pass, and `RUN_REPO_TIMEOUT`, 15 minutes by default, the time for one repository. When the time for the pass is up, the log names the repositories that are left, and the next full pass begins with them. A repository whose processes the scheduler once could not end runs last from then on, until it ends complete.

One failed repository does not stop the others. The pass takes the worst result of its repositories. Only when GitHub refuses the token of two repositories in a row, or does not answer, does the pass end early.

| Command | What it does |
| --- | --- |
| `daemon` | The default. Starts every Renovate, listens on the socket and keeps the built-in schedule when `RUN_INTERVAL` is a duration |
| `run [repo ...]` | Asks for one run, waits, and exits 0 or 1 with its result. The request carries the environment and any repository names for Renovate |
| `health` | The healthcheck. It reads the health file |

The `run` command is a small client. It sends its request to the scheduler over the socket `/run/drs/trigger/trigger.sock`, then waits. So Renovate's output and the scheduler's own lines reach the container log whoever asked for the run. The scheduled runs and every `run` request share one queue, served one at a time in arrival order. [Your own scheduler](configuration.md#your-own-scheduler) has the queue's rules.

## The schedule

With the built-in schedule, the scheduler records each scheduled run and its result in `/data/drs/last-run`. At start it runs Renovate when no successful scheduled run finished within one `RUN_INTERVAL`, and otherwise waits until one interval after the last run. A failed last run is due again at start. [The built-in schedule](configuration.md#the-built-in-schedule) has the details.

## Shutdown

When the container receives `SIGTERM` or `SIGINT`, from a `docker stop` or a recreate, the scheduler stops taking requests and lets the Renovate that is running finish its repository:

- The pass ends after that repository. The repositories that are left wait for the next pass.
- Each waiting request is cancelled, and so is a run that has not started Renovate yet, such as one waiting out a GitHub App token rate limit.
- The `run` commands of cancelled runs receive `cancelled: scheduler shutting down` and exit 1, so your scheduler reports a failed job instead of waiting forever.

Docker stops the container when the process exits or when `stop_grace_period` runs out, whichever comes first. A shorter grace period kills the run in the middle of its work. The example `compose.yaml` gives it 16 minutes, so it always finishes:

```yaml
services:
  renovate:
    stop_grace_period: 16m  # one repository's 15 minutes, and the clean-up
```

The container stops as soon as the repository is done, mostly long before that. With a longer `RUN_REPO_TIMEOUT`, raise it too.

The scheduler ends every process a run leaves behind, also when the run stopped the helper that watches it. When one cannot be ended, the scheduler logs `halting run admission` at ERROR, refuses further runs and exits with an error. This happens whatever the run's result. The container's restart then ends what was left.

## Health

The scheduler keeps its health verdict in memory and writes a copy to the health file `/run/drs/healthy` each time the verdict is set, at start and after each run. The healthcheck runs `docker-renovate-scheduler health`, which reads that file. With `METRICS_LISTEN_ADDR` set, `/healthz` on that address reads the verdict in memory and names the failed check. Nothing tells you about an unhealthy container unless something watches Docker health or probes `/healthz`. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) lists the answers and who is told.

With the built-in schedule, the container starts unhealthy and turns healthy after the first successful run. When the record on `/data` shows a successful run within the last interval, the startup run is skipped and the container starts healthy. A failed run makes it unhealthy, and the next good run makes it healthy again.

A healthy verdict that no run has renewed within `2 x RUN_INTERVAL + RUN_TIMEOUT` also counts as unhealthy, so a stopped schedule shows as an unhealthy container instead of a quiet one. With the defaults that is 13 hours. The metrics page serves a deadline for the next complete full run as `renovate_scheduler_run_deadline_timestamp_seconds`, twice the sum of `RUN_INTERVAL` and `RUN_TIMEOUT` after the last one. So `RenovateNoRecentRun` also catches full runs that keep failing while good scoped runs keep the container healthy.

With your own scheduler, the container starts healthy, because nothing has failed yet. Each run sets the verdict, and no deadline applies, so a container that waits a long time between runs stays healthy.

A Renovate that fails before it reaches its repository, for example after a missing module in the base image, counts as a failed run. The scheduler logs `renovate run failed`, the `run` command exits 1 and the container turns unhealthy. During shutdown the container reports unhealthy.

A run in which a repository ends in an error, or that gets no GitHub App token because GitHub keeps failing or does not answer, is different. A platform outage causes most of these, so the scheduler logs a warning, leaves health as it was and the `run` command exits 0. Once such failures have lasted 2 hours with no good run in between, the warning becomes an ERROR line, the container turns unhealthy and the `run` command exits 1. The first failing run of a series is always a warning, however long it ran. The first good run after them logs `renovate runs recovered`.

Full runs and runs that name repositories keep separate clocks, and a restart starts the clock again. [Repository errors](monitoring.md#repository-errors) lists the log lines.

The image sets a 10-minute start period. Docker reports the container healthy as soon as one check passes inside that window. A start that is truly broken shows `starting` for up to 10 minutes before it turns unhealthy. To see that sooner, add a `healthcheck:` block to your compose file that sets only a shorter `start_period`. The image keeps its own test, interval, timeout and retries.
