#!/bin/sh
# Runs Renovate for each repository of the GitHub App, or for those named: run.sh [owner/name ...]
# Runs as root in Renovate's own image. The App's key is readable by root only. Each repository's
# run has a user and a folder of its own and a key for that repository, which is withdrawn afterwards.
# shellcheck disable=SC2016,SC2086,SC2174 # $as and $p are several words
set -u
# The container's own log, for a scheduler that keeps none of what a job says.
[ -z "${RUN_LOG:-}" ] || exec >>"$RUN_LOG" 2>&1
[ $# -gt 0 ] && pass=named || pass=all
api=${GITHUB_API_URL:-https://api.github.com}
key=/run/secrets/renovate-github-app.pem
die() { # <what failed>, the last line of a run that was no good
  printf 'level=error msg="renovate run failed" %s\n' "$1"
  exit 1
}
[ "$(stat -c %u%a "$key")" = 0400 ] || die "reason=\"$key has to belong to root, with mode 0400\""
# One run at a time. A call for what another call already waits for ends at once: that run sees it all.
mkdir -p -m 700 /run/renovate # a lock can be held by whoever can open its file
exec 8>"/run/renovate/waits-$(printf %s "$*" | cksum | cut -d' ' -f1)" 9>/run/renovate/lock
flock -n 8 || {
  echo 'level=info msg="another call already waits for the same run"'
  exit 0
}
flock 9 || die "reason=\"no lock\""
let_in=$(date +%s)
[ $# -eq 0 ] || exec 8>&-             # a pass over all keeps it to its end: no second one joins in
if [ ! -e /run/renovate/ready ]; then # once in a new container, so that no run writes where another one reads
  for tool in ${TOOLS:-}; do install-tool "${tool%=*}" "${tool#*=}" || die "reason=\"no $tool\""; done
  find / -xdev ! -type l -perm -0002 ! -perm -1000 -exec chmod o-w {} +
  : >/run/renovate/ready
fi

app_key() { # a sign-in of the App, good for nine minutes
  KEY=$key APP=$GITHUB_APP_ID node -e '
    const c = require("crypto"), b = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");
    const now = Math.floor(Date.now() / 1000);
    const t = b({ alg: "RS256", typ: "JWT" }) + "." + b({ iat: now - 60, exp: now + 540, iss: process.env.APP });
    console.log(t + "." + c.sign("sha256", t, require("fs").readFileSync(process.env.KEY)).toString("base64url"));'
}
call() { # <method> <key> <path> [body]; the key goes in on stdin, never as an argument
  printf 'header = "Authorization: Bearer %s"\n' "$2" \
    | curl -fsS --retry 3 --max-time 30 -K - -X "$1" -H 'Accept: application/vnd.github+json' ${4:+-d "$4"} "$api$3"
}
token() { # [name] -> a key for that repository and the repository's number, or a key for all of them
  call POST "$(app_key)" "/app/installations/$GITHUB_APP_INSTALLATION_ID/access_tokens" "${1:+$(jq -nc --arg r "$1" '{repositories: [$r]}')}" \
    | jq -er 'if .repositories then "\(.token) \(.repositories[0].id)" else .token end'
}
sweep() { # <user> <its tmp>; root does it, since a run can stop a helper of its own user
  i=0
  while p=$(grep -ls "^Uid:[[:space:]]$1[[:space:]]" /proc/[0-9]*/status | cut -d/ -f3) && [ -n "$p" ] && [ $((i += 1)) -le 50 ]; do
    kill -KILL $p 2>/dev/null
    sleep 0.1
  done
  rm -rf "$2"
  find /tmp /var/tmp /run/lock -mindepth 1 -user "$1" -delete
  [ -z "$p" ]
}

if [ $# -eq 0 ]; then
  all=$(token) || die "reason=\"GitHub gave no key for the App\""
  # shellcheck disable=SC2046
  set -- $(call GET "$all" '/installation/repositories?per_page=100' | jq -r 'if .total_count > 100 then error("more than 100 repositories") else . end
    | .repositories[] | select((.archived or .fork) | not) | .full_name')
  call DELETE "$all" /installation/token
fi
[ $# -gt 0 ] || die "reason=\"no list of repositories\""

bad=''
for repo; do
  shift
  t=$(token "${repo#*/}") || {
    bad="$bad $repo"
    continue
  }
  u=$((${t#* } + 100000)) t=${t% *} # GitHub's number of the repository: no two share it
  home=/data/$u
  install -d -m 700 -o "$u" -g "$u" "$home"
  as="setpriv --reuid $u --regid $u --clear-groups --no-new-privs" # and never the locks, 8 and 9
  # The two settings make a repository's error, and a lost shared configuration, a failure. A key lasts an hour.
  HOME=$home TMPDIR=$home/tmp RENOVATE_BASE_DIR=$home/base RENOVATE_BINARY_SOURCE=global RENOVATE_TOKEN=$t \
    RENOVATE_EXIT_CODE_FOR_ERRORS=true RENOVATE_INHERIT_CONFIG_STRICT=true \
    timeout -k 30 "${RUN_TIMEOUT:-3300}" $as sh -c 'umask 077 && mkdir -p "$TMPDIR" && cd "$HOME" && exec renovate "$1"' - "$repo" </dev/null 8>&- 9>&- && ok=1 || ok=0
  sweep "$u" "$home/tmp" && [ $ok = 1 ] || bad="$bad $repo"
  call DELETE "$t" /installation/token
  # A call that waits goes before the rest of a long pass, once in ten minutes: on a busy day one always waits.
  if [ $# -gt 0 ] && [ $(($(date +%s) - let_in)) -ge "${LET_IN:-600}" ]; then
    { flock -u 9 && sleep 0.2 && flock 9; } || die "reason=\"no lock\""
    let_in=$(date +%s)
  fi
done
[ -z "$bad" ] || die "repositories=\"${bad# }\""
echo "level=info msg=\"renovate run good\" pass=$pass"
