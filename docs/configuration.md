# Configuration

This page covers the scheduler's settings in full and GitHub App authentication. It also covers what each run gets, the tools in the image, the optional metrics page, the two scheduling modes and the memory a Renovate run needs. It is for readers who go past the quick start. Renovate's own settings are documented in Renovate's [self-hosted configuration](https://docs.renovatebot.com/self-hosted-configuration/).

## Settings

The scheduler reads these environment variables at start and never hands them to Renovate. The three `GITHUB_APP_*` settings are in [GitHub App authentication](#github-app-authentication).

- `RUN_INTERVAL`, default `6h`, is the time between runs as a Go duration, such as `6h`, `1h` or `30m`. `off`, `disabled` and `0` turn the built-in schedule off, and runs then start only when your own scheduler asks. An unset, negative or unreadable value means `6h`, and a value under `1s` means `1s`.
- `RUN_TIMEOUT`, default `1h`, is the longest one run over all its repositories may take, as a Go duration. What is left when the time is up does not run, and the run counts as failed. The next full run begins with what was left, so every repository gets its turn. A zero or negative value means `1h`. A first run over many repositories takes longer than the later ones, so raise it when the log says `renovate pass ran out of time`. Renovate's own `RENOVATE_EXECUTION_TIMEOUT` is a separate limit for each command Renovate starts.
- `RUN_REPO_TIMEOUT`, default `15m`, is the longest Renovate may take for one repository, as a Go duration. Raise it when a large repository is stopped each time with `renovate run timed out`. With a GitHub App the most is `50m`, because the repository's token lasts an hour. A zero or negative value means `15m`.
- `LOG_LEVEL`, default `info`, is read by the scheduler. Renovate reads it too, in GitHub App mode only when `RUN_KEEP_ENV` lists it. Both honor `debug`, `info`, `warn` and `error`. Renovate also accepts `trace` and `fatal`, and the scheduler then logs that it does not recognize the value and uses `info` for its own lines. Any other value, including `warning` and forms such as `warn+1`, stops Renovate from starting. With the built-in schedule the container then never turns healthy. The log alert rules in `alerts/logql.yaml` read an `info` record, so they stop at `warn` or `error`.
- `METRICS_LISTEN_ADDR`, unset by default, is the address of an optional Prometheus metrics page, as [The metrics page](#the-metrics-page) explains.
- `ALLOWED_HOSTS`, unset by default, is the comma-separated `Host` names or IP addresses that page answers, as [The metrics page](#the-metrics-page) explains.
- `RUN_KEEP_ENV`, unset by default, is the comma-separated names of the variables that every run gets in GitHub App mode. [What a run gets](#what-a-run-gets) explains it.
- `RUN_UID_RANGE`, default `200000-200999`, is the range of user numbers the runs use. The first is for listing your repositories, and each repository gets one of the others. A number is never used again, also when its repository is gone. When the numbers run out, raise the end of the range and keep its start. The scheduler stops at start when the range holds 0, a number above 2147483647, or a user or group of the image.
- `ALLOW_READABLE_APP_KEY`, default `false`, lets the scheduler start although every run can read the App's private key. [Security](hardening.md#the-github-apps-private-key) says why it refuses otherwise.

## The metrics page

Set `METRICS_LISTEN_ADDR` to an address the container can listen on, such as `:9470`. Reach it over a private Docker network, or publish the port on a private address only, because the page has no login. The address then serves `GET /metrics`, the page `alerts/promql.yaml` reads, `GET /healthz`, the same verdict as the healthcheck, and `GET /readyz`, which answers 200 once the container has started and 503 from the start of a shutdown. Unset or empty, the image opens no port. Spaces and invisible characters around the value are ignored.

The page answers a request only when its `Host` is listed in `ALLOWED_HOSTS`, or when the request is made inside the container. There, a loopback name or address (`localhost`, any `127.0.0.0/8` address or `::1`), or the container's own address, passes unlisted. List every name or address your scraper and prober put in the URL, such as `renovate` for `http://renovate:9470/metrics`. A port after the name needs no entry of its own. Any other `Host` gets `403` with the code `host_not_allowed`. An entry that is not a bare host name or IP address with an optional port, such as one with a scheme, path or CIDR prefix, is dropped and never stops the container. One warning at start names `ALLOWED_HOSTS` and the entry's position, counting from 1.

The container listens before its first run. An address it cannot listen on, malformed or already in use, stops it at start with `cannot start the ops listener` and one `daemon stopped` line, and it never falls back to another address. [Monitoring and alerts](monitoring.md#metrics) lists the series.

## Renovate's own settings

Renovate reads its configuration from its own `RENOVATE_*` variables and from a `config.js`. With a GitHub App, put them into `config.js`: copy [`config.js.example`](../config.js.example) and mount it at `/usr/src/app/config.js`, as `compose.yaml` does. With `RENOVATE_TOKEN`, use either.

Renovate needs either autodiscovery or a list of repositories, `autodiscover: true` or `repositories: [...]`. `repositoryCache: 'enabled'` and the volume on `/data` let later runs fetch each repository instead of cloning it. The image sets git's `fetch.followRemoteHEAD` to `always`, so a fetch picks up a repository whose default branch changed.

Keep secrets out of `config.js`, because every run reads it. That includes the names of private repositories, which a fixed `repositories` list gives away. Leave the choice of repositories to the App's installation and use `autodiscover`. [What a run gets](#what-a-run-gets) shows where a secret goes.

Because each repository has a Renovate of its own, some of Renovate's settings work differently here:

| Setting | What happens |
| --- | --- |
| `binarySource` | always `global`: Renovate uses [the tools in the image](#the-tools-in-the-image) |
| `persistRepoData`, `inheritConfigStrict`, `exitCodeForErrors` | always on. A repository that ends in an error is reported, as [Repository errors](monitoring.md#repository-errors) explains |
| `baseDir`, `cacheDir` | always the repository's own folder under `/data/state` |
| `redisUrl` | always off, because one shared cache would let one repository change what another one reads |
| `autodiscoverFilter` | decides which repositories there are. Each run then gets a filter that names its repository alone |
| `writeDiscoveredRepos` | set by the scheduler |
| `deleteConfigFile`, `deleteAdditionalConfigFile` | always off, because every run reads the files |
| `reportType` with a fixed file or address | each repository writes its report there, so the last one stays |
| `platform: local` | not supported, because it works on the current folder and knows no list of repositories. `RENOVATE_PLATFORM=local` stops the container at start |
| `logLevelRemap` | do not lower `fatal`. A run that stops before its repository would then count as complete |

A repository that is deleted or renamed after the list was made ends in one harmless repository error.

## What a run gets

With a GitHub App, a run starts with an almost empty environment: its own folders, its token, and `PATH`, `LANG`, `LC_ALL`, `BASH_ENV` and `ENV` from the image. Every other variable of the container stays outside unless you name it in `RUN_KEEP_ENV`:

```yaml
    environment:
      LOG_FORMAT: "json"
      RENOVATE_X_SQLITE_PACKAGE_CACHE: "true"
      RENOVATE_HOST_RULES: "${RENOVATE_HOST_RULES}"  # logins of private registries, set in .env
      RUN_KEEP_ENV: "LOG_FORMAT,RENOVATE_X_SQLITE_PACKAGE_CACHE,RENOVATE_HOST_RULES"
```

A listed variable goes to every run, so the code of every repository can read it. List a secret only when each repository may know it, and give it the narrowest rights you can, such as read-only access to one registry. The scheduler warns at start about each listed variable that holds a GitHub token, and names in one line the variables your runs do not get.

`RENOVATE_TOKEN` is not needed with a GitHub App and never reaches a run. A `RENOVATE_CONFIG` variable must be plain JSON for the scheduler to find a token in it.

With `RENOVATE_TOKEN` instead of an App, a run gets every variable of the container except the scheduler's own settings.

## The tools in the image

Renovate starts a language's own package manager to update its lockfiles. The image is read-only, so Renovate cannot install one and uses what the image holds: git, Go, Node.js with npm, and Python with uv.

When a repository needs another tool, such as pnpm or Cargo, Renovate opens the pull request without the updated lockfile and marks it with a red `renovate/artifacts` check. Add the tool in an image of your own:

```dockerfile
FROM ghcr.io/cplieger/docker-renovate-scheduler:latest
RUN install-tool pnpm 10.28.0
```

[containerbase](https://github.com/containerbase/base) lists the tools `install-tool` knows.

## Without a GitHub App

For another platform, or to use the token of a bot account, set `RENOVATE_TOKEN` and leave out the `GITHUB_APP_*` settings, the key and `RUN_KEEP_ENV`. Keep the rest of `compose.yaml`:

```yaml
    environment:
      RUN_INTERVAL: "6h"
      LOG_FORMAT: "json"
      RENOVATE_X_SQLITE_PACKAGE_CACHE: "true"
      RENOVATE_PLATFORM: "gitlab"
      RENOVATE_ENDPOINT: "https://gitlab.example.com/api/v4"
      RENOVATE_AUTODISCOVER: "true"
      RENOVATE_TOKEN: "${RENOVATE_TOKEN}"  # the bot account's token, set in .env
      RENOVATE_GITHUB_COM_TOKEN: "${RENOVATE_GITHUB_COM_TOKEN}"  # read-only, for changelogs and GitHub's rate limit
```

Every run then holds the same token, so code of one repository can use it on every repository that token opens. Give the bot account access to the repositories Renovate looks after and to nothing else.

In this mode the scheduler knows a repository by its name. A renamed one starts with an empty folder, and the old folder stays. A new repository that takes the name of a deleted one gets that one's folder, so delete the folder first. So do the old folders when you change from a token to an App. `/data/drs/uids.json` names the number of each repository, and you can delete `/data/state/<number>` while the container is stopped.

## GitHub App authentication

On github.com, use a GitHub App. Each repository's run then gets a token that opens that repository alone, which no personal token can do. An App also has its own rate limit. A personal token acts as its user. Renovate's GitHub API calls then share that user's hourly [rate limit](https://docs.github.com/en/graphql/overview/rate-limits-and-query-limits-for-the-graphql-api) with every other tool on the same account. Renovate's GitHub support makes many GraphQL calls, and a busy account runs out. An App installation has its own limit, which grows with the number of repositories it is installed on. Installation tokens last one hour at most. The scheduler gets a new one for each repository and withdraws it when that repository's Renovate ends.

Set these three settings on the container:

- `GITHUB_APP_ID`, the App ID from the App's settings page.
- `GITHUB_APP_PRIVATE_KEY_FILE`, the absolute path inside the container to the App's private key, the `.pem` file GitHub generates. Mount it read-only from a file that only root can read, as `compose.yaml` does. The scheduler reads the key from this file only, and stops at start when every run could read it. Putting the key itself in `GITHUB_APP_PRIVATE_KEY` stops the container at start.
- `GITHUB_APP_INSTALLATION_ID`, optional. When unset, the first run looks up the App's installations and uses the only one. With more than one, that run fails and its log line says how many there are, so set the ID.

```yaml
    environment:
      GITHUB_APP_ID: "123456"
      GITHUB_APP_INSTALLATION_ID: "7890123"
      GITHUB_APP_PRIVATE_KEY_FILE: "/run/secrets/app.pem"
    volumes:
      - "./data:/data"
      - "/etc/docker-renovate-scheduler/app.pem:/run/secrets/app.pem:ro"  # sudo install -D -m 0400 -o 0 -g 0
```

Before each repository, the scheduler signs a short-lived token with the private key and exchanges it at GitHub's REST API for an installation token. That repository's Renovate gets it as `RENOVATE_TOKEN`. It replaces any `RENOVATE_TOKEN` set on the container or passed with `docker exec -e`. It also wins over a token in `config.js`, because Renovate prefers environment variables to its config file. To list your repositories, the scheduler uses a token that may read their names and nothing else.

A request that never reached GitHub, such as a refused connection, is retried with growing waits, up to four attempts, the last ending within two minutes. A request that may have reached GitHub is sent once, so a server error or a dropped connection skips the rest of that run rather than risk making a second token. When GitHub keeps failing, answers in a way that settles nothing or does not answer, the run is skipped with a warning until that has lasted 2 hours, as [Repository errors](monitoring.md#repository-errors) explains.

When GitHub rate-limits the request, the run is delayed instead: the scheduler logs `renovate run delayed: github app token rate-limited`, asks GitHub again once the wait GitHub asked for has passed, or after 1 minute, doubling up to 15, when GitHub named none, and starts Renovate when a token arrives. Runs queued behind it wait their turn. The delay is not a failure: when no failure came before it, a failure after it counts from the end of the wait. A shutdown during the wait cancels the run.

Any other failure fails the run with `github app token request failed`, and Renovate does not start. After a refusal that only a person can fix, such as a rejected key or a missing or suspended installation, the runs in the next 5 minutes fail the same way without asking GitHub again. That wait doubles, up to an hour, while GitHub keeps refusing. A wrong key file or `GITHUB_APP_ID` needs a container restart once fixed, because the scheduler reads both at start.

A suspension lifted on GitHub is picked up by the first run after the wait, with no restart. So is a reinstall when `GITHUB_APP_INSTALLATION_ID` is unset. When it is set, a reinstall gets a new installation ID: set the new one and restart the container. After a refusal GitHub gives no known reason for, that wait starts at 1 minute and doubles up to 15.

The token requests go through the proxy in `https_proxy` (or `HTTPS_PROXY`), unless `no_proxy` (or `NO_PROXY`) exempts `api.github.com`, by that name, by `github.com` or with `*`. When both spellings of `HTTPS_PROXY` or `NO_PROXY` are set, they must hold the same value, because Renovate reads the upper-case one and the scheduler reads the lower-case one. An empty lower-case one counts as unset. Two that differ, an empty upper-case one included, stop the container at start with `github app configuration invalid` and an error naming both variables, never their values. `http_proxy` (or `HTTP_PROXY`) is checked at start but not used, because every token request is HTTPS. The proxy may sit on a private address. A proxy URL may carry a user and password, which no log line or error quotes.

A proxy with no port is reached on its scheme's default: 80 for `http`, 443 for `https`, 1080 for `socks5`. A `socks5h://` proxy in `HTTPS_PROXY` or `https_proxy` stops the container at start with an error naming the variable, since forgeapi and the fleet refuse that scheme: use `socks5://`. A proxy value must be a full `http://`, `https://` or `socks5://` URL (`http_proxy` also takes `socks5h://`) with a host, a port from 1 to 65535 or none, and nothing after it but an optional `/`. Any other value, a bare `host:port` included, stops the container at start with `github app configuration invalid` and an error naming the variable and the rule it breaks, such as `no_scheme`, never the value. Renovate needs the same variables for its own requests, so list `HTTPS_PROXY` and `NO_PROXY` in `RUN_KEEP_ENV`. Every repository's code can then read a login in the proxy's address.

The settings are checked at start. The container stops with `github app configuration invalid` when the key file is missing or unreadable, when it is not a regular file (a named pipe or a directory, say), when it is larger than 64 KiB, when it holds no RSA private key of at least 2048 bits, or when only one of the two required settings is set. It also stops when `GITHUB_APP_PRIVATE_KEY_FILE` holds the key itself instead of a path, or a path that is blank, relative or not clean (with a `..` component, a doubled `/` or a trailing `/`).

These errors never quote a setting's value or the key file's content, in case a token or the key ended up in the wrong place. The `github auth mode` line at start says which mode is in use and does not name the key file. Leave all three settings unset to keep `RENOVATE_TOKEN`.

Give the App all of these repository permissions, read and write unless noted. The scheduler asks for exactly these, and GitHub refuses the token when one is missing:

- Contents, Pull requests, Checks, Commit statuses and Merge queues.
- Issues, for the Dependency Dashboard.
- Workflows, to update GitHub Actions files.
- Dependabot alerts, read-only, for vulnerability alerts.
- Administration, read-only, so Renovate can read repository settings such as the allowed merge methods.
- Metadata, read-only.

The App needs no webhook. Renovate's [GitHub App guide](https://docs.renovatebot.com/modules/platform/github/#running-as-a-github-app) lists the optional extras. With an App token, Renovate's pull requests and commits come from the App's bot account, `<app-name>[bot]`. Update anything that recognises Renovate by its author, such as branch rules or automerge settings. To keep the pull requests and Dependency Dashboard the old account opened, set `ignorePrAuthor: true` in `config.js`, as Renovate's [docs](https://docs.renovatebot.com/self-hosted-configuration/#ignoreprauthor) describe for a change of account.

Some things still need a personal token. GitHub's container and package registries accept only a [personal access token (classic)](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry#authenticating-with-a-personal-access-token-classic), so a `ghcr.io` host rule for private images keeps one with `read:packages`. Registry pulls do not count against the GraphQL limit.

A repository's run gets at most `RUN_REPO_TIMEOUT`, which always ends inside the hour its token lasts.

### Shared presets

A run's token opens one repository, so Renovate cannot read a preset from another private repository. Keep a shared preset in a public repository, or in the repository that uses it. Otherwise that repository's run ends in a configuration error that says the preset was not found. If you need private shared presets, use `RENOVATE_TOKEN` as [Without a GitHub App](#without-a-github-app) shows, and weigh what every run can then reach.

## The built-in schedule

Set `RUN_INTERVAL` to a duration. The container runs Renovate at start when a run is due, then once every interval, with nothing else to set up.

A run is due at start when no successful scheduled run finished within the last interval. The scheduler writes the time and the result of each scheduled run to `/data/drs/last-run`. With `/data` on a volume, that record survives a recreate for an image update or a config change, so a recreate adds no run. The next run comes one `RUN_INTERVAL` after the previous one, not one interval after the start, so a restart does not delay it either.

A failed last run is due again at start. A fixed setting, such as a corrected `GITHUB_APP_ID`, then shows its effect at the next recreate instead of one interval later. Runs started with `docker exec` never write the record. Without a volume on `/data`, the record is lost and the container runs at every start.

To start a run at any time, run `docker exec renovate docker-renovate-scheduler run`.

## Your own scheduler

Set `RUN_INTERVAL` to `off`. The container stays up and idle, and each run starts from a `docker exec`:

```bash
docker exec renovate docker-renovate-scheduler run             # every configured repository
docker exec renovate docker-renovate-scheduler run owner/repo  # one repository, passed on to Renovate
```

The `run` command hands the request to the scheduler and waits until that run ends. It exits 0 when the run succeeded and 1 when it failed, also when the run waited behind another one. A repository error or a GitHub App token outage that has lasted less than 2 hours exits 0 with a warning, as [Repository errors](monitoring.md#repository-errors) explains. Interrupting the wait ends the command with exit 1 and a warning. A run the scheduler had already accepted still runs to its end, so exit 1 there means the command did not see the result, not that the run failed.

The run's full Renovate output goes to the container log. Your scheduler's own log shows only the command's short lines, `triggered run accepted`, `triggered run started`, then `triggered run complete`, `triggered run tolerated a failure` or `triggered run failed` with a `reason`. Read the detail of a run from `docker logs` or your log store, and its result from the exit code.

The environment of the `docker exec` goes with the request. `docker exec -e RENOVATE_DRY_RUN=full renovate docker-renovate-scheduler run owner/repo` runs Renovate for that repository with that setting. With a GitHub App, a request can set only the names in `RUN_KEEP_ENV`, so list `RENOVATE_DRY_RUN` there first. With a GitHub App, a repository the App is not installed on fails with `repository not in the github app installation`.

Run the command as root, which a `docker exec` does by default. A run from another user fails at once with `cannot reach the scheduler daemon` and `permission denied`.

This example runs Renovate every 6 hours from [Ofelia](https://github.com/mcuadros/ofelia). Set its `user` label to root:

```yaml
    environment:
      RUN_INTERVAL: "off"  # Ofelia starts each run
    labels:
      ofelia.enabled: "true"
      ofelia.job-exec.renovate-run.schedule: "@every 6h"
      ofelia.job-exec.renovate-run.command: "docker-renovate-scheduler run"
      ofelia.job-exec.renovate-run.user: "root"  # the only user the scheduler answers
      ofelia.job-exec.renovate-run.no-overlap: "true"
```

Requests run strictly one at a time, in the order they arrive. A request that arrives during a run is neither dropped nor merged. It waits, runs with its own repositories and environment, and its `run` command exits with its own result. Renovate runs are safe to repeat, so a burst of requests costs only time. Up to 16 requests can wait. A request that arrives when 16 are waiting is refused at once, with exit 1 and the reason. Ofelia's `no-overlap` keeps its own runs from piling up in that queue.

## The container's user

The container runs as root with three capabilities, because it starts each repository's Renovate as a user of its own. Do not set a Compose `user:` line. [Security](hardening.md#what-the-container-is-allowed-to-do) explains the rights and how to check them.

## Memory and the package cache

For an always-on container, set `RENOVATE_X_SQLITE_PACKAGE_CACHE=true` and give the container a `mem_limit` of 3g or more.

Node sizes its heap from the container's memory limit, not from the host's memory. It reads the limit and caps its main heap at about half of it, so `mem_limit` sets the heap however much memory the host has. Measured inside the container:

| `mem_limit` | Node heap ceiling |
| --- | --- |
| 2 GiB | 1120 MB |
| 3 GiB | 1728 MB |

A run that reaches that ceiling ends with `FATAL ERROR: Ineffective mark-compacts near heap limit` from node, and the scheduler reports `exit status 134`. The kernel's out-of-memory killer never acts. The container's `memory.events` counters stay at zero and `docker inspect` shows `OOMKilled=false`, so none of the usual signs of a memory limit appear. The scheduler adds `likely_cause` and `fix` fields to that failure line, so the exit code is not your only clue.

Renovate's default package cache, a folder of files, makes every run cost more as it grows. Renovate cleans that cache after each run, and the cleanup reads the whole folder into memory at once, so its cost follows the size of the cache, not the number of repositories.

On one always-on container scanning 55 repositories every hour, when all of them still shared one cache, the folder reached 3.1 million files and 44 GB in three months, plus a 1.3 GB index. The cleanup then took 800 MB of memory in one block. Past the heap ceiling the cleanup cannot finish, nothing is removed, and the cache only grows, so the failure never ends by itself.

`RENOVATE_X_SQLITE_PACKAGE_CACHE=true`, one of [Renovate's experimental settings](https://docs.renovatebot.com/self-hosted-experimental/), stores the cache in SQLite instead. Its cleanup is one indexed `DELETE`, with no walk through a folder and no files left behind. On the same container the cache went from 45 GB to 4.7 MB, and runs that had failed after 131 to 180 seconds finished in 52 to 77 seconds, faster than before the cache grew. A folder that size also keeps hundreds of MB of the kernel's file-name cache charged to the container's memory, which node cannot see when it picks its ceiling. That charge goes away with the folder.

The cleanup runs after every repository is processed, so Renovate opens its pull requests before the crash. Updates arrive while the run reports a failure, so a failed run here does not mean nothing happened.
