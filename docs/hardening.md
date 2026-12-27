# Security

This page covers how the scheduler keeps the repositories apart, what the container accepts, where it writes and what the image contains. It is for readers who want to know what they run before they run it.

## Why the repositories are kept apart

Renovate runs code from your repositories. When it updates a lockfile, it starts the package manager of that repository, and a package manager can run what the repository tells it to. A single changed file in one repository could then read whatever Renovate can read.

The scheduler therefore starts one Renovate per repository. With a GitHub App, that Renovate holds a token for its one repository, and nothing it starts can reach the App's private key or the files of another repository.

## How a run is kept apart

- **A user of its own.** Each repository gets a user number from `RUN_UID_RANGE`, for good. Its Renovate and everything Renovate starts run as that user, with no group but its own and no capability.
- **A folder of its own.** Clones, caches and the home folder of a repository lie in `/data/state/<number>`, which only that user can open.
- **A token of its own.** In GitHub App mode each run gets a token for one repository. Renovate hands it to git in the tools it starts, so code in a repository can use that repository's own token while its run lasts, and no other. The scheduler withdraws it when the run ends. If that fails, the token ends by itself within the hour and the log says so.
- **An end of its own.** When a run ends, the scheduler ends every process its user still has, also one that hid from its parent, and empties the run's scratch folder. If it cannot prove that the processes are gone, it stops the container instead of starting the next run.
- **Settings of its own.** In GitHub App mode a run gets only the variables you list in `RUN_KEEP_ENV`. The scheduler's own settings never reach a run in either mode.

What the scheduler reads back, such as its records in `/data/drs` and the socket in `/run/drs`, lies where no run can write.

## What is not kept apart

- **With `RENOVATE_TOKEN` instead of a GitHub App**, every run holds the same token, and the tools Renovate starts can read it. So code of one repository can use it on every repository that token opens. The folders and users are still apart. Use a GitHub App on github.com, or a token that opens no more than it must.
- **What you hand to every run.** Every run can read `config.js` and each variable in `RUN_KEEP_ENV`. Keep `config.js` free of secrets and of the names of private repositories, and list a secret only when every repository may know it. The scheduler warns at start about a listed variable that holds a GitHub token.
- **The network.** A run can reach whatever the container can reach. Give the container a Docker network of its own that leads to the internet and to nothing at home.
- **A repository's own past.** The home folder and the caches of a repository stay for its next runs. If somebody pushed a hostile commit there, delete `/data/state/<number>` after you removed the commit. `/data/drs/uids.json` names the number.
- **The processor, memory and disk.** One run can use them up for the others. Set `mem_limit`, and keep `/data` on a disk with room to spare.
- **The kernel.** All runs share the host's kernel, as every container does.

Put `/data` on another file system than btrfs. On btrfs every user can make a subvolume, and the scheduler cannot always clear away a folder that holds one.

## The GitHub App's private key

The key opens every repository the App is installed on, and it does not expire. Keep it readable by root alone:

```sh
sudo install -D -m 0400 -o 0 -g 0 downloaded-key.pem /etc/docker-renovate-scheduler/app.pem
```

At start the scheduler tries to open the key file as the user of a run. If that works, it stops with `github app key refused` and names the file and the fix. Each repository's own user tries it again before its run, and a repository that could read the key does not run. A key that only root, or root and a group of yours, can read is fine. Docker Swarm and Kubernetes mount a secret readable for everybody unless you give it `mode: 0400`. Set `ALLOW_READABLE_APP_KEY=true` to start all the same. The scheduler then warns at each start and shows it on the metrics page.

If you think the key leaked, delete it on the App's settings page and create a new one.

## What the container is allowed to do

The container runs as root with three capabilities, `SETUID`, `SETGID` and `CHOWN`. The scheduler needs them to start each run as another user and to hand it its folder. `compose.yaml` takes every other capability away, sets `no-new-privileges`, and makes the image read-only. The scheduler does not start Renovate when it cannot switch users. Docker's `userns-remap` and rootless mode often map fewer user numbers than it needs, so run it under a plain Docker.

The image removes the `docker` command-line tool from Renovate's base image, and Renovate's `binarySource=docker` mode is not supported.

## What the container accepts

The image opens no port and runs no web server unless `METRICS_LISTEN_ADDR` is set. That listener serves only `/metrics`, `/healthz` and `/readyz`, for `GET` and `HEAD`. It answers any other path with 404 and any other method with 405, and it has no login, so keep it on your network. It cuts off a client that takes over 10 seconds to send its request or 30 seconds to read the answer.

