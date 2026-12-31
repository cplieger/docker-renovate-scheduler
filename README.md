# docker-renovate-scheduler

[![Image Size](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/docker-renovate-scheduler/badges/size.json)](https://github.com/cplieger/docker-renovate-scheduler/pkgs/container/docker-renovate-scheduler) [![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](https://github.com/cplieger/docker-renovate-scheduler/pkgs/container/docker-renovate-scheduler) [![base: renovate/renovate](https://img.shields.io/badge/base-renovate%2Frenovate-1A1F6C)](https://github.com/cplieger/docker-renovate-scheduler/blob/main/Dockerfile) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/docker-renovate-scheduler/badges/mutation.json)](https://github.com/cplieger/docker-renovate-scheduler/issues?q=label%3Agremlins-tracker) [![SBOM](https://img.shields.io/badge/SBOM-SPDX-1D4ED8)](https://github.com/cplieger/docker-renovate-scheduler/releases)

<!-- hub-overview BEGIN -->
> **This project is archived and gets no more updates.** Use Renovate's own image, `renovate/renovate`, and start it from the scheduler you already have. For a GitHub App on github.com, [`plain/`](https://github.com/cplieger/docker-renovate-scheduler/tree/dev/plain) holds the small script that took this program's place on my server, with a compose file and the steps. For everything else, see [Renovate's own guide](https://docs.renovatebot.com/getting-started/running/). The images stay available.

docker-renovate-scheduler runs your self-hosted [Renovate](https://github.com/renovatebot/renovate) in one always-on container, on a schedule or when your own scheduler asks, with no cron job. It is Renovate's official image plus a scheduler. It opens no port unless you ask for a metrics page, and it does not answer webhooks.

![The bundled Grafana dashboard showing the last full run passed, the last complete full run and the failing state, a table of the last run of each scope, and charts of the runs by result and the run time over 7 days](docs/images/header.png)

## What it does

docker-renovate-scheduler keeps dependency pull requests coming from your Renovate bot:

- Runs Renovate every 6 hours by default. A restart or update after a good run neither adds a run nor delays the next.
- Starts a run when you ask, for every repository or only the ones you name.
- Runs one pass at a time and queues the rest.
- Keeps clones and caches on `/data` between runs.
- Tells you when runs fail or stop, through alert rules for Prometheus and Loki.

## Who it is for

docker-renovate-scheduler is built for people who self-host Renovate on a Docker host, next to their other always-on containers. Your `RENOVATE_*` settings go to Renovate unchanged, so it works with the platforms Renovate supports. You need a bot account's token, or a GitHub App on github.com, and at least 3 GB of memory.

Other ways to run Renovate suit other setups:

- Consider the [Mend Renovate App](https://github.com/apps/renovate) if your repositories are on GitHub and you would rather host nothing.
- Consider [Mend Renovate Community Edition](https://github.com/mend/renovate-ce-ee) if you want Renovate to answer webhooks and handle merged PRs ahead of scheduled jobs.
- Consider [renovatebot/github-action](https://github.com/renovatebot/github-action) if you want Renovate on GitHub Actions runners.

docker-renovate-scheduler is free software under the Apache-2.0 license.
<!-- hub-overview END -->

## Quick start

The image is on GitHub Container Registry and on Docker Hub as `cplieger/docker-renovate-scheduler`, for `amd64` and `arm64`. This is the [`compose.yaml`](compose.yaml) in this repository.

```yaml
services:
  renovate:
    image: ghcr.io/cplieger/docker-renovate-scheduler:latest
    container_name: renovate
    restart: unless-stopped
    stop_grace_period: 10m  # lets a run in progress finish when the container stops

    environment:
      RUN_INTERVAL: "6h"  # time between runs, or "off" to wait for your own scheduler
      LOG_FORMAT: "json"  # Renovate's own setting, for JSON logs a log collector can read
      # Every RENOVATE_* setting goes to Renovate unchanged.
      RENOVATE_PLATFORM: "github"
      RENOVATE_AUTODISCOVER: "true"  # or list the repositories in RENOVATE_REPOSITORIES
      RENOVATE_TOKEN: "${RENOVATE_TOKEN}"  # the bot account's token, set in .env
      RENOVATE_GITHUB_COM_TOKEN: "${RENOVATE_GITHUB_COM_TOKEN}"  # a github.com token for changelogs and rate limits, set in .env
      RENOVATE_PERSIST_REPO_DATA: "true"  # later runs fetch the repositories instead of cloning them again
      RENOVATE_REPOSITORY_CACHE: "enabled"
      RENOVATE_X_SQLITE_PACKAGE_CACHE: "true"  # keeps the package cache from growing until runs fail

    volumes:
      # Create ./data and run "sudo chown 12021:0 data" before the first start,
      # or the container restarts in a loop.
      - "./data:/data"
```

1. In the folder that holds `compose.yaml`, create the data folder and give it to the container's user with `mkdir data && sudo chown 12021:0 data`.
2. Create a file named `.env` in the same folder with the bot account's token:

   ```sh
   RENOVATE_TOKEN=your-bot-token
   ```

3. If your repositories are not on github.com, set `RENOVATE_PLATFORM` and the settings your platform needs, as [Renovate's authentication docs](https://docs.renovatebot.com/getting-started/running/#authentication) describe.
4. In that case, also add a read-only github.com token to `.env` as `RENOVATE_GITHUB_COM_TOKEN`. Renovate uses it for changelogs and to stay under GitHub's rate limit.
5. Run `docker compose up -d`.

Run `docker logs renovate`. You should see `container started`, then `renovate run complete` once the first run ends, which can take several minutes. If you see `base directory preflight failed`, the `data` folder does not belong to user 12021, so repeat step 1.

## Configuration reference

The scheduler reads these settings once at start, so recreate the container after a change. Everything else is Renovate's own configuration, as `RENOVATE_*` variables or a `config.js` like [`config.js.example`](config.js.example), documented in Renovate's [self-hosted configuration](https://docs.renovatebot.com/self-hosted-configuration/).

| Variable | Description | Default |
| --- | --- | --- |
| `RUN_INTERVAL` | Time between runs, such as `1h` or `30m`. `off` waits for your own scheduler, such as a cron job, to start each run | `6h` |
| `RUN_TIMEOUT` | Longest time one run may take before it is stopped and fails | `1h` |
| `LOG_LEVEL` | `debug`, `info`, `warn` or `error`. Renovate also takes `trace` and `fatal`. Any other value stops Renovate. Log alert rules need `info` or `debug` | `info` |
| `METRICS_LISTEN_ADDR` | Address for a Prometheus metrics page, `/healthz` and `/readyz`, such as `:9470`. Empty opens no port. An unusable address stops the container at start | _(unset)_ |
| `ALLOWED_HOSTS` | Comma-separated `Host` names or IPs the port serves, such as `renovate`. Unset, only the container's own requests pass. A bad entry is dropped and logged | _(unset)_ |
| `GITHUB_APP_ID` | Your GitHub App's ID. With `GITHUB_APP_PRIVATE_KEY_FILE`, every run gets a fresh App installation token instead of `RENOVATE_TOKEN` | _(unset)_ |
| `GITHUB_APP_PRIVATE_KEY_FILE` | Absolute path inside the container to the App's private key file, such as a read-only mount | _(unset)_ |
| `GITHUB_APP_INSTALLATION_ID` | The installation to use. Unset, the scheduler uses the App's only installation | _(unset)_ |

Leave the three `GITHUB_APP_*` settings unset to keep using `RENOVATE_TOKEN`. [GitHub App authentication](docs/configuration.md#github-app-authentication) explains when an App is worth it and how to set one up. [Settings](docs/configuration.md#settings) says how the scheduler treats `trace` and `fatal`.

Unless you set it, Renovate runs with `RENOVATE_EXIT_CODE_FOR_ERRORS=true`, so Renovate exits with an error code when a repository ends in an error, such as a refused clone. Most come from a platform outage. The scheduler logs them as warnings and reports a failed run only once they have lasted 2 hours. [Renovate's own settings](docs/configuration.md#renovates-own-settings) has the details and how to turn it off.

| Mount | Description |
| --- | --- |
| `/data` | Clones, caches, installed tools and the record of the last run. The container stops at start when its user cannot write here |
| `/usr/src/app/config.js` | Optional Renovate `config.js`, if you prefer a file to `RENOVATE_*` variables |
| Your choice, such as `/run/secrets/github-app.pem` | Optional GitHub App private key, read-only, named by `GITHUB_APP_PRIVATE_KEY_FILE` |

To start a run yourself, run `docker exec renovate docker-renovate-scheduler run`, or add repository names after `run` to process only those.

Keep the container's default user, UID 12021. Under another user, Renovate cannot write its tool caches, so its PRs arrive without updated lockfiles unless you add the cache settings in [Running as another user](docs/configuration.md#running-as-another-user). [Configuration](docs/configuration.md) also covers both scheduling modes, an Ofelia example and the memory a run needs.

## Security

The image opens no port and runs no web server unless `METRICS_LISTEN_ADDR` is set. That listener serves only `/metrics`, `/healthz` and `/readyz`, with no login, so keep it on your network. The `run` command talks to the scheduler through a Unix socket in `/tmp`. Only the container's own user can open it, and only from inside the container. The container runs as Renovate's non-root user, UID 12021.

The scheduler never logs your platform token, a GitHub App token or the App's private key. A `run` command sends its environment, which can include the token, to the scheduler through that socket only. Renovate starts from a list of arguments, with no shell. The image removes the `docker` command-line tool from Renovate's base image, so Renovate's `binarySource=docker` mode is not supported. [Security](docs/hardening.md) lists what the image contains.

## Troubleshooting

The healthcheck reads a health file the scheduler refreshes after each run. Unhealthy means the last run failed, and the next good run makes it healthy again. Repository errors and GitHub App token outages make it unhealthy only once they have lasted 2 hours. With the built-in schedule, it also turns unhealthy when no run finishes within twice `RUN_INTERVAL` plus `RUN_TIMEOUT`, 13 hours at the defaults. An unhealthy container notifies nobody. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) says what does.

- The container restarts with `base directory preflight failed`. The `data` folder does not belong to user 12021, so repeat step 1 of the quick start.
- A run fails with `exit status 134` and a `likely_cause` field. Node most likely ran out of heap memory. Set `mem_limit` to 3g or more and keep `RENOVATE_X_SQLITE_PACKAGE_CACHE=true`, as [Memory and the package cache](docs/configuration.md#memory-and-the-package-cache) explains.
- A `docker exec` run fails with `cannot reach the scheduler daemon`. It ran as another user, so run it as the container's user and set Ofelia's `user` label to match.
- Renovate's PRs fail CI on a stale `go.sum` or `package-lock.json`. The container runs as another user, so see [Running as another user](docs/configuration.md#running-as-another-user).
- A scrape or a health probe gets `403` with `host_not_allowed`, and the log shows `httpserver: host not allowed` with the `host` it sent. Add that name or address to `ALLOWED_HOSTS`.
- A run is cut off when the container is recreated. Raise `stop_grace_period` above your slowest run, as [Shutdown](docs/how-it-works.md#shutdown) explains.

## Monitoring

docker-renovate-scheduler logs one `run finished` record per run and can serve a Prometheus metrics page when `METRICS_LISTEN_ADDR` is set. Alert rules for Prometheus and for Loki ship in [`alerts/`](alerts/), and you load one of the two files. [`grafana-dashboard.json`](grafana-dashboard.json) is a dashboard of the runs for Grafana 13.2 or newer. The image also has a Docker healthcheck. [Monitoring and alerts](docs/monitoring.md) lists the rules, what the healthcheck proves and who tells you the schedule stopped.

## Documentation

- [Configuration](docs/configuration.md) covers every setting, GitHub App sign-in, both scheduling modes, Ofelia, another user and the memory a run needs.
- [How it works](docs/how-it-works.md) explains the queue, the schedule, shutdown and the health rules.
- [Monitoring and alerts](docs/monitoring.md) lists the metrics, the `run finished` record, both rule files, the dashboard, and who tells you the schedule stopped.
- [Security](docs/hardening.md) covers what the container accepts and what the image contains.

## Credits

This image packages [Renovate](https://github.com/renovatebot/renovate) by [Mend.io](https://www.mend.io/) (AGPL-3.0). All credit for the dependency-update engine goes to its maintainers. This project adds the scheduler. It also installs a Go toolchain every user can run, so Renovate can update Go modules when the container runs as another user.

## Contributing

Issues and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Disclaimer

This project is built with care and follows security best practices, but it is intended for personal / self-hosted use. No guarantees of fitness for production environments. Use at your own risk.

This project was built with AI assistance. The human maintainer defines architecture, supervises implementation, and makes all final decisions.

## License

Apache-2.0. See [LICENSE](LICENSE). The image carries the license text of every bundled component under `/usr/share/licenses/`.

The runtime base is the official `renovate/renovate` image, which packages [Renovate](https://github.com/renovatebot/renovate) under AGPL-3.0. The version and digest that base is pinned to are in the Dockerfile's `FROM` line, and Renovate's license and the corresponding source for that version are in the upstream repository at the matching release tag (`https://github.com/renovatebot/renovate/releases/tag/<version>`). The build applies no patches to Renovate, so this repository's Dockerfile is the complete record of what it adds to that image (the scheduler binary and a Go toolchain) and what it removes from it (the unused `docker` CLI).
