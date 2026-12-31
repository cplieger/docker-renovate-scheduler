# Renovate without a program around it

[`run.sh`](run.sh) runs in Renovate's own image. It took the place of docker-renovate-scheduler on my server. It works with a GitHub App on github.com and a Docker that runs as root. For a bot's token, GitLab, Forgejo and others, see [Renovate's own guide](https://docs.renovatebot.com/getting-started/running/).

For each repository it asks GitHub for a key that opens this repository alone, runs Renovate under a user and in a folder of its own, and withdraws the key afterwards. A key that could not be withdrawn ends within an hour. So what one repository runs, such as a script after an update, cannot read the files of another and never sees the key of the app. It has no schedule, no metrics and no alert rules: your scheduler starts it and tells you when it fails.

> [!WARNING]
> The run of every repository can read the settings in `compose.yaml`, passwords included. Write only what all of them may know there.

1. Give your GitHub App [the rights that Renovate needs](https://docs.renovatebot.com/modules/platform/github/#running-as-a-github-app). Install it only where Renovate should work: the script takes every repository of the installation, but no forks and no archived ones. With more than 100 of all kinds together it stops.
2. Put `compose.yaml` and `run.sh` into a folder, and the private key of the app beside them as `private-key.pem`. Give the key to root: `sudo chown 0:0 private-key.pem && sudo chmod 0400 private-key.pem`.
3. Write the numbers of your app and of its installation into `GITHUB_APP_ID` and `GITHUB_APP_INSTALLATION_ID`. Your other `RENOVATE_*` settings go beside them, but not `RENOVATE_AUTODISCOVER` or `RENOVATE_REPOSITORIES`, because the script names the repositories. If you have a `config.js`, mount it, let everybody read it, and give its full path in `RENOVATE_CONFIG_FILE`.
4. Name the programs your repositories need in `TOOLS`, such as `python=3.15.3`, each with its full version as [Renovate's `install-tool`](https://github.com/containerbase/base) knows it. A name or a version it does not know stops every run. Renovate fetches none by itself here.
5. Start the container with `docker compose up -d`.
6. Try one repository by hand: `docker exec renovate sh /script/run.sh owner/name`. The command itself prints nothing, `docker logs renovate` shows what happens. The first time takes some minutes, because the tools are installed. A good run ends with `renovate run good`.
7. Let your scheduler run `docker exec renovate sh /script/run.sh` once an hour, for all repositories.

A pass that went wrong ends with an error, and its last line says why or names the repositories. Go by the error and not by the log, because what a repository runs writes into the same log. Cron only writes to you when a command prints something, so end its line with `|| echo "renovate failed"`.
