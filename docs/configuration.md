# Configuration

This page covers the scheduler's settings in full and GitHub App authentication. It also covers the optional metrics page, the two scheduling modes, running the container as another user and the memory a Renovate run needs. It is for readers who go past the quick start. Renovate's own settings are documented in Renovate's [self-hosted configuration](https://docs.renovatebot.com/self-hosted-configuration/).

## Settings

The scheduler reads these environment variables at start. They sit outside the `RENOVATE_*` names, so Renovate never reads them as its own options. The three `GITHUB_APP_*` settings are in [GitHub App authentication](#github-app-authentication).

- `RUN_INTERVAL`, default `6h`, is the time between runs as a Go duration, such as `6h`, `1h` or `30m`. `off`, `disabled` and `0` turn the built-in schedule off, and runs then start only when your own scheduler asks. An unset, negative or unreadable value means `6h`, and a value under `1s` means `1s`.
- `RUN_TIMEOUT`, default `1h`, is the longest one Renovate run may take, as a Go duration. A run past it is stopped and fails. A zero or negative value means `1h`. Renovate's own `RENOVATE_EXECUTION_TIMEOUT` is a separate limit for each command Renovate starts.
- `LOG_LEVEL`, default `info`, is read by the scheduler and by Renovate. Both honor `debug`, `info`, `warn` and `error`. Renovate also accepts `trace` and `fatal`, and the scheduler then logs that it does not recognize the value and uses `info` for its own lines. Any other value, including `warning` and forms such as `warn+1`, stops Renovate from starting. With the built-in schedule the container then never turns healthy. The log alert rules in `alerts/logql.yaml` read an `info` record, so they stop at `warn` or `error`.
- `METRICS_LISTEN_ADDR`, unset by default, is the address of an optional Prometheus metrics page, as [The metrics page](#the-metrics-page) explains.
- `ALLOWED_HOSTS`, unset by default, is the comma-separated `Host` names or IP addresses that page answers, as [The metrics page](#the-metrics-page) explains.

## The metrics page

Set `METRICS_LISTEN_ADDR` to an address the container can listen on, such as `:9470`, and publish that port to reach it from another host. The address then serves `GET /metrics`, the page `alerts/promql.yaml` reads, `GET /healthz`, the same verdict as the healthcheck, and `GET /readyz`, which answers 200 once the container has started and 503 from the start of a shutdown. Unset or empty, the image opens no port. Spaces and invisible characters around the value are ignored.

The page answers a request only when its `Host` is listed in `ALLOWED_HOSTS`, or when the request is made inside the container. There, a loopback name or address (`localhost`, any `127.0.0.0/8` address or `::1`), or the container's own address, passes unlisted. List every name or address your scraper and prober put in the URL, such as `renovate` for `http://renovate:9470/metrics`. A port after the name needs no entry of its own. Any other `Host` gets `403` with the code `host_not_allowed`. An entry that is not a bare host name or IP address with an optional port, such as one with a scheme, path or CIDR prefix, is dropped and never stops the container. One warning at start names `ALLOWED_HOSTS` and the entry's position, counting from 1.

The container listens before its first run. An address it cannot listen on, malformed or already in use, stops it at start with `cannot start the ops listener` and one `daemon stopped` line, and it never falls back to another address. [Monitoring and alerts](monitoring.md#metrics) lists the series.

## Renovate's own settings

Renovate reads its whole configuration from its own `RENOVATE_*` variables, a `config.js` or another config file, and the scheduler passes them on unchanged. [`config.js.example`](../config.js.example) is a starting point for a file, mounted at `/usr/src/app/config.js`. Renovate needs a bot account token and either autodiscovery or a repository list:

- `RENOVATE_TOKEN`, the platform token of the bot account.
- `RENOVATE_AUTODISCOVER=true`, or `RENOVATE_REPOSITORIES` with the list of repositories to process.

These settings suit this always-on container:

- `RENOVATE_GITHUB_COM_TOKEN`, a github.com token Renovate uses to fetch changelogs when your platform is not github.com, and to stay under GitHub's rate limit.
- `RENOVATE_PERSIST_REPO_DATA=true` and `RENOVATE_REPOSITORY_CACHE=enabled`. Later runs then fetch each repository instead of cloning it, and reuse Renovate's caches. Keep `/data` on a volume for this to work. The image sets git's `fetch.followRemoteHEAD` to `always`, so a fetch picks up a repository whose default branch changed; Renovate reads the default branch from the kept clone.
- `RENOVATE_X_SQLITE_PACKAGE_CACHE=true`, which keeps the package cache bounded. [Memory and the package cache](#memory-and-the-package-cache) explains why.

The scheduler adds one setting when you have not set it: Renovate runs with `RENOVATE_EXIT_CODE_FOR_ERRORS=true`. Without it, Renovate exits 0 when a repository ends in an error, such as a clone the platform refused. The run is then reported complete and the container stays healthy, even when no repository was processed. With it, the scheduler logs the error as a warning naming its kind, and fails runs once such errors have lasted 2 hours, as [Repository errors](monitoring.md#repository-errors) explains.

To keep Renovate's own behaviour, set `RENOVATE_EXIT_CODE_FOR_ERRORS=false` on the container, or in the environment of the `run` command. A `config.js` value does not do this, because Renovate ranks its environment variables above its config file.

## GitHub App authentication

On github.com, Renovate can run with a GitHub App installation token instead of a personal access token. A personal token acts as its user. Renovate's GitHub API calls then share that user's hourly [rate limit](https://docs.github.com/en/graphql/overview/rate-limits-and-query-limits-for-the-graphql-api) with every other tool on the same account. Renovate's GitHub support makes many GraphQL calls, and a busy account runs out. An App installation has its own limit, which grows with the number of repositories it is installed on. Installation tokens last one hour, so the scheduler gets a new one for every run.

Set these three settings on the container:

- `GITHUB_APP_ID`, the App ID from the App's settings page.
- `GITHUB_APP_PRIVATE_KEY_FILE`, the absolute path inside the container to the App's private key, the `.pem` file GitHub generates. Mount it read-only, as a Docker secret or a bind mount, readable by the container's user. The scheduler reads the key from this file only. Putting the key itself in `GITHUB_APP_PRIVATE_KEY` stops the container at start.
- `GITHUB_APP_INSTALLATION_ID`, optional. When unset, the first run looks up the App's installations and uses the only one. With more than one, that run fails and its log line says how many there are, so set the ID.

```yaml
    environment:
      GITHUB_APP_ID: "123456"
      GITHUB_APP_INSTALLATION_ID: "7890123"
      GITHUB_APP_PRIVATE_KEY_FILE: "/run/secrets/github-app.pem"
    volumes:
      - "./data:/data"
      - "./github-app.pem:/run/secrets/github-app.pem:ro"
```

Before each run, the scheduler signs a short-lived token with the private key and exchanges it at GitHub's REST API for an installation token. That run's Renovate gets it as `RENOVATE_TOKEN`. It replaces any `RENOVATE_TOKEN` set on the container or passed with `docker exec -e`. It also wins over a token in `config.js`, because Renovate prefers environment variables to its config file.

A request that never reached GitHub, such as a refused connection, is retried with growing waits, up to four attempts, the last ending within two minutes. A request that may have reached GitHub is sent once per run, so a server error or a dropped connection skips that run rather than risk minting a second token. When GitHub keeps failing, answers in a way that settles nothing or does not answer, the run is skipped with a warning until that has lasted 2 hours, as [Repository errors](monitoring.md#repository-errors) explains.

When GitHub rate-limits the request, the run is delayed instead: the scheduler logs `renovate run delayed: github app token rate-limited`, asks GitHub again once the wait GitHub asked for has passed, or after 1 minute, doubling up to 15, when GitHub named none, and starts Renovate when a token arrives. Runs queued behind it wait their turn. The delay is not a failure: when no failure came before it, a failure after it counts from the end of the wait. A shutdown during the wait cancels the run.

Any other failure fails the run with `github app token request failed`, and Renovate does not start. After a refusal that only a person can fix, such as a rejected key or a missing or suspended installation, the runs in the next 5 minutes fail the same way without asking GitHub again. That wait doubles, up to an hour, while GitHub keeps refusing. A wrong key file or `GITHUB_APP_ID` needs a container restart once fixed, because the scheduler reads both at start.

A suspension lifted on GitHub is picked up by the first run after the wait, with no restart. So is a reinstall when `GITHUB_APP_INSTALLATION_ID` is unset. When it is set, a reinstall gets a new installation ID: set the new one and restart the container. After a refusal GitHub gives no known reason for, that wait starts at 1 minute and doubles up to 15.

The token requests go through the proxy in `https_proxy` (or `HTTPS_PROXY`), unless `no_proxy` (or `NO_PROXY`) exempts `api.github.com`, by that name, by `github.com` or with `*`. When both spellings of `HTTPS_PROXY` or `NO_PROXY` are set, they must hold the same value, because Renovate reads the upper-case one and the scheduler reads the lower-case one. An empty lower-case one counts as unset. Two that differ, an empty upper-case one included, stop the container at start with `github app configuration invalid` and an error naming both variables, never their values. `http_proxy` (or `HTTP_PROXY`) is checked at start but not used, because every token request is HTTPS. The proxy may sit on a private address. A proxy URL may carry a user and password, which no log line or error quotes.

A proxy with no port is reached on its scheme's default: 80 for `http`, 443 for `https`, 1080 for `socks5`. A `socks5h://` proxy in `HTTPS_PROXY` or `https_proxy` stops the container at start with an error naming the variable, since forgeapi and the fleet refuse that scheme: use `socks5://`. A proxy value must be a full `http://`, `https://` or `socks5://` URL (`http_proxy` also takes `socks5h://`) with a host, a port from 1 to 65535 or none, and nothing after it but an optional `/`. Any other value, a bare `host:port` included, stops the container at start with `github app configuration invalid` and an error naming the variable and the rule it breaks, such as `no_scheme`, never the value. Renovate reads the same variables for its own requests.

The settings are checked at start. The container stops with `github app configuration invalid` when the key file is missing or unreadable, when it is not a regular file (a named pipe or a directory, say), when it is larger than 64 KiB, when it holds no RSA private key of at least 2048 bits, or when only one of the two required settings is set. It also stops when `GITHUB_APP_PRIVATE_KEY_FILE` holds the key itself instead of a path, or a path that is blank, relative or not clean (with a `..` component, a doubled `/` or a trailing `/`).

These errors never quote a setting's value or the key file's content, in case a token or the key ended up in the wrong place. The `github auth mode` line at start says which mode is in use and does not name the key file. Leave all three settings unset to keep `RENOVATE_TOKEN`.

Give the App these repository permissions, read and write unless noted:

- Contents, Pull requests, Checks and Commit statuses.
- Issues, for the Dependency Dashboard.
- Workflows, to update GitHub Actions files.
- Dependabot alerts, read-only, for vulnerability alerts.
- Administration, read-only, so Renovate can read repository settings such as the allowed merge methods.
- Metadata, read-only.

The App needs no webhook. Renovate's [GitHub App guide](https://docs.renovatebot.com/modules/platform/github/#running-as-a-github-app) lists the optional extras. With an App token, Renovate's pull requests and commits come from the App's bot account, `<app-name>[bot]`. Update anything that recognises Renovate by its author, such as branch rules or automerge settings. To keep the pull requests and Dependency Dashboard the old account opened, set `RENOVATE_IGNORE_PR_AUTHOR=true`, as Renovate's [docs](https://docs.renovatebot.com/self-hosted-configuration/#ignoreprauthor) describe for a change of account.

Some things still need a personal token. GitHub's container and package registries accept only a [personal access token (classic)](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry#authenticating-with-a-personal-access-token-classic), so a `ghcr.io` host rule for private images keeps one with `read:packages`. Registry pulls do not count against the GraphQL limit.

A run must finish while its token is valid. Renovate reads its token once, at start, so the scheduler cannot renew it during a run. In App mode a run therefore stops 2 minutes before its token expires, even when `RUN_TIMEOUT` is longer. For GitHub's one-hour tokens that is about 58 minutes after the token request. The scheduler measures that hour on the container's clock from the token request, so a clock running behind GitHub's cannot stretch a run past its token. Such a run first logs `run timeout capped to the installation token's life`.

## The built-in schedule

Set `RUN_INTERVAL` to a duration. The container runs Renovate at start when a run is due, then once every interval, with nothing else to set up.

A run is due at start when no successful scheduled run finished within the last interval. The scheduler writes the time and the result of each scheduled run to `.docker-renovate-scheduler-last-run` in `RENOVATE_BASE_DIR`, which is `/data` in this image. With `/data` on a volume, that record survives a recreate for an image update or a config change, so a recreate adds no run. The next run comes one `RUN_INTERVAL` after the previous one, not one interval after the start, so a restart does not delay it either.

A failed last run is due again at start. A fixed setting, such as a corrected `RENOVATE_TOKEN`, then shows its effect at the next recreate instead of one interval later. Runs started with `docker exec` never write the record. Without a volume on `/data`, the record is lost and the container runs at every start.

To start a run at any time, run `docker exec renovate docker-renovate-scheduler run`.

## Your own scheduler

Set `RUN_INTERVAL` to `off`. The container stays up and idle, and each run starts from a `docker exec`:

```bash
docker exec renovate docker-renovate-scheduler run             # every configured repository
docker exec renovate docker-renovate-scheduler run owner/repo  # one repository, passed on to Renovate
```

The `run` command hands the request to the scheduler and waits until that run ends. It exits 0 when the run succeeded and 1 when it failed, also when the run waited behind another one. A repository error or a GitHub App token outage that has lasted less than 2 hours exits 0 with a warning, as [Repository errors](monitoring.md#repository-errors) explains. Interrupting the wait ends the command with exit 1 and a warning. A run the scheduler had already accepted still runs to its end, so exit 1 there means the command did not see the result, not that the run failed.

The run's full Renovate output goes to the container log. Your scheduler's own log shows only the command's short lines, `triggered run accepted`, `triggered run started`, then `triggered run complete`, `triggered run tolerated a failure` or `triggered run failed` with a `reason`. Read the detail of a run from `docker logs` or your log store, and its result from the exit code.

The environment of the `docker exec` goes with the request. `docker exec -e RENOVATE_AUTODISCOVER=false renovate docker-renovate-scheduler run owner/repo` runs Renovate for that repository with that setting. The command needs no entrypoint prefix, because the scheduler starts every run through the image's own entrypoint and so with Renovate's full tool environment.

Run the command as the user the container runs as, `12021` unless Compose `user:` sets another. The scheduler's socket in `/tmp` accepts only that user. A `docker exec` uses that user by default. A run from another user fails at once with `cannot reach the scheduler daemon` and `permission denied`.

This example runs Renovate every 6 hours from [Ofelia](https://github.com/mcuadros/ofelia). Set its `user` label to the container's user:

```yaml
    environment:
      RUN_INTERVAL: "off"  # Ofelia starts each run
    labels:
      ofelia.enabled: "true"
      ofelia.job-exec.renovate-run.schedule: "@every 6h"
      ofelia.job-exec.renovate-run.command: "docker-renovate-scheduler run"
      ofelia.job-exec.renovate-run.user: "12021"  # the user the container runs as
      ofelia.job-exec.renovate-run.no-overlap: "true"
```

Requests run strictly one at a time, in the order they arrive. A request that arrives during a run is neither dropped nor merged. It waits, runs with its own repositories and environment, and its `run` command exits with its own result. Renovate runs are safe to repeat, so a burst of requests costs only time. Up to 16 requests can wait. A request that arrives when 16 are waiting is refused at once, with exit 1 and the reason. Ofelia's `no-overlap` keeps its own runs from piling up in that queue.

## Running as another user

Keep the container's default user. It is Renovate's non-root user, UID 12021, with a writable home, and Renovate then installs the tools it needs and updates lockfiles with no extra settings.

A Compose `user:` line that sets another user, such as `1000:1000` to match a folder you own, has no home directory, because `HOME` is `/`. Every tool cache that lives under the home folder is then read-only, and two things break, neither of them visibly in the container log:

- Renovate cannot install tools on demand, because it cannot write to `/opt/containerbase`.
- Lockfiles are not updated. `go mod tidy` cannot refresh `go.sum` and `npm install` cannot refresh `package-lock.json`. Renovate still opens the PR, with only `go.mod` or `package.json` changed, and the repository's CI then fails with `missing go.sum entry` or an `npm ci` lockfile error.

Renovate reports the second failure on the PR itself, as a red `renovate/artifacts` status check. Its own log line for it is at `debug`, so at `LOG_LEVEL=info` the container log does not show it.

The scheduler logs a warning at start when it runs as another user and `RENOVATE_CUSTOM_ENV_VARIABLES` names no cache or tool-path variable. The check looks at the variable names only. It tells you that you set up the fix, not that the paths are right.

To run as another user, use the tools built into the image and send every cache to a writable folder on the volume:

```yaml
    user: "1000:1000"  # your user
    environment:
      RENOVATE_BINARY_SOURCE: "global"  # use the tools in the image, install nothing at run time
      GOPATH: "/data/go"
      GOCACHE: "/data/.cache/go-build"  # Go
      npm_config_cache: "/data/.npm"  # Node and npm
      # Renovate passes only some variables to the commands it runs. GOPATH is one of them,
      # GOCACHE and npm_config_cache are not, so name them here:
      RENOVATE_CUSTOM_ENV_VARIABLES: '{"GOPATH":"/data/go","GOCACHE":"/data/.cache/go-build","npm_config_cache":"/data/.npm"}'
    volumes:
      - "./data:/data"  # give ./data to your user on the host
```

Add one cache line for each package manager Renovate updates in your repositories, such as pip or cargo, and give the `data` folder to your user with `sudo chown 1000:1000 data`. If that is more than you want to manage, keep the default user.

## Memory and the package cache

For an always-on container, set `RENOVATE_X_SQLITE_PACKAGE_CACHE=true` and give the container a `mem_limit` of 3g or more.

Node sizes its heap from the container's memory limit, not from the host's memory. It reads the limit and caps its main heap at about half of it, so `mem_limit` sets the heap however much memory the host has. Measured inside the container:

| `mem_limit` | Node heap ceiling |
| --- | --- |
| 2 GiB | 1120 MB |
| 3 GiB | 1728 MB |

A run that reaches that ceiling ends with `FATAL ERROR: Ineffective mark-compacts near heap limit` from node, and the scheduler reports `exit status 134`. The kernel's out-of-memory killer never acts. The container's `memory.events` counters stay at zero and `docker inspect` shows `OOMKilled=false`, so none of the usual signs of a memory limit appear. The scheduler adds `likely_cause` and `fix` fields to that failure line, so the exit code is not your only clue.

Renovate's default package cache, a folder of files, makes every run cost more as it grows. Renovate cleans that cache after each run, and the cleanup reads the whole folder into memory at once, so its cost follows the size of the cache, not the number of repositories.

On one always-on container scanning 55 repositories every hour, the folder reached 3.1 million files and 44 GB in three months, plus a 1.3 GB index. The cleanup then took 800 MB of memory in one block. Past the heap ceiling the cleanup cannot finish, nothing is removed, and the cache only grows, so the failure never ends by itself.

`RENOVATE_X_SQLITE_PACKAGE_CACHE=true`, one of [Renovate's experimental settings](https://docs.renovatebot.com/self-hosted-experimental/), stores the cache in SQLite instead. Its cleanup is one indexed `DELETE`, with no walk through a folder and no files left behind. On the same container the cache went from 45 GB to 4.7 MB, and runs that had failed after 131 to 180 seconds finished in 52 to 77 seconds, faster than before the cache grew. A folder that size also keeps hundreds of MB of the kernel's file-name cache charged to the container's memory, which node cannot see when it picks its ceiling. That charge goes away with the folder.

The cleanup runs after every repository is processed, so Renovate opens its pull requests before the crash. Updates arrive while the run reports a failure, so a failed run here does not mean nothing happened.
