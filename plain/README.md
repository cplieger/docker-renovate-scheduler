# Renovate without a program around it

[`run.sh`](run.sh) runs in Renovate's own image. It took the place of docker-renovate-scheduler on my server. It works with a GitHub App on github.com.

For each repository it asks GitHub for a key that opens this repository alone, runs Renovate under a user and in a folder of its own, and withdraws the key afterwards. So what one repository runs, such as a script after an update, reads nothing of another and never sees the key of the app.

1. Put `compose.yaml` and `run.sh` into a folder, and the private key of your GitHub App beside them as `private-key.pem`. Give the key to root, with mode 0400.
2. Write the numbers of your app and of its installation into `compose.yaml`. Your other `RENOVATE_*` settings go there too, but not `RENOVATE_AUTODISCOVER`, because the script names the repositories.
3. Start the container with `docker compose up -d`.
4. Let your scheduler run `docker exec renovate sh /script/run.sh` once an hour. For one repository add its name, such as `owner/name`.

A pass that went wrong ends with an error and the line `renovate run failed`, which names the repositories. Let your scheduler or your logs tell you about it. A second call for the same pass ends at once.
