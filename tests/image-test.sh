#!/usr/bin/env bash
# Runs, inside the image and under the flags the README deploys it with,
# the tests that only those flags can prove: TestRepoState_UnderTheDeployedCapabilities
# makes, keeps, empties and retires a run's folder as UID 0 holding only
# CHOWN, SETGID and SETUID, and TestCheckKeyReach_AsARunSeesTheKey tries App
# keys of several modes as a run's UID. The Dockerfile's drs-test stage builds the test
# binary from this checkout. Usage: tests/image-test.sh [<image-ref>]
set -euo pipefail

IMG=${1:-ci-smoke:latest}
DIR=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
NAME=smoke-docker-renovate-scheduler-caps-$$
BIN=$(mktemp -d)

# Removes only the container this run created, by the ID docker wrote.
cleanup() {
  if [ -s "$BIN/cid" ]; then
    timeout -k 10 60 docker rm -f "$(cat "$BIN/cid")" >/dev/null 2>&1 || true
  fi
  rm -rf "$BIN"
}
trap cleanup EXIT
trap 'exit 143' TERM HUP

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

if ! out=$(timeout -k 30 600 docker build --target drs-test --output "type=local,dest=$BIN" "$DIR" 2>&1); then
  printf '%s\n' "$out" >&2
  fail "could not build the drs-test stage"
fi
[ -f "$BIN/drs.test" ] || fail "the drs-test stage holds no /drs.test"

# The deployed flags, as compose.yaml sets them, with no network. The binary
# arrives on stdin into a tmpfs, which is also TMPDIR, since the root and
# /tmp are read-only and a bind mount from a noexec host /tmp cannot run.
# drs empties a worker's folder by starting itself as that worker's UID, so
# the tmpfs is 0711 and the binary 0755, as in the image.
run=(--name "$NAME" --cidfile "$BIN/cid" -i --network none --user 0:0
  --cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add CHOWN
  --security-opt no-new-privileges --read-only --ipc none
  --tmpfs /run/drs:mode=0700 --tmpfs "/test-tmp:rw,exec,mode=0711"
  -e TMPDIR=/test-tmp --entrypoint sh)
load='cat > /test-tmp/drs.test && chmod 0755 /test-tmp/drs.test && exec /test-tmp/drs.test "$@"'
tests=(TestRepoState_UnderTheDeployedCapabilities TestCheckKeyReach_AsARunSeesTheKey)
if ! out=$(timeout -k 30 300 docker run "${run[@]}" "$IMG" -c "$load" sh -test.v -test.count=1 -test.run "^($(IFS='|' && printf '%s' "${tests[*]}"))\$" <"$BIN/drs.test" 2>&1); then
  printf '%s\n' "$out" >&2
  fail "${tests[*]} failed in the image"
fi
# Each test skips itself under other rights, so only its PASS line proves it ran
# under the deployed ones.
for test in "${tests[@]}"; do
  if ! grep -qE "^--- PASS: $test \(" <<<"$out"; then
    printf '%s\n' "$out" >&2
    fail "$test did not pass in the image (a skip means the flags above no longer give root exactly CHOWN, SETGID and SETUID)"
  fi
done
# The tests' container ran under compose.yaml's isolation settings, as docker compose
# renders them, read back from the container and compared in the image's node. It mounts
# none of compose's volumes, which the smoke's mounts check compares.
timeout -k 10 60 docker compose -f "$DIR/compose.yaml" config --format json >"$BIN/compose.json" \
  || fail "docker compose could not render compose.yaml"
hostconfig=$(docker inspect --format '{"HostConfig":{{ json .HostConfig }},"Mounts":{{ json .Mounts }}}' "$(cat "$BIN/cid")") \
  || fail "the test container's HostConfig and Mounts could not be read"
if ! flags=$(timeout -k 10 120 docker run --rm -i --name "$NAME-flags" --network none \
  -v "$DIR/tests/smoke-check.mjs:/smoke-check.mjs:ro" -v "$BIN/compose.json:/compose.json:ro" \
  --entrypoint node "$IMG" /smoke-check.mjs flags /compose.json <<<"$hostconfig" 2>&1); then
  printf '%s\n' "$flags" >&2
  fail "the test container did not run under compose.yaml's isolation settings"
fi
printf 'docker-renovate-scheduler image test: %s passed in the image as UID 0 with CHOWN, SETGID and SETUID only; %s\n' "${tests[*]}" "$flags"
