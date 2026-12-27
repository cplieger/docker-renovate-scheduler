#!/usr/bin/env bash
# One full token-mode pass of the image, in dry run, against the public GitLab sandbox
# gitlab.com/forgeapi-live/nested/sandbox, with the token in RENOVATE_TOKEN, under the
# deployed flags on docker's default network. It passes when the sandbox, the one
# repository, finishes complete after Renovate extracted its dependencies. The
# container's log stays private: only counts and drs's own result values are printed.
# Usage: tests/live-gitlab.sh <image-ref>
set -euo pipefail

IMG=${1:?usage: tests/live-gitlab.sh <image-ref>}
# Tested by length, so a trace of this line never shows the token.
if ! [[ -v RENOVATE_TOKEN && ${#RENOVATE_TOKEN} -gt 0 ]]; then
  printf 'FAIL: RENOVATE_TOKEN must hold the sandbox token\n' >&2
  exit 1
fi
SANDBOX=forgeapi-live/nested/sandbox
WORK=$(mktemp -d)
chmod 0700 "$WORK"

# The container's name is fixed before it exists, so a cancelled start leaves nothing unnamed.
NAME=smoke-docker-renovate-scheduler-live-$$

# Removes only the container this run created, by its name.
cleanup() {
  timeout -k 10 60 docker rm -f "$NAME" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Renovate's settings, read by every run; the token stays in the environment.
cat >"$WORK/config.js" <<JS
module.exports = {
  platform: 'gitlab',
  endpoint: 'https://gitlab.com/api/v4/',
  autodiscover: true,
  autodiscoverFilter: ['${SANDBOX}'],
  dryRun: 'full',
  onboarding: false,
  requireConfig: 'optional',
};
JS
chmod 0644 "$WORK/config.js"

timeout -k 10 120 docker run -d --name "$NAME" \
  --cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add CHOWN \
  --security-opt no-new-privileges --read-only --ipc none \
  --tmpfs /run/drs:mode=0700 --tmpfs /data:rw,exec,mode=0711 \
  -v "$WORK/config.js:/usr/src/app/config.js:ro" \
  -e RUN_INTERVAL=off -e RUN_TIMEOUT=20m -e RENOVATE_TOKEN \
  "$IMG" >/dev/null || fail "the container did not start"

healthy() { timeout -k 5 20 docker exec "$NAME" docker-renovate-scheduler health >/dev/null 2>&1; }
deadline=$((SECONDS + 60))
until healthy; do
  [ "$SECONDS" -lt "$deadline" ] || fail "the scheduler never reported healthy"
  sleep 1
done

rc=0
timeout -k 30 1500 docker exec "$NAME" docker-renovate-scheduler run >"$WORK/run.out" 2>&1 || rc=$?
# The json-file log driver can lag the exec's exit, so the log is read until the pass record is in it.
read_log() {
  timeout -k 10 120 docker logs "$NAME" >"$WORK/log" 2>&1 || fail "the container log was not read"
  grep -qF 'msg="run finished"' "$WORK/log"
}
deadline=$((SECONDS + 30))
until read_log || [ "$SECONDS" -ge "$deadline" ]; do sleep 1; done

# One pass in order: Renovate starts the sandbox's run, extracts its dependencies and
# finishes it, then drs records it and the pass. Each record appears once, in that order.
verdict=$(awk -v sandbox="$SANDBOX" '
  function at(name) { n[name]++; if (!(name in first)) first[name] = NR }
  function has(field, i) { for (i = 1; i <= NF; i++) if ($i == field) return 1; return 0 }
  function before(a, b) { return first[a] < first[b] }
  index($0, "Repository started") { at("started") }
  index($0, "Dependency extraction complete") { at("extracted") }
  index($0, "Repository finished") { at("renovate_done") }
  index($0, "renovate run ended in a repository error") { at("errored") }
  index($0, "msg=\"repository finished\"") {
    at("finished")
    if (has("repository=" sandbox) && has("result=complete")) at("sandbox")
  }
  index($0, "msg=\"run finished\"") {
    at("pass")
    for (i = 1; i <= NF; i++)
      if ($i ~ /^(result|ok|tolerated|repositories|complete)=/) sum = sum " " $i
  }
  END {
    once = n["started"] == 1 && n["extracted"] == 1 && n["renovate_done"] == 1 \
      && n["finished"] == 1 && n["sandbox"] == 1 && n["pass"] == 1
    order = before("started", "extracted") && before("extracted", "renovate_done") \
      && before("renovate_done", "finished") && before("finished", "pass")
    printf "extracted=%d finished=%d sandbox=%d errored=%d passes=%d in_order=%d%s \n",
      n["extracted"], n["finished"], n["sandbox"], n["errored"], n["pass"], once && order, sum
  }' "$WORK/log")
printf 'run exit %s; %s\n' "$rc" "$verdict"

[ "$rc" = 0 ] || fail "the run exited $rc"
case "$verdict" in
  *" errored=0 "*) ;;
  *) fail "the pass ended in a repository error" ;;
esac
case "$verdict" in
  *" in_order=1 "*) ;;
  *) fail "want one pass in which the sandbox alone started, was extracted and finished complete" ;;
esac
for want in result=complete ok=1 tolerated=0 repositories=1 complete=1; do
  case "$verdict" in
    *" $want "*) ;;
    *) fail "the pass did not end with $want" ;;
  esac
done
printf 'PASS: one dry-run pass of %s completed\n' "$SANDBOX"
