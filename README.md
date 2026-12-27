# docker-renovate-scheduler

[![Image Size](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/docker-renovate-scheduler/badges/size.json)](https://github.com/cplieger/docker-renovate-scheduler/pkgs/container/docker-renovate-scheduler) [![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](https://github.com/cplieger/docker-renovate-scheduler/pkgs/container/docker-renovate-scheduler) [![base: renovate/renovate](https://img.shields.io/badge/base-renovate%2Frenovate-1A1F6C)](https://github.com/cplieger/docker-renovate-scheduler/blob/main/Dockerfile) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/docker-renovate-scheduler/badges/mutation.json)](https://github.com/cplieger/docker-renovate-scheduler/issues?q=label%3Agremlins-tracker) [![SBOM](https://img.shields.io/badge/SBOM-SPDX-1D4ED8)](https://github.com/cplieger/docker-renovate-scheduler/releases)

<!-- hub-overview BEGIN -->
docker-renovate-scheduler runs your self-hosted [Renovate](https://github.com/renovatebot/renovate) in one always-on container, on a schedule or when your own scheduler asks, with no cron job. It does not answer webhooks.

![The bundled Grafana dashboard showing the last full run passed, the last complete full run and the failing state, a table of the last run of each scope, and charts of the runs by result and the run time over 7 days](docs/images/header.png)

## What it does

docker-renovate-scheduler keeps dependency pull requests coming from your Renovate bot:

- Runs Renovate every 6 hours by default, and a restart does not disturb the rhythm.
- Starts a run when you ask, for all repositories or the ones you name.
- Keeps your repositories apart, so code in one cannot reach the others or your GitHub App's key.
- Keeps clones and caches on `/data` between runs.
- Tells you when runs fail or stop, through alert rules for Prometheus and Loki.

## Who it is for

docker-renovate-scheduler is built for people who self-host Renovate on a Docker host. It works best with a GitHub App on github.com, because each repository then gets a token of its own. A bot account's token works too, on every platform Renovate supports. You need one of the two and at least 3 GB of memory.

Other ways to run Renovate suit other setups:

- Consider the [Mend Renovate App](https://github.com/apps/renovate) if your repositories are on GitHub and you would rather host nothing.
- Consider [Mend Renovate Community Edition](https://github.com/mend/renovate-ce-ee) if you want Renovate to answer webhooks.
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
    stop_grace_period: 16m  # lets the repository in progress finish when the container stops

    # Required for the isolation between repositories: the scheduler starts each
    # repository's Renovate run as a user of its own, which takes these three
    # capabilities and no other.
    read_only: true
    cap_drop: [ALL]
    cap_add: [SETUID, SETGID, CHOWN]
    security_opt: ["no-new-privileges:true"]
    ipc: none
    tmpfs:
      - "/run/drs:mode=0700"

    environment:
      RUN_INTERVAL: "6h"  # time between runs, or "off" to wait for your own scheduler
      GITHUB_APP_ID: "123456"
      GITHUB_APP_INSTALLATION_ID: "12345678"
      GITHUB_APP_PRIVATE_KEY_FILE: "/run/secrets/app.pem"
      # A Renovate setting config.js cannot hold, such as LOG_FORMAT or a
      # RENOVATE_X_* experimental one, goes here, with its name in
      # RUN_KEEP_ENV so the runs inherit it.
      LOG_FORMAT: "json"  # Renovate's own setting, for JSON logs a log collector can read
      RENOVATE_X_SQLITE_PACKAGE_CACHE: "true"  # stops the package cache growing until runs fail
      RUN_KEEP_ENV: "LOG_FORMAT,RENOVATE_X_SQLITE_PACKAGE_CACHE"

    volumes:
      # Create the folder with "sudo install -d -m 0711 -o 0 -g 0 data" before the first start.
      - "./data:/data"
      # Keep the key outside this folder, which may be a git checkout, with
      # "sudo install -D -m 0400 -o 0 -g 0 downloaded-key.pem /etc/docker-renovate-scheduler/app.pem".
      # The scheduler does not start when a repository's code could read the key.
      - type: bind
        source: /etc/docker-renovate-scheduler/app.pem
        target: /run/secrets/app.pem
        read_only: true
        bind:
          create_host_path: false
      # Renovate's other settings: copy config.js.example to config.js.
      # No secrets and no names of private repositories: every repository's run reads this file.
      - type: bind
        source: ./config.js
        target: /usr/src/app/config.js
        read_only: true
        bind:
          create_host_path: false
```

1. [Create a GitHub App](https://docs.renovatebot.com/modules/platform/github/#running-as-a-github-app) for your account, with the permissions in [GitHub App authentication](docs/configuration.md#github-app-authentication). Install it on the repositories Renovate looks after, and download its private key.
2. Put the key where only root can read it, with `sudo install -D -m 0400 -o 0 -g 0 downloaded-key.pem /etc/docker-renovate-scheduler/app.pem`, then delete the downloaded file.
3. In the folder that holds `compose.yaml`, create the data folder with `sudo install -d -m 0711 -o 0 -g 0 data`.
4. Copy [`config.js.example`](config.js.example) to `config.js` in the same folder.
5. In `compose.yaml`, set `GITHUB_APP_ID` and `GITHUB_APP_INSTALLATION_ID` to your App's numbers. The installation's number is the last part of the address of its settings page.
6. Run `docker compose up -d`.

Run `docker logs renovate`. You should see `container started`, then a `repository finished` line for each repository and `run finished` with `result=complete` at the end, which can take several minutes. If you see `github app key refused`, others can read the key file, so repeat step 2.

Your repositories are on another platform, or you want to use a bot account's token? [Without a GitHub App](docs/configuration.md#without-a-github-app) shows the settings that change.

## Configuration reference

The scheduler reads these settings once at start, so recreate the container after a change. Everything else is Renovate's own configuration in `config.js`, documented in Renovate's [self-hosted configuration](https://docs.renovatebot.com/self-hosted-configuration/).

| Variable | Description | Default |
| --- | --- | --- |
| `RUN_INTERVAL` | Time between runs, such as `1h` or `30m`. `off` waits for your own scheduler, such as a cron job, to start each run | `6h` |
| `RUN_TIMEOUT` | Longest time one run over all repositories may take. What is left comes first in the next run | `1h` |
| `RUN_REPO_TIMEOUT` | Longest time one repository may take | `15m` |
| `RUN_KEEP_ENV` | With a GitHub App, the comma-separated names of the variables every run gets. Each repository's code can read them | _(unset)_ |
| `LOG_LEVEL` | `debug`, `info`, `warn` or `error` for the scheduler, and for Renovate when it gets the variable. Log alert rules need `info` or `debug` | `info` |
| `METRICS_LISTEN_ADDR` | Address for a Prometheus metrics page, `/healthz` and `/readyz`, such as `:9470`. Empty opens no port. An unusable address stops the container at start | _(unset)_ |
| `ALLOWED_HOSTS` | Comma-separated `Host` names or IPs the port serves, such as `renovate`. Unset, only the container's own requests pass. A bad entry is dropped and logged | _(unset)_ |
| `GITHUB_APP_ID` | Your GitHub App's ID. With `GITHUB_APP_PRIVATE_KEY_FILE`, each repository's run gets a fresh token for that repository alone | _(unset)_ |
| `GITHUB_APP_PRIVATE_KEY_FILE` | Absolute path inside the container to the App's private key file, a read-only mount only root can read | _(unset)_ |
| `GITHUB_APP_INSTALLATION_ID` | The installation to use. Unset, the scheduler uses the App's only installation | _(unset)_ |
| `ALLOW_READABLE_APP_KEY` | `true` starts the container although every repository's code can read the App's key, with a warning | `false` |
| `RUN_UID_RANGE` | The user numbers the runs use, one per repository. Raise its end when the numbers run out | `200000-200999` |

[What a run gets](docs/configuration.md#what-a-run-gets) shows how to hand a private registry's login to the runs. [Renovate's own settings](docs/configuration.md#renovates-own-settings) lists the few Renovate settings that work differently here.

When a repository ends in an error, such as a refused clone, the cause is mostly an outage of the platform. The scheduler logs it as a warning and reports a failed run only once such errors have lasted 2 hours. [Repository errors](docs/monitoring.md#repository-errors) has the details.

| Mount | Description |
| --- | --- |
| `/data` | One private folder per repository with its clone and caches, and the scheduler's records. It belongs to root, mode 0711, and to one container |
| `/run/drs` | The socket and the health file, in memory. The container stops at start when others can open it |
| `/usr/src/app/config.js` | Renovate's own settings, read-only and without secrets, because every run reads them |
| `/run/secrets/app.pem` | The GitHub App's private key, read-only, named by `GITHUB_APP_PRIVATE_KEY_FILE` |

To start a run yourself, run `docker exec renovate docker-renovate-scheduler run`, or add repository names after `run` to process only those.

The image holds git, Go, Node.js with npm, and Python with uv, which Renovate uses to update lockfiles. [The tools in the image](docs/configuration.md#the-tools-in-the-image) shows how to add another one. [Configuration](docs/configuration.md) also covers both scheduling modes, an Ofelia example and the memory a run needs.

## Security

Renovate runs code from your repositories when it updates their lockfiles. With a GitHub App, each repository's Renovate runs as a user of its own, in a private folder, with a token for that repository alone. With `RENOVATE_TOKEN`, all runs share that token, and code of one repository can use it on the others.

The container runs as root with the three capabilities it needs to start each run as another user. Renovate itself never runs as root.

The image opens no port unless `METRICS_LISTEN_ADDR` is set. That listener serves only `/metrics`, `/healthz` and `/readyz`, with no login, so keep it on your network. A run can reach whatever the container can reach, so give the container a Docker network of its own. [Security](docs/hardening.md) lists what stays shared between the runs, what the log hides and what the image contains.

## Troubleshooting

The healthcheck reads a health file the scheduler refreshes after each run. Unhealthy means the last run failed, and the next good run makes it healthy again. Repository errors and GitHub App token outages make it unhealthy only once they have lasted 2 hours. With the built-in schedule, it also turns unhealthy when no run finishes within twice `RUN_INTERVAL` plus `RUN_TIMEOUT`, 13 hours at the defaults. An unhealthy container notifies nobody. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) says what does.

- The container restarts with `github app key refused`. Others can read the key file, so repeat step 2 of the quick start.
- The container restarts with `state directory preflight failed`. The `data` folder does not belong to root, so repeat step 3.
- The log says `renovate pass ran out of time`. The next run begins with the repositories that were left. Raise `RUN_TIMEOUT` when it happens again and again.
- A run fails with `exit status 134` and a `likely_cause` field. Node most likely ran out of heap memory. Set `mem_limit` to 3g or more and keep `RENOVATE_X_SQLITE_PACKAGE_CACHE=true`, as [Memory and the package cache](docs/configuration.md#memory-and-the-package-cache) explains.
- A `docker exec` run fails with `cannot reach the scheduler daemon`. It ran as another user than root, so set Ofelia's `user` label to `root`.
- Renovate's PRs have a red `renovate/artifacts` check and a stale lockfile. The repository needs a tool the image does not hold, so see [The tools in the image](docs/configuration.md#the-tools-in-the-image).
- A scrape or a health probe gets `403` with `host_not_allowed`. Add the name or address it uses to `ALLOWED_HOSTS`.

## Monitoring

docker-renovate-scheduler logs one `run finished` record per run and can serve a Prometheus metrics page when `METRICS_LISTEN_ADDR` is set. Alert rules for Prometheus and for Loki ship in [`alerts/`](alerts/), and you load one of the two files. [`grafana-dashboard.json`](grafana-dashboard.json) is a dashboard of the runs for Grafana 13.2 or newer. The image also has a Docker healthcheck. [Monitoring and alerts](docs/monitoring.md) lists the rules, what the healthcheck proves and who tells you the schedule stopped.

## Documentation

- [Configuration](docs/configuration.md) covers every setting, GitHub App sign-in, the use without an App, what a run gets, both scheduling modes and the memory a run needs.
- [How it works](docs/how-it-works.md) explains the way through your repositories, the queue, the schedule, shutdown and the health rules.
- [Monitoring and alerts](docs/monitoring.md) lists the metrics, the `run finished` record, both rule files, the dashboard, and who tells you the schedule stopped.
- [Security](docs/hardening.md) covers how the repositories are kept apart, what stays shared, what the log hides and what the image contains.

## Credits

This image packages [Renovate](https://github.com/renovatebot/renovate) by [Mend.io](https://www.mend.io/) (AGPL-3.0). All credit for the dependency-update engine goes to its maintainers. This project adds the scheduler and the isolation between repositories, and installs the tools for lockfiles with [containerbase](https://github.com/containerbase/base).

## Contributing

Issues and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Disclaimer

This project is built with care and follows security best practices, but it is intended for personal / self-hosted use. No guarantees of fitness for production environments. Use at your own risk.

This project was built with AI assistance. The human maintainer defines architecture, supervises implementation, and makes all final decisions.

## License

Apache-2.0. See [LICENSE](LICENSE). The image carries the license text of every bundled component under `/usr/share/licenses/`.

The runtime base is the official `renovate/renovate` image, which packages [Renovate](https://github.com/renovatebot/renovate) under AGPL-3.0. The version and digest that base is pinned to are in the Dockerfile's `FROM` line, and Renovate's license and the corresponding source for that version are in the upstream repository at the matching release tag (`https://github.com/renovatebot/renovate/releases/tag/<version>`). The build applies no patches to Renovate, so this repository's Dockerfile is the complete record of what it adds to that image (the scheduler binary, Go, Node.js, npm, Python and uv) and what it removes from it (the unused `docker` CLI).