The only other way in is a `docker exec` of the `run` command. It talks to the scheduler through the socket `/run/drs/trigger/trigger.sock`, in a folder only root can open. The scheduler checks the user of every connection, so a `run` from another user is refused.

A `run` command sends its whole environment through that socket. The scheduler never logs a value of it. In GitHub App mode only the names in `RUN_KEEP_ENV` go on to Renovate, and a run never takes `PATH`, `LANG`, `LC_ALL`, `BASH_ENV` or `ENV` from a request.

## What the log hides

Renovate's output reaches the container log through the scheduler, one record per line. The scheduler replaces these with `[redacted]` where it recognises them:

- the run's platform token or password, as written and in the encodings a program is likely to print it in,
- every GitHub token in a variable the run gets, known by its form or by the variable's name,
- a Redis address with a login in such a variable.

Renovate hides the other secrets of its own settings itself, as in every Renovate installation. Neither can hide what they do not know, so keep these in mind:

- Put a secret of your own into Renovate's `secrets` setting and use it as `{{ secrets.NAME }}`. Renovate then hides it in the log and on GitHub.
- Put a registry's login into `hostRules`, never into a `urlReplacements` address, which Renovate prints at each start.
- `LOG_LEVEL=debug` prints more of Renovate's settings, some of them before Renovate knows which are secret.
- Renovate's `exposeAllEnv` hands every variable to every tool it starts.
- Renovate writes comments on pull requests itself, and they can quote the output of a failed tool.
- Whoever can read the container log can read what was not hidden. Read an excerpt before you share it.

No log line quotes GitHub's own error messages, the App's key or a setting's value.

## Where the container writes

| Folder | What it holds | Who can open it |
| --- | --- | --- |
| `/data/drs` | the scheduler's records: the last run, the last complete run, the user number of each repository, and which repositories run last | root |
| `/data/state/<number>` | one repository's clone, caches and home folder | that repository's user |
| `/run/drs` | the socket and the health file, in memory | root |

`/data/drs/uids.json` says which number belongs to which repository. Keep it with the rest of `/data`: without it every repository gets a new number and starts with an empty folder. One `/data` belongs to one container. A second scheduler on the same folder stops at start.

When you uninstall the App from a repository, the next full run removes that repository's folder. With `RENOVATE_TOKEN` a folder stays until you delete it.

## What the image contains

| Component | Source |
| --- | --- |
| renovate/renovate, the runtime base | [Docker Hub](https://hub.docker.com/r/renovate/renovate) |
| golang, the builder stage only | [Docker Hub](https://hub.docker.com/_/golang) |
| Go, Node.js, npm, Python and uv, the tools for lockfiles | [containerbase](https://github.com/containerbase/base) |
| [`github.com/cplieger/go/filesafe`](https://github.com/cplieger/go/tree/main/filesafe) | private folders, durable writes and the lock on `/data/drs` |
| [`github.com/cplieger/go/envx/v3`](https://github.com/cplieger/go/tree/main/envx) | reading environment variables |
| [`github.com/cplieger/go/health/v2`](https://github.com/cplieger/go/tree/main/health) | the health verdict, its health file for the healthcheck, and the `/healthz` answer |
| [`github.com/cplieger/go/httpclient/v2`](https://github.com/cplieger/go/tree/main/httpclient) | checking the proxy settings and applying `NO_PROXY` to GitHub's API |
| [`github.com/cplieger/go/httpserver/v3`](https://github.com/cplieger/go/tree/main/httpserver) | the optional metrics listener's routes, timeouts, panic recovery, access log and shutdown |
| [`github.com/cplieger/go/measure/v3`](https://github.com/cplieger/go/tree/main/measure) | the optional metrics page |
| [`github.com/cplieger/forgeapi/v3`](https://github.com/cplieger/forgeapi) | the requests to GitHub: tokens, their withdrawal and the list of repositories, with error text of its own that never quotes GitHub's answer |
| [`github.com/cplieger/go/masked`](https://github.com/cplieger/go/tree/main/masked) | holding the proxy password so that no log line or formatted value shows it |
| [`github.com/cplieger/go/ownersock`](https://github.com/cplieger/go/tree/main/ownersock) | the socket that only the scheduler's own user can reach |
| [`github.com/cplieger/go/scheduler/v3`](https://github.com/cplieger/go/tree/main/scheduler) | interval parsing, the run loop, the command runner and the socket queue |
| [`github.com/cplieger/go/slogx`](https://github.com/cplieger/go/tree/main/slogx) | the logging setup, logfmt with UTC times |

[Renovate](https://github.com/renovatebot/renovate) keeps these up to date, and each is pinned by digest or version.
