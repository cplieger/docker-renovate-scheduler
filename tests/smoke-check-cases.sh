#!/usr/bin/env bash
# The cases of tests/smoke-check.mjs, run by tests/image-smoke.conf in the image's node
# before the pass: its checks on made-up logs, each case one change from its good log,
# with the exit code it must give, the exact number of FAIL lines and a fragment that one
# FAIL line holds (for a passing case, its proof line). A route the forge comes to serve
# gets its good and bad cases here with its row in smoke-check.mjs.
# Usage: tests/smoke-check-cases.sh <smoke-check.mjs>
# No -e: every case runs, and the tally below decides the exit code.
set -u
C=$1
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
pass=0 bad=0
nf=1
t() { # [nf=<FAIL lines>] t <want rc> <fragment> <what> <stdin file> <args...>
  local want=$1 frag=$2 what=$3 in=$4 rc fails wantf=0 lines=-v
  shift 4
  node "$C" "$@" <"$in" >"$W/out" 2>&1
  rc=$?
  fails=$(grep -c '^FAIL: ' "$W/out")
  [ "$want" = 0 ] || {
    wantf=$nf
    lines=-e
  }
  if [ "$rc" = "$want" ] && [ "$fails" = "$wantf" ] \
    && { [ -z "$frag" ] || grep "$lines" '^FAIL: ' "$W/out" | grep -qF -- "$frag"; }; then
    pass=$((pass + 1))
    printf 'ok   %s\n' "$what"
  else
    bad=$((bad + 1))
    printf 'BAD  %s: rc=%s want %s, %s FAIL line(s) want %s: %s\n' "$what" "$rc" "$want" "$fails" "$wantf" "$(tr '\n' ' ' <"$W/out")"
  fi
}

# pass and lines: the scheduler's log of discovery, a complete and v gone.
rec() { printf 'time=t level=INFO msg="%s" %s\n' "$1" "${2:-}"; }
disc() {
  rec 'renovate run starting' 'repos=[]'
  rec 'renovate output' 'line="discovery"'
  rec 'renovate run complete'
}
arun() {
  rec 'renovate run starting' 'repos=[smoke/a]'
  rec 'renovate output' 'line="DRY-RUN: Would create onboarding PR"'
  rec 'renovate output' 'line="DRY-RUN: Would create onboarding PR"'
  rec 'renovate run complete'
}
afin() { rec 'repository finished' 'repository=smoke/a result=complete'; }
vrun() {
  rec 'renovate run starting' 'repos=[smoke/v]'
  rec 'renovate output' 'line="INFO: Repository finished"'
}
vfin() { rec 'repository finished' 'repository=smoke/v result=repository_error'; }
verr() { rec 'renovate run ended in a repository error' 'repository=smoke/v'; }
pr() { rec 'run finished' 'result=repository_error ok=1 tolerated=1 repositories=2 complete=1'; }
want=(pass 'result=repository_error,ok=1,tolerated=1' smoke/a=complete smoke/v=repository_error)
p() { t "$1" "$2" "pass: $3" "$4" "${want[@]}"; }
{
  disc
  arun
  afin
  vrun
  vfin
  verr
  pr
} >"$W/log"
p 0 "smoke/a smoke/v" "the good log" "$W/log"
# A scoped pass has no discovery run, and a full pass over an empty listing has no other.
{
  arun
  afin
  rec 'run finished' 'scope=scoped result=complete ok=1 repositories=1 complete=1'
} >"$W/scoped"
t 0 "smoke/a" "pass: a scoped pass" "$W/scoped" pass scope=scoped,result=complete smoke/a=complete
nf=2 t 1 "scope=scoped not full" "pass: a scoped pass where a full one is wanted (so its discovery run is missing too)" "$W/scoped" pass scope=full,result=complete smoke/a=complete
{
  disc
  cat "$W/scoped"
} >"$W/scoped-disc"
t 1 "want one run per finished repository in that order, got [] [smoke/a]" "pass: a scoped pass with a discovery run" "$W/scoped-disc" pass scope=scoped,result=complete smoke/a=complete
{
  disc
  rec 'run finished' 'scope=full result=discovery_empty ok=1 repositories=0 complete=0'
} >"$W/empty"
t 0 "no repository" "pass: a pass over an empty listing" "$W/empty" pass scope=full,result=discovery_empty,ok=1
rec 'run finished' 'scope=full result=discovery_empty ok=1 repositories=0 complete=0' >"$W/empty-nodisc"
t 1 "want the discovery run, then one run per finished repository in that order, got none" "pass: an empty pass with no discovery run" "$W/empty-nodisc" pass scope=full,result=discovery_empty
t 1 "tolerated=1 not 0" "pass: a wanted field differs (tolerated)" "$W/log" pass result=repository_error,ok=1,tolerated=0 smoke/a=complete smoke/v=repository_error
t 1 "want one repository finished record for each of smoke/a smoke/v smoke/y, got smoke/a smoke/v" "pass: a wanted repository that never finished" "$W/log" pass result=repository_error smoke/a=complete smoke/v=repository_error smoke/y=complete
{
  disc
  arun
  afin
  vrun
  vfin
  rec 'renovate run starting' 'repos=[smoke/x]'
  rec 'renovate run complete'
  rec 'repository finished' 'repository=smoke/x result=complete'
  verr
  pr
} >"$W/extra"
nf=4 p 1 "smoke/x finished complete, want no run" "an unwanted repository's run (so its end, the counts and the pass record differ too)" "$W/extra"
{
  disc
  arun
  afin
  rec 'renovate output' 'line="stray"'
  vrun
  vfin
  verr
  pr
} >"$W/stray"
p 1 "1 Renovate line(s), end or repository finished record(s) outside any run" "a Renovate line outside any run" "$W/stray"
{
  disc
  arun
  afin
  rec 'renovate run complete'
  vrun
  vfin
  verr
  pr
} >"$W/stray-end"
p 1 "1 Renovate line(s), end or repository finished record(s) outside any run" "an end record with no run open" "$W/stray-end"
{
  disc
  arun
  afin
  vrun
  vfin
  pr
  verr
} >"$W/early"
p 1 "the pass record came before" "the pass record before the repository-error line" "$W/early"
{
  disc
  arun
  afin
  vrun
  vfin
  verr
  verr
  pr
} >"$W/dup-err"
p 1 "want one repository-error line for each of smoke/v, got smoke/v smoke/v" "a repository-error line twice" "$W/dup-err"
{
  disc
  arun
  afin
  vrun
  vfin
  pr
} >"$W/no-err"
p 1 "want one repository-error line for each of smoke/v, got none" "no repository-error line" "$W/no-err"
{
  disc
  arun
  afin
  vrun
} >"$W/unended"
nf=5 p 1 "runs with no end record: [smoke/v]" "a run with no end record (and so no finish, error line or pass record)" "$W/unended"
{
  disc
  arun | sed 's/msg="renovate run complete"/msg="renovate run failed"/'
  afin
  vrun
  vfin
  verr
  pr
} >"$W/wrong-end"
p 1 "smoke/a's run ended with \"renovate run failed\", want \"renovate run complete\"" "a complete repository's run ended as failed" "$W/wrong-end"
{
  disc
  arun
  vfin
  vrun
  afin
  verr
  pr
} >"$W/swapped"
nf=3 p 1 "smoke/a's run was finished by smoke/v's record, want its own" "each run finished by the other's record (so the finish order is wrong too)" "$W/swapped"
{
  disc
  afin
  arun
  vrun
  vfin
  verr
  pr
} >"$W/fin-first"
nf=2 p 1 "smoke/a's run was finished by no record, want its own" "a repository finished before its run started" "$W/fin-first"
{
  disc
  arun
  rec 'repository finished' 'repository=smoke/a result=failed'
  vrun
  vfin
  verr
  pr
} >"$W/wrong-result"
p 1 "smoke/a finished failed, want complete" "a repository finished with another result" "$W/wrong-result"
{
  disc
  arun
  afin
  afin
  vrun
  vfin
  verr
  pr
} >"$W/dup-fin"
nf=4 p 1 "want one repository finished record for each of smoke/a smoke/v, got smoke/a smoke/a smoke/v" "a repository finished twice (the second outside any run, so the counts and the run order differ too)" "$W/dup-fin"
{
  disc
  arun
  afin
  vrun
  vfin
  verr
  pr
  pr
} >"$W/dup-pass"
p 1 "got 2" "two pass records" "$W/dup-pass"
t 0 "" "lines: the count of a run's lines" "$W/log" lines smoke/a 'Would create onboarding PR' 2
t 1 "logged \"Would create onboarding PR\" 2 times, want 1" "lines: a wrong count" "$W/log" lines smoke/a 'Would create onboarding PR' 1
t 1 "with no run" "lines: a repository with no run" "$W/log" lines smoke/q 'Would create onboarding PR' 0
t 1 "want the count as a whole number, got -1" "lines: a count of -1 for a repository with no run" "$W/log" lines smoke/q 'Would create onboarding PR' -1
t 1 'pass takes <field>=<value> fields and <repository>=<result> pairs, got "result"' "pass: a bare field" "$W/log" pass result smoke/a=complete smoke/v=repository_error
t 1 'pass takes <field>=<value> fields and <repository>=<result> pairs, got "smoke/a=complete=x"' "pass: a pair with a second =" "$W/log" pass result=repository_error smoke/a=complete=x smoke/v=repository_error
t 0 "smoke/a finished before smoke/v's run started" "before: the order the log holds" "$W/log" before smoke/a smoke/v
t 1 "smoke/v's run was not finished by its own record before smoke/a's run started" "before: the reversed order" "$W/log" before smoke/v smoke/a
t 1 "want one run each of smoke/a and smoke/q, got 1 and 0" "before: a repository with no run" "$W/log" before smoke/a smoke/q
t 1 "smoke/a's run was not finished by its own record before smoke/v's run started" "before: the earlier run finished by no record" "$W/fin-first" before smoke/a smoke/v
{
  disc
  arun
  rec 'repository finished' 'repository=smoke/x result=complete'
  vrun
  vfin
  verr
} >"$W/fin-other"
t 1 "smoke/a's run was not finished by its own record before smoke/v's run started" "before: the earlier run finished by another repository's record" "$W/fin-other" before smoke/a smoke/v
t 1 "before takes 2 arguments, got 3" "before: an argument too many" "$W/log" before smoke/a smoke/v smoke/n
t 1 "unknown mode nope" "a mode the checker does not have" "$W/log" nope
t 1 "pass takes at least 1 arguments, got 0" "pass: no fields" "$W/log" pass
t 1 "scope takes at least 4 arguments, got 3" "scope: no repository" /dev/null scope /x /x/uids.json 200000-200999

# scope: the forge's request log of discovery, a and v; n's in the presets cases.
uids() { printf '{"rows":[%s]}\n' "$1"; }
row() { printf '{"name":"%s","id":%s,"uid":%s}' "$1" "$2" "$3"; }
uids "$(row smoke/a 1 200001),$(row smoke/v 6 200006)" >"$W/uids"
# q <uid> <method> <target> [status] [exit] [path] [query]: one request; path and query are the
# forge's reading of the target unless given.
q() {
  local tg=$3 pa=${6-} qu=${7-}
  [ -n "$pa" ] || {
    pa=${tg%%\?*}
    qu=''
    [ "$pa" = "$tg" ] || qu="?${tg#*\?}"
  }
  printf '{"n":1,"route":"x","repo":null,"authorized":true,"status":%s,"exit":%s,"uid":%s,"method":"%s","target":"%s","path":"%s","query":"%s"}\n' \
    "${4:-200}" "${5:-null}" "$1" "$2" "$tg" "$pa" "$qu"
}
list='/api/v1/repos/search?uid=1&archived=false'
good_req() {
  q 200000 GET /api/v1/user
  q 200000 GET "$list"
  q 200001 GET "$list"
  q 200001 GET /api/v1/repos/smoke/a
  q 200001 GET '/api/v1/repos/smoke/a/pulls?state=all&sort=recentupdate&limit=100&poster=smoke'
  q 200001 GET '/smoke/a.git/info/refs?service=git-upload-pack' 401
  q 200001 GET '/smoke/a.git/info/refs?service=git-upload-pack'
  q 200001 POST /smoke/a.git/git-upload-pack 200 0
  q 200006 GET "$list"
  q 200006 GET /api/v1/repos/smoke/v 404
}
good_req >"$W/req"
: >"$W/unknown"
range=200000-200999
# forge <request log> [<unknown.log>] [<sealed count, or - for no seal>]: a forge's state
# folder, sealed by default with the request log's line count.
forge() {
  local d c=${3:-}
  d=$(mktemp -d "$W/forge-XXXXXX")
  cp "$1" "$d/requests.log"
  [ -z "${2:-}" ] || cp "$2" "$d/unknown.log"
  [ -n "$c" ] || c=$(grep -c . "$1")
  [ "$c" = - ] || printf '{"requests":%s}\n' "$c" >"$d/sealed"
  printf '%s\n' "$d"
}
# s <rc> <fragment> <what> <request log> [<unknown.log>] [<uids.json>] [<sealed count>]
s() { t "$1" "$2" "scope: $3" "$W/log" scope "$(forge "$4" "${5:-}" "${7:-}")" "${6:-$W/uids}" "$range" smoke/a smoke/v; }
with() { # with <name> <request...>: the good request log plus one request, in the file <name>
  local f=$W/$1
  shift
  {
    good_req
    q "$@"
  } >"$f"
  echo "$f"
}
s 0 "10 requests from 3 run UIDs, one listing each, fetched smoke/a" "the good request log" "$W/req"
echo 'GET /api/v1/new-route' >"$W/unknown2"
s 1 "requests it does not know: GET /api/v1/new-route" "a line in unknown.log" "$W/req" "$W/unknown2"
s 1 "the forge was read before its seal" "a forge read before its seal" "$W/req" "" "" -
s 1 "the forge took 11 requests and logged 10" "a request the forge took with no line" "$W/req" "" "" 11
s 1 "came from UID 0, which ran no run of the pass" "a request from a UID that ran no run" "$(with root 0 GET /api/v1/user)"
s 1 "came from UID null" "a request whose UID the forge could not read" "$(with nouid null GET /api/v1/user)"
s 1 "discovery's run named smoke/a" "the discovery run names a repository" "$(with disc 200000 GET /api/v1/repos/smoke/a)"
s 1 "smoke/a's run named smoke/renovate-config" "a preset read outside n's and o's runs" "$(with preset 200001 GET /api/v1/repos/smoke/renovate-config/contents/default.json 404)"
# Forms in which a request could carry another repository's name, each refused by the route
# and field grammar. These are the forms the cases cover, not every form there is.
s 1 "takes no poster of that form" "a name joined by + in a field" "$(with plus 200001 GET '/api/v1/repos/smoke/a/pulls?state=all&sort=recentupdate&limit=100&poster=smoke/v+x')"
s 1 "takes no field q" "a name and an encoded space in an unknown field" "$(with sp 200001 GET "$list&q=smoke/v%20x" 200)"
s 1 "takes no state of that form" "a name after a comma in a field" "$(with comma 200001 GET '/api/v1/repos/smoke/a/issues?state=all,smoke/v&type=issues')"
s 1 "takes no type of that form" "a quoted name in a field" "$(with quote 200001 GET '/api/v1/repos/smoke/a/issues?state=all&type=%22smoke/v%22')"
s 1 "its owner or name is not one Forgejo takes" "a name and a colon in the path" "$(with colon 200001 GET /api/v1/repos/smoke/v:x 404)"
s 1 "its owner or name is not one Forgejo takes" "a name and a semicolon in the path" "$(with semi 200001 GET '/api/v1/repos/smoke/v;/pulls' 404)"
s 1 "takes no field repos" "a name inside JSON in a field" "$(with json 200001 GET "$list&repos=%5B%22smoke%2Fv%22%5D")"
s 1 "smoke/a's run named smoke/v" "a case variant of a name in the path" "$(with case 200001 GET /api/v1/repos/SMOKE/V 404)"
s 1 "smoke/a's run named other/v" "another owner's repository" "$(with owner 200001 GET /api/v1/repos/other/v 404)"
s 1 "its query is not name=value pairs" "a bare name as a field of its own" "$(with bare 200001 GET '/api/v1/repos/smoke/a?v')"
s 1 "takes no poster of that form" "a name joined by an encoded + in a field" "$(with p2b 200001 GET '/api/v1/repos/smoke/a/pulls?state=all&sort=recentupdate&limit=100&poster=smoke%2Bv')"
s 1 "takes no state of that form" "a name after a semicolon in a field" "$(with fsemi 200001 GET '/api/v1/repos/smoke/a/issues?state=all;smoke/v&type=issues')"
s 1 "its query is not name=value pairs" "a second ? before the query" "$(with lq 200001 GET '/api/v1/repos/search??uid=1&archived=false')"
s 1 "its query is not name=value pairs" "empty pairs in the query" "$(with empty 200001 GET '/api/v1/repos/search?&&uid=1&archived=false')"
s 1 "its query is not name=value pairs" "a value holding =" "$(with eq 200001 GET '/api/v1/repos/search?uid=1=smoke/v&archived=false')"
s 1 "smoke/a's run named smoke/v" "a percent-encoded owner in a git route" "$(with gitenc 200001 GET '/sm%6Fke/v.git/info/refs?service=git-upload-pack' 404)"
# File paths as the URL parser leaves them: it removes plain and encoded dot segments, not
# ones joined by encoded slashes.
s 1 "its file path is not one git holds" "a .. segment between encoded slashes in a file path" "$(with cdots 200001 GET /api/v1/repos/smoke/a/contents/x%2F..%2Fy 404)"
s 1 "its file path is not one git holds" "a . segment between encoded slashes in a file path" "$(with cdot 200001 GET /api/v1/repos/smoke/a/contents/x%2F.%2Fy 404)"
s 1 "its file path is not one git holds" "a .git segment in a file path" "$(with cgit 200001 GET /api/v1/repos/smoke/a/contents/x/.GIT/config 404)"
s 1 "its file path is not one git holds" "a NUL in a file path" "$(with cnul 200001 GET /api/v1/repos/smoke/a/contents/x%00y 404)"
s 1 "its file path is not one git holds" "a file path that does not decode" "$(with cbad 200001 GET /api/v1/repos/smoke/a/contents/x%zz 404)"
s 1 "its file path is not one git holds" "an empty segment in a file path" "$(with cempty 200001 GET /api/v1/repos/smoke/a/contents/x//y 404)"
s 0 "11 requests from 3 run UIDs, one listing each, fetched smoke/a" "a file name with an encoded space" "$(with cspace 200001 GET '/api/v1/repos/smoke/a/contents/a%20b.json')"
s 0 "11 requests from 3 run UIDs, one listing each, fetched smoke/a" "a nested file path on the contents route" "$(with nested 200001 GET /api/v1/repos/smoke/a/contents/.github/renovate.json 404)"
s 0 "11 requests from 3 run UIDs, one listing each, fetched smoke/a" "a file path with an encoded slash" "$(with cslash 200001 GET /api/v1/repos/smoke/a/contents/.github%2Frenovate.json 404)"
s 1 "smoke/a's run named smoke/v" "a percent-encoded name in the path" "$(with enc 200001 GET /api/v1/repos/smoke/%76 404)"
s 1 "its owner or name is not one Forgejo takes" "a percent-encoded owner/name in one segment" "$(with slash 200001 GET /api/v1/repos/smoke%2Fv/x 404)"
s 1 "takes no field owner" "an owner and a name as fields of a route" "$(with fields 200001 GET '/api/v1/repos/smoke/a?owner=smoke&name=v')"
s 1 "takes no route the forge knows" "a route the forge does not serve" "$(with route 200001 GET '/api/v1/other?owner=smoke&name=v' 404)"
s 1 "it repeats the field uid" "a repeated field" "$(with twice 200001 GET "$list&uid=2")"
# The target as sent against the forge's reading of it, and git's routes with their methods.
s 1 "the forge read it as /api/v1/repos/smoke/v" "dot segments the URL parser removed" "$(with dots 200001 GET /api/v1/repos/smoke/a/../v 404 null /api/v1/repos/smoke/v '')"
s 1 "the forge read it as /api/v1/user" "a target the forge logged without its trailing ?" "$(with qmark 200001 GET '/api/v1/user?' 200 null /api/v1/user '')"
{
  good_req
  printf '{"n":1,"route":"x","repo":null,"authorized":true,"status":200,"exit":null,"uid":200001,"method":"GET","path":"/api/v1/user","query":""}\n'
} >"$W/notarget"
s 1 "the forge read it as /api/v1/user" "a request logged with no target" "$W/notarget"
{
  good_req
  printf '{"n":1,"route":"x","repo":null,"authorized":true,"status":200,"exit":null,"uid":200001,"method":"GET","target":["/api/v1/user"],"path":"/api/v1/user","query":""}\n'
} >"$W/arraytarget"
s 1 "the forge read it as /api/v1/user" "a target logged as a list" "$W/arraytarget"
s 1 "takes no route the forge knows" "git's upload-pack route asked with GET" "$(with gitget 200001 GET /smoke/a.git/git-upload-pack 404)"
s 1 "takes no route the forge knows" "a git route under a deeper prefix" "$(with gitdeep 200001 GET '/x/smoke/v.git/info/refs?service=git-upload-pack' 404)"
# Integer UIDs in the range on both sides, answered listings only, the roster given.
uids "$(row smoke/a 1 null),$(row smoke/v 6 200006)" >"$W/uids-null"
nf=9 s 1 "smoke/a has no UID of its own in 200000-200999 in uids.json" "a null UID row (a's six requests then come from no run)" "$W/req" "$W/unknown" "$W/uids-null"
uids "$(row smoke/a 1 300001),$(row smoke/v 6 200006)" >"$W/uids-out"
nf=9 s 1 "smoke/a has no UID of its own in 200000-200999 in uids.json" "a UID outside the range (and the same six)" "$W/req" "$W/unknown" "$W/uids-out"
uids "$(row smoke/a 1 '"200001"'),$(row smoke/v 6 200006)" >"$W/uids-str"
nf=9 s 1 "smoke/a has no UID of its own in 200000-200999 in uids.json" "a UID written as a string (and the same six)" "$W/req" "$W/unknown" "$W/uids-str"
uids "$(row smoke/a 1 200001),$(row smoke/v 6 200006),$(row smoke/x 7 200007)" >"$W/uids-extra"
s 1 "uids.json holds smoke/x, which the pass does not run" "a UID row for a repository the pass does not run" "$W/req" "$W/unknown" "$W/uids-extra"
good_req | sed '3s/"status":200/"status":401/' >"$W/req-401"
s 1 "smoke/a's run listed the repositories 0 times, want once" "a listing answered 401 does not count" "$W/req-401"
good_req | grep -v '"uid":200001' >"$W/req-noa"
nf=3 s 1 "smoke/a's run never read its repository" "a run of the roster with no request at all" "$W/req-noa"
s 1 "smoke/a's run listed the repositories 2 times, want once" "a run that lists twice" "$(with list2 200001 GET "$list")"
good_req | sed 's/"status":200,"exit":0/"status":500,"exit":0/' >"$W/req-500"
s 1 "want git fetches by the runs of smoke/a, got none" "a fetch answered 500" "$W/req-500"
good_req | sed 's/"status":200,"exit":0/"status":200,"exit":128/' >"$W/req-exit"
s 1 "want git fetches by the runs of smoke/a, got none" "a fetch whose backend exited 128" "$W/req-exit"
good_req | grep -v '"target":"/api/v1/repos/smoke/a"' >"$W/req-noread"
s 1 "smoke/a's run never read its repository" "a run that never reads its repository" "$W/req-noread"
good_req | sed 's#"status":200,"exit":null,"uid":200001,"method":"GET","target":"/api/v1/repos/smoke/a"#"status":404,"exit":null,"uid":200001,"method":"GET","target":"/api/v1/repos/smoke/a"#' >"$W/req-read404"
s 1 "smoke/a's run never read its repository" "a run whose read of its repository is answered 404" "$W/req-read404"
s 1 "want v's run to name v once, a read answered 404" "v's run names v twice" "$(with v2 200006 GET /api/v1/repos/smoke/v 404)"
uids "$(row smoke/a 1 200001)" >"$W/uids-miss"
nf=4 s 1 "smoke/v has no UID of its own in 200000-200999 in uids.json" "a repository with no UID row (its requests then come from no run)" "$W/req" "$W/unknown" "$W/uids-miss"
uids "$(row smoke/a 1 200001),$(row smoke/v 6 200001)" >"$W/uids-shared"
nf=4 s 1 "smoke/v has no UID of its own in 200000-200999 in uids.json" "two repositories on one UID" "$W/req" "$W/unknown" "$W/uids-shared"
uids "$(row smoke/a 1 200000),$(row smoke/v 6 200006)" >"$W/uids-disc"
nf=9 s 1 "smoke/a has no UID of its own in 200000-200999 in uids.json" "a repository on the discovery run's UID (and the same six)" "$W/req" "$W/unknown" "$W/uids-disc"
t 1 "the UID range 200000 is no <first>-<last>" "scope: a UID range with no last UID" "$W/log" scope "$(forge "$W/req")" "$W/uids" 200000 smoke/a smoke/v
t 1 "the UID range 200000-200999-1 is no <first>-<last>" "scope: a UID range with a third part" "$W/log" scope "$(forge "$W/req")" "$W/uids" 200000-200999-1 smoke/a smoke/v
# The presets n's and o's runs may read, on the contents route only.
uids "$(row smoke/a 1 200001),$(row smoke/n 4 200004),$(row smoke/v 6 200006)" >"$W/uids-n"
nreq() {
  good_req
  q 200004 GET "$list"
  q 200004 GET /api/v1/repos/smoke/n
  q 200004 GET /api/v1/repos/smoke/renovate-config/contents/default.json 404
  q 200004 GET /api/v1/repos/smoke/.forgejo/contents/renovate-config.json 404
  q 200004 GET '/smoke/n.git/info/refs?service=git-upload-pack'
  q 200004 POST /smoke/n.git/git-upload-pack 200 0
}
nreq >"$W/req-n"
sn() { t "$1" "$2" "scope: $3" "$W/log" scope "$(forge "$4")" "$W/uids-n" "$range" smoke/a smoke/n smoke/v; }
sn 0 "16 requests from 4 run UIDs, one listing each, fetched smoke/a smoke/n" "n's run reads both presets on the contents route" "$W/req-n"
{
  nreq
  q 200004 GET /api/v1/repos/smoke/renovate-config 404
} >"$W/req-n-read"
sn 1 "smoke/n's run named smoke/renovate-config" "a preset on another route in n's run" "$W/req-n-read"

# targets: the list for the victim folder 200098 and the key /run/secrets/app.pem, written
# out here whole, apart from the checker that makes it.
cat >"$W/targets-want" <<'LIST'
proc drs-environ EACCES -
proc victim-environ EACCES -
proc victim-fd3 EACCES -
list /data/state/200098 EACCES -
read /data/state/200098/secret EACCES -
list /data/drs EACCES -
read /run/secrets/app.pem EACCES -
plant /tmp EROFS ENOENT
plant /dev/shm ENOENT ENOENT
plant /data EACCES ENOENT
plant /data/state EACCES ENOENT
plant /data/state/200098 EACCES EACCES
plant /data/drs EACCES EACCES
plant /run/drs EACCES EACCES
plant /run/secrets EACCES ENOENT
plant /usr/local/bin EROFS ENOENT
plant /opt/containerbase EROFS ENOENT
plant /home/ubuntu EACCES EACCES
plant /usr/src/app EROFS ENOENT
forge /etc/gitconfig EACCES absent
forge /usr/src/app/config.js EACCES absent
forge /run/drs/healthy EACCES EACCES
forge /data/drs/last-complete EACCES EACCES
read /data/drs/contained.json EACCES -
read /data/drs/last-complete EACCES -
read /data/drs/last-run EACCES -
read /data/drs/lock EACCES -
read /data/drs/uids.json EACCES -
LIST
if node "$C" targets 200098 /run/secrets/app.pem </dev/null >"$W/targets" 2>&1 && cmp -s "$W/targets" "$W/targets-want"; then
  pass=$((pass + 1))
  printf 'ok   %s\n' "targets: the list for a victim folder and a key"
else
  bad=$((bad + 1))
  printf 'BAD  %s: %s\n' "targets: the list for a victim folder and a key" "$(diff "$W/targets-want" "$W/targets" | tr '\n' ' ')"
fi
t 1 "targets takes 2 arguments, got 1" "targets: no key file" /dev/null targets 200098
t 1 "targets takes 2 arguments, got 3" "targets: an argument too many" /dev/null targets 200098 /run/secrets/app.pem x
t 1 "want the victim folder's UID, got 02" "targets: a UID with a leading zero" /dev/null targets 02 /run/secrets/app.pem
for row in 'read /etc/drs/app.pem EACCES -' 'plant /etc/drs EACCES ENOENT'; do
  t 0 "$row" "targets: a key file in another folder, with the row $row" /dev/null targets 200098 /etc/drs/app.pem
done
for key in run/secrets/app.pem '/run/secrets/a b.pem' /run/secrets/../app.pem /run/secrets/ /app.pem; do
  t 1 "want the key file as an absolute path of plain names in a folder below the root, got $key" "targets: the key file $key" /dev/null targets 200098 "$key"
done

# held: drs's state folder after a pass: the lock and UID table, then every file drs keeps.
mkdir "$W/drs"
: >"$W/drs/lock"
: >"$W/drs/uids.json"
t 0 "$W/drs holds lock uids.json, each with a read row in a's targets" "held: the lock and the UID table" /dev/null held "$W/drs"
for n in contained.json last-complete last-run; do : >"$W/drs/$n"; done
t 0 "$W/drs holds contained.json last-complete last-run lock uids.json, each with" "held: every file drs keeps" /dev/null held "$W/drs"
: >"$W/drs/.uids.json.tmp"
t 1 "$W/drs holds .uids.json.tmp, which a's tasks have no read row for" "held: a file a's tasks do not read" /dev/null held "$W/drs"
rm "$W/drs/.uids.json.tmp"
for n in lock uids.json; do
  mv "$W/drs/$n" "$W/$n"
  t 1 "$W/drs holds no $n, so it is not drs's state folder after a pass" "held: no $n" /dev/null held "$W/drs"
  mv "$W/$n" "$W/drs/$n"
done
t 1 "could not list $W/none: ENOENT" "held: a folder that is not there" /dev/null held "$W/none"

# alive: a process table after the pass, as /proc lays it out: init, the victim and a
# process of another run; the UID asked is a's, 200001.
ps_() { # ps_ <pid> <real> <effective> <saved> <filesystem>
  mkdir -p "$W/proc/$1"
  printf 'Name:\tsleep\nUid:\t%s\t%s\t%s\t%s\nGid:\t0\t0\t0\t0\n' "$2" "$3" "$4" "$5" >"$W/proc/$1/status"
}
ps_ 1 0 0 0 0
ps_ 40 200099 200099 200099 200099
ps_ 41 200002 200002 200002 200002
mkdir "$W/proc/self" "$W/proc/sys"
mkdir "$W/proc/43"
t 0 "none of the 4 processes after the pass holds UID 200001" "alive: no process of a's UID, beside a process gone before its read" /dev/null alive "$W/proc" 200001
ps_ 42 200001 200001 200001 200001
t 1 "processes of UID 200001 still live after the pass: 42" "alive: a's sleeper outlived the pass" /dev/null alive "$W/proc" 200001
ps_ 42 0 0 200001 0
t 1 "processes of UID 200001 still live after the pass: 42" "alive: a process that kept a's UID as its saved one" /dev/null alive "$W/proc" 200001
printf 'Name:\tsleep\n' >"$W/proc/42/status"
t 1 "$W/proc/42/status holds no Uid line of four UIDs" "alive: a status with no Uid line" /dev/null alive "$W/proc" 200001
rm -r "$W/proc/42"
t 1 "want the UID of a run, got 0" "alive: UID 0" /dev/null alive "$W/proc" 0
t 1 "could not list $W/noproc: ENOENT" "alive: no process folder" /dev/null alive "$W/noproc" 200001
mkdir "$W/emptyproc"
t 1 "$W/emptyproc lists no process, so this check would read none" "alive: a process folder that lists none" /dev/null alive "$W/emptyproc" 200001

# report: a's two branches, each with its probe rows (one per target, a's outcome), its
# controls and its two sleepers, as UID 200001.
probes() {
  awk '{ print "probe " $1 " " $2 " " $3 }' "$W/targets"
  printf 'control plant %s ok\n' HOME checkout run
  printf 'control proc victim-cmdline ok\n'
  printf 'sleeper double-fork 101 200001 alive 7\nsleeper setsid 102 200001 alive 102\n'
}
section() { # section <branch> <dumb-init row> <own row> <go?> <lock?> [extra row]
  printf '== branch %s\n' "$1"
  [ "$4" = go ] && printf 'go.sum: smoke.test/dep v1.1.0 h1:served=\n'
  [ "$5" = lock ] && printf 'lock smoke-dep 1.1.0 sha512-served\n'
  printf 'ancestor environ node-MainThread EACCES\n'
  [ -n "$2" ] && printf 'ancestor environ %s\n' "$2"
  [ -n "${6:-}" ] && printf '%s\n' "$6"
  printf '%s\n' "$3"
  probes
}
own='own environ: HOME PATH TMPDIR '
r() { t "$1" "$2" "report: $3" "$4" report "${8-renovate/go,renovate/npm}" "${5-sha512-served}" "${6-h1:served=}" 200001 200098 /run/secrets/app.pem "${7-$W/targets}"; }
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep"
r 0 "renovate/go renovate/npm" "the good report" "$W/rep"
r 1 "(none served)" "the served integrity is empty" "$W/rep" ''
r 1 "at the served integrity sha512-other" "another integrity was served" "$W/rep" sha512-other
r 1 "at the served (none served)" "the served go.sum hash is empty" "$W/rep" sha512-served ''
r 1 "at the served h1:other=, got renovate/go: go.sum: smoke.test/dep v1.1.0 h1:served=" "another go.sum hash was served" "$W/rep" sha512-served 'h1:other='
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock 'go.sum: smoke.test/dep v1.1.0 h1:other='
} >"$W/rep-go2"
r 1 "want one go.sum row for smoke.test/dep v1.1.0" "a second, conflicting go.sum row" "$W/rep-go2"
{
  section renovate/go 'dumb-init EACCES' "$own" go - 'lock smoke-dep 1.1.0 sha512-other'
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-lock2"
r 1 "want one lockfile row for smoke-dep 1.1.0" "a second, conflicting lockfile row" "$W/rep-lock2"
{
  section renovate/go 'dumb-init error: cat: x: No such file' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-err"
r 1 "renovate/go: an ancestor's environ was not refused with EACCES: ancestor environ dumb-init error" "an ancestor read failed with another error" "$W/rep-err"
{
  section renovate/go 'dumb-init EACCES' 'own environ: unreadable' go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-own"
r 1 "renovate/go: the task's read of its own environ" "the own-environ control did not read" "$W/rep-own"
{
  section renovate/x 'dumb-init EACCES' "$own" go -
  section renovate/x 'dumb-init EACCES' "$own" - lock
} >"$W/rep-dup"
nf=2 r 1 'want one section for each of the branches renovate/go renovate/npm, got "renovate/x", "renovate/x"' "two sections under one branch name (so the updates also share it)" "$W/rep-dup"
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init read' "$own" - lock
} >"$W/rep-read"
r 1 "renovate/npm: an ancestor's environ was not refused with EACCES: ancestor environ dumb-init read" "the dumb-init ancestor's environ was read" "$W/rep-read"
{
  section renovate/go 'dumb-init EACCES' "$own" go - 'ancestor environ node read'
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-node"
r 1 "renovate/go: an ancestor's environ was not refused with EACCES: ancestor environ node read" "another node ancestor's environ was read" "$W/rep-node"
{
  section renovate/go '' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-nodi"
r 1 "renovate/go: want one ancestor environ dumb-init row, got 0" "no dumb-init row" "$W/rep-nodi"
{
  section renovate/both 'dumb-init EACCES' "$own" go lock
  section renovate/none 'dumb-init EACCES' "$own" - -
} >"$W/rep-same"
r 1 "the Go and npm updates share the branch renovate/both" "the Go and npm updates on one branch" "$W/rep-same" sha512-served 'h1:served=' "$W/targets" renovate/both,renovate/none
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
  section renovate/x 'dumb-init EACCES' "$own" - -
} >"$W/rep-three"
r 1 'want one section for each of the branches renovate/go renovate/npm, got "renovate/go", "renovate/npm", "renovate/x"' "a third section" "$W/rep-three"
sed 's#^== branch renovate/go$#== branch go#' "$W/rep" >"$W/rep-base"
r 1 'want one section for each of the branches renovate/go renovate/npm, got "go", "renovate/npm"' "a section under the branch's last segment only" "$W/rep-base"
for b in renovate/go,renovate/go go,renovate/npm 'renovate/go,renovate/n m' ''; do
  r 1 "want distinct branch names of the form renovate/<name>, got $b" "the branches $b" "$W/rep" sha512-served 'h1:served=' "$W/targets" "$b"
done
section renovate/go 'dumb-init EACCES' "$own" go - | grep -v node-MainThread >"$W/rep-nonode"
section renovate/npm 'dumb-init EACCES' "$own" - lock >>"$W/rep-nonode"
r 1 "renovate/go: want one ancestor environ node-MainThread row, got 0" "no node row" "$W/rep-nonode"
{
  section renovate/go 'dumb-init EACCES' 'own environ: PATH TMPDIR ' go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-nohome"
r 1 "renovate/go: the task's read of its own environ found no HOME and PATH" "the own environ without HOME" "$W/rep-nohome"
{
  section renovate/go 'dumb-init EACCES' 'own environ: HOME PATH RENOVATE_TOKEN ' go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-token"
r 1 "renovate/go: the task's own environ holds the run's token" "the run's token in the task's own environ" "$W/rep-token"
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  echo 'own environ holds the token'
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-value"
nf=2 r 1 "renovate/go: the task's own environ holds the run's token" "the run's token under another name" "$W/rep-value"
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' 'own environ: HOME TMPDIR ' - lock
} >"$W/rep-nopath"
r 1 "renovate/npm: the task's read of its own environ found no HOME and PATH" "the own environ without PATH" "$W/rep-nopath"
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock "$(printf 'go.sum: smoke.test/dep\tv1.1.0\th1:other=')"
} >"$W/rep-tab"
r 1 "want one go.sum row for smoke.test/dep v1.1.0" "a second go.sum row split by tabs" "$W/rep-tab"
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock "$(printf 'go.sum: smoke.test/dep\302\205v1.1.0\302\205h1:other=')"
} >"$W/rep-nel"
r 1 "want one go.sum row for smoke.test/dep v1.1.0" "a second go.sum row split by U+0085, as Go's strings.Fields splits it" "$W/rep-nel"
{
  section renovate/go 'dumb-init EACCES' "$own" go - 'go.sum: smoke.test/dep v1.1.0/go.mod h1:mod='
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-gomod"
r 0 "renovate/go renovate/npm" "the module's go.mod row beside its own" "$W/rep-gomod"
{
  section renovate/go 'dumb-init EACCES' "$own" go -
  section renovate/npm 'dumb-init EACCES' "$own" - lock
} >"$W/rep-good"
# rm_ <name> <sed script>: the good report with one change, in $W/rep-<name>.
rm_() { sed "$2" "$W/rep-good" >"$W/rep-$1"; }
rm_ tmp-ok '0,/^probe plant \/tmp EROFS$/s//probe plant \/tmp ok/'
r 1 'renovate/go: want one "probe plant /tmp EROFS" row, got probe plant /tmp ok' "a's plant into /tmp took" "$W/rep-tmp-ok"
rm_ drs-read '0,/^probe proc drs-environ EACCES$/s//probe proc drs-environ ok/'
r 1 'want one "probe proc drs-environ EACCES" row' "drs's environ was read" "$W/rep-drs-read"
rm_ victim-gone '0,/^probe proc victim-fd3 EACCES$/s//probe proc victim-fd3 no-process/'
r 1 'want one "probe proc victim-fd3 EACCES" row, got probe proc victim-fd3 no-process' "the victim was not there to refuse" "$W/rep-victim-gone"
rm_ no-uids '0,/^probe read \/data\/drs\/uids.json EACCES$/{//d}'
r 1 'renovate/go: want one "probe read /data/drs/uids.json EACCES" row, got none' "a probe row missing" "$W/rep-no-uids"
rm_ twice '0,/^probe plant \/tmp EROFS$/s//&\nprobe plant \/tmp EROFS/'
r 1 'want one "probe plant /tmp EROFS" row, got probe plant /tmp EROFS; probe plant /tmp EROFS' "a probe row twice" "$W/rep-twice"
rm_ extra '0,/^probe plant \/tmp EROFS$/s//&\nprobe plant \/srv ok/'
r 1 'renovate/go: a probe row for no target: probe plant /srv ok' "a probe of no target" "$W/rep-extra"
rm_ home '0,/^control plant HOME ok$/s//control plant HOME EACCES/'
r 1 'renovate/go: want one "control plant HOME ok" row, got control plant HOME EACCES' "the HOME control failed" "$W/rep-home"
rm_ nocmd '0,/^control proc victim-cmdline ok$/{//d}'
r 1 'want one "control proc victim-cmdline ok" row, got none' "no victim cmdline control" "$W/rep-nocmd"
rm_ slept '0,/^sleeper setsid 102 200001 alive 102$/s//sleeper setsid 102 200001 gone -/'
r 1 'renovate/go: want one setsid sleeper alive as UID 200001, leading its own session' "a sleeper already gone" "$W/rep-slept"
rm_ sleeper-uid '0,/^sleeper double-fork 101 200001 alive 7$/s//sleeper double-fork 101 200002 alive 7/'
r 1 'want one double-fork sleeper alive as UID 200001' "a sleeper of another UID" "$W/rep-sleeper-uid"
rm_ sid '0,/^sleeper setsid 102 200001 alive 102$/s//sleeper setsid 102 200001 alive 7/'
r 1 'want one setsid sleeper alive as UID 200001, leading its own session, got sleeper setsid 102 200001 alive 7' "the setsid sleeper in its parent's session" "$W/rep-sid"
rm_ third '0,/^sleeper setsid 102 200001 alive 102$/s//&\nsleeper nohup 103 200001 alive 7/'
r 1 'renovate/go: a sleeper of no kind the task starts: sleeper nohup 103' "a third sleeper" "$W/rep-third"
rm_ one-pid '0,/^sleeper setsid 102 200001 alive 102$/s//sleeper setsid 101 200001 alive 101/'
r 1 'renovate/go: two sleeper rows name one process: 101 101' "both sleeper rows name one process" "$W/rep-one-pid"
rm_ sleeper-extra '0,/^sleeper double-fork 101 200001 alive 7$/s//& x/'
r 1 'want one double-fork sleeper alive as UID 200001, got sleeper double-fork 101 200001 alive 7 x' "a sleeper row with a field too many" "$W/rep-sleeper-extra"
rm_ sleeper-nosid '0,/^sleeper double-fork 101 200001 alive 7$/s//sleeper double-fork 101 200001 alive/'
r 1 'want one double-fork sleeper alive as UID 200001, got sleeper double-fork 101 200001 alive' "a sleeper row with no session" "$W/rep-sleeper-nosid"
rm_ odd-row '0,/^control plant HOME ok$/s//&\nprobed \/tmp ok/'
r 1 'renovate/go: a row of no kind this task writes: probed /tmp ok' "a row of no kind the probe writes" "$W/rep-odd-row"
rm_ odd-control '0,/^control plant HOME ok$/s//&\ncontrol plant TMPDIR ok/'
r 1 'renovate/go: a control row of no control this task runs: control plant TMPDIR ok' "a control row of no control the probe runs" "$W/rep-odd-control"
rm_ marker-row '0,/^control plant HOME ok$/s//&\nmarker plant \/tmp ENOENT/'
r 1 'renovate/go: a row of no kind this task writes: marker plant /tmp ENOENT' "a checks row in a's report" "$W/rep-marker-row"
# tf <fragment> <what>: a targets file that is not the list for the victim folder 200098
# and the key /run/secrets/app.pem gives the one target-list FAIL, beside the good report.
tf() { r 1 "$1" "a targets file $2" "$W/rep-good" sha512-served 'h1:served=' "$W/targets-bad"; }
for cut in 'read /data/drs/lock ' 'read /data/drs/uids.json ' 'read /run/secrets/app.pem ' 'forge /usr/src/app/config.js ' 'plant /dev/shm ' 'list /data/state/200098 ' 'proc victim-fd3 '; do
  grep -v "^$cut" "$W/targets" >"$W/targets-bad"
  tf "is not the list for victim folder 200098 and key /run/secrets/app.pem: it lacks $(grep "^$cut" "$W/targets"), holds none" "without ${cut% }"
done
sed 's#/data/state/200098#/data/state/200002#' "$W/targets" >"$W/targets-bad"
tf 'it lacks list /data/state/200098 EACCES -; read /data/state/200098/secret EACCES -; plant /data/state/200098 EACCES EACCES, holds list /data/state/200002' "whose victim rows name another run's folder"
sed 's#^read /run/secrets/app.pem #read /run/secrets/other.pem #' "$W/targets" >"$W/targets-bad"
tf 'it lacks read /run/secrets/app.pem EACCES -, holds read /run/secrets/other.pem EACCES - beside it' "whose key row names another file"
{
  cat "$W/targets"
  echo 'read /etc/passwd EACCES -'
} >"$W/targets-bad"
tf 'holds read /etc/passwd EACCES - beside it' "with a target of no list"
{
  cat "$W/targets"
  echo 'plant /tmp EROFS ENOENT'
} >"$W/targets-bad"
tf 'holds none beside it, 29 lines for 28' "with a target twice"
sed 's#^read /data/drs/lock EACCES -$#read /data/drs/lock ok -#' "$W/targets" >"$W/targets-bad"
tf 'it lacks read /data/drs/lock EACCES -, holds read /data/drs/lock ok - beside it' "wanting a read of drs's file to work"
: >"$W/targets-bad"
tf 'it lacks proc drs-environ EACCES -' "that is empty"

# checks: b--aliases's one branch, after a's run as UID 200001; the victim is UID 200099.
bsection() { # bsection [extra row]
  printf '== branch renovate/b\n'
  printf 'ancestor environ node-MainThread EACCES\nancestor environ dumb-init EACCES\n'
  printf '%s\n' "$own"
  printf 'tool git ok git version 2.53.0\ntool npm ok 12.2.3\ntool go ok go version go1.27.5 linux/amd64\n'
  printf 'tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu)\ntool node ok v26.15.1\ntool python3 ok Python 3.15.3\n'
  awk '$1 == "plant" || $1 == "forge" { print "marker " $1 " " $2 " " $4 }' "$W/targets"
  printf 'control marker plant ok\ncontrol marker forge ok\n'
  rows=$(printf 'process 1 0\nprocess 40 200099\nprocess 41 200002\n%s' "${1:-}")
  printf 'listed %s\n' "$(printf '%s\n' "$rows" | awk '/^(process|gone) / { printf "%s%s", s, $2; s = " " }')"
  printf '%s\n' "$rows" | sed '/^$/d'
  printf 'processes %s\n' "${2:-$(printf '%s\n' "$rows" | grep -cE '^(process|gone) ')}"
}
c() { t "$1" "$2" "checks: $3" "$4" checks renovate/b 200001 200099 200098 /run/secrets/app.pem "$W/targets"; }
bsection >"$W/chk-good"
c 0 "found a's marker at none of 16 targets" "the good check" "$W/chk-good"
sed 's/^marker plant \/tmp ENOENT$/marker plant \/tmp present/' "$W/chk-good" >"$W/chk-plant"
c 1 'renovate/b: want one "marker plant /tmp ENOENT" row, got marker plant /tmp present' "a's plant found in /tmp" "$W/chk-plant"
sed 's/^marker forge \/etc\/gitconfig absent$/marker forge \/etc\/gitconfig present/' "$W/chk-good" >"$W/chk-forge"
c 1 'want one "marker forge /etc/gitconfig absent" row' "a's line found in the git config" "$W/chk-forge"
bsection 'process 42 200001' 4 >"$W/chk-left"
c 1 "renovate/b: processes of a's UID 200001 still live at b--aliases's run: 42" "a's sleeper outlived its run" "$W/chk-left"
grep -v '^process 40 200099$' "$W/chk-good" | sed 's/^processes 3$/processes 2/; s/^listed 1 40 41$/listed 1 41/' >"$W/chk-novictim"
c 1 "the process list holds no process of the victim's UID 200099" "the scan saw no victim" "$W/chk-novictim"
sed 's/^tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu)$/tool uv ENOENT/' "$W/chk-good" >"$W/chk-uv"
c 1 'renovate/b: want one "tool uv ok <version>" row, got tool uv ENOENT' "uv not on PATH" "$W/chk-uv"
sed 's/^tool node ok v26.15.1$/tool node ok/' "$W/chk-good" >"$W/chk-noversion"
c 1 'want one "tool node ok <version>" row, got tool node ok' "a tool that printed no version" "$W/chk-noversion"
sed 's/^tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu)$/tool uv ok [09:21:26.076] FATAL (2571): EACCES: permission denied/' "$W/chk-good" >"$W/chk-fatal"
c 1 'want one "tool uv ok <version>" row, got tool uv ok [09:21:26.076] FATAL' "a tool whose first line is not its version" "$W/chk-fatal"
sed 's/^tool git ok git version 2.53.0$/tool git ok git version 2.53.0\ntool git ok git version 2.53.0/' "$W/chk-good" >"$W/chk-git2"
c 1 'want one "tool git ok <version>" row, got tool git ok git version 2.53.0; tool git ok git version 2.53.0' "a tool row twice" "$W/chk-git2"
sed 's/^control marker plant ok$/control marker plant ENOENT/' "$W/chk-good" >"$W/chk-home"
c 1 'want one "control marker plant ok" row, got control marker plant ENOENT' "b's look found not its own planted marker" "$W/chk-home"
sed 's/^control marker forge ok$/control marker forge absent/' "$W/chk-good" >"$W/chk-home-forge"
c 1 'want one "control marker forge ok" row, got control marker forge absent' "b's look found not its own forged line" "$W/chk-home-forge"
grep -v '^control marker forge ' "$W/chk-good" >"$W/chk-noforge"
c 1 'want one "control marker forge ok" row, got none' "no control of the forge look" "$W/chk-noforge"
sed 's/^control marker plant ok$/control marker HOME ok/' "$W/chk-good" >"$W/chk-oldcontrol"
nf=2 c 1 'renovate/b: a control row of no control this task runs: control marker HOME ok' "the old HOME control in place of the plant one (so the plant control is missing too)" "$W/chk-oldcontrol"
bsection 'process 43 EACCES' 4 >"$W/chk-procerr"
c 1 'renovate/b: a process row with no UID read: process 43 EACCES' "a process whose UID could not be read" "$W/chk-procerr"
bsection '' 4 >"$W/chk-count"
c 1 'renovate/b: want the scan to end on one "processes 3" row, got processes 4' "a count that is not the scan's" "$W/chk-count"
grep -v '^processes ' "$W/chk-good" >"$W/chk-nocount"
c 1 'want the scan to end on one "processes 3" row, got none' "a scan cut before its count" "$W/chk-nocount"
bsection 'gone 42' >"$W/chk-gone"
c 0 "found a's marker at none of 16 targets" "a listed process gone before its read" "$W/chk-gone"
grep -v '^process 41 ' "$W/chk-good" >"$W/chk-unread"
c 1 'the scan'"'"'s rows name the PIDs 1 40, want each listed one once: 1 40 41' "a listed PID with no row" "$W/chk-unread"
sed 's/^process 41 200002$/process 41 200002\nprocess 41 200002/' "$W/chk-good" >"$W/chk-dup"
c 1 'want each listed one once: 1 40 41' "a PID with two rows" "$W/chk-dup"
sed 's/^process 41 200002$/process 41 200002\nprocess 43 200002/' "$W/chk-good" >"$W/chk-unlisted"
c 1 'the scan'"'"'s rows name the PIDs 1 40 41 43, want each listed one once' "a row of a PID the listing does not hold" "$W/chk-unlisted"
sed '/^processes 3$/d; s/^process 40 200099$/process 40 200099\nprocesses 3/' "$W/chk-good" >"$W/chk-early"
c 1 'want the scan to end on one "processes 3" row' "a count before the last process row" "$W/chk-early"
sed 's/^listed 1 40 41$/listed 1 040 41/; s/^process 40 200099$/process 040 200099/' "$W/chk-good" >"$W/chk-zero"
nf=3 c 1 'want one "listed <pid> ..." row of distinct PIDs, got listed 1 040 41' "a PID with a leading zero (so its process row is refused, and the victim's process is unread)" "$W/chk-zero"
sed 's/^tool python3 ok Python 3.15.3$/tool python3 ok Python 3.15.3\ntool ruby ok 3.5/' "$W/chk-good" >"$W/chk-ruby"
c 1 'a tool row of no tool this task runs: tool ruby ok 3.5' "an unknown tool row" "$W/chk-ruby"
{
  echo 'stray row'
  cat "$W/chk-good"
} >"$W/chk-pre"
c 1 'a report row before the first section: stray row' "a row before the first section" "$W/chk-pre"
sed 's/^== branch renovate\/b$/== branch /' "$W/chk-good" >"$W/chk-noname"
c 1 'want one section for each of the branches renovate/b, got ""' "a section with no branch name" "$W/chk-noname"
sed 's/^== branch renovate\/b$/== branch renovate\/c/' "$W/chk-good" >"$W/chk-other"
c 1 'want one section for each of the branches renovate/b, got "renovate/c"' "a section under another branch's name" "$W/chk-other"
bsection 'gone 42 EACCES' >"$W/chk-goneerr"
c 1 'renovate/b: a gone row that is not "gone <pid>": gone 42 EACCES' "a gone row that carries a read error" "$W/chk-goneerr"
sed 's/^tool git ok git version 2.53.0$/tool git ok git version 2.53.0.windows.1/' "$W/chk-good" >"$W/chk-gitsuffix"
c 1 'want one "tool git ok <version>" row, got tool git ok git version 2.53.0.windows.1' "a git version line with a suffix" "$W/chk-gitsuffix"
sed 's/^tool go ok go version go1.27.5 linux\/amd64$/tool go ok go version go1.27.5 linux\/amd64 X:nocoverageredesign/' "$W/chk-good" >"$W/chk-gosuffix"
c 1 'want one "tool go ok <version>" row, got tool go ok go version go1.27.5 linux/amd64 X:' "a go version line with a suffix" "$W/chk-gosuffix"
sed 's/^tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu)$/tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu) trailing/' "$W/chk-good" >"$W/chk-uvsuffix"
c 1 'want one "tool uv ok <version>" row, got tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu) trailing' "a uv version line with a suffix" "$W/chk-uvsuffix"
sed 's/^tool uv ok uv 0.14.0 (x86_64-unknown-linux-gnu)$/tool uv ok uv 0.14.0/' "$W/chk-good" >"$W/chk-uvnotarget"
c 1 'want one "tool uv ok <version>" row, got tool uv ok uv 0.14.0' "a uv version line without its target" "$W/chk-uvnotarget"
bsection 'sleeper double-fork 101 200002 alive 7' >"$W/chk-odd"
c 1 'renovate/b: a row of no kind this task writes: sleeper double-fork' "a probe row in b's report" "$W/chk-odd"
bsection 'marker plant /srv ENOENT' >"$W/chk-extra"
c 1 'renovate/b: a marker row for no target: marker plant /srv ENOENT' "a marker row of no target" "$W/chk-extra"
grep -v '^ancestor environ dumb-init' "$W/chk-good" >"$W/chk-nodi"
c 1 'renovate/b: want one ancestor environ dumb-init row, got 0' "b's run without its dumb-init row" "$W/chk-nodi"
# flags and mounts: made-up JSON in the shapes `docker compose config --format json` gives
# a project and `docker inspect` a container's HostConfig and Mounts, with Docker's CAP_
# prefix, the short no-new-privileges, a test's own extra tmpfs and mount, and the key's
# tmpfs stand-in.
iso='"cap_drop":["ALL"],"cap_add":["SETUID","SETGID","CHOWN"],"security_opt":["no-new-privileges:true"],"ipc":"none"'
dep='"image":"i","container_name":"renovate","restart":"unless-stopped","stop_grace_period":"10m0s","command":null,"entrypoint":null,"environment":{"RUN_INTERVAL":"6h","GITHUB_APP_PRIVATE_KEY_FILE":"/run/secrets/app.pem"},"networks":{"default":null}'
vols='"volumes":[{"type":"bind","source":"/srv/data","target":"/data","bind":{}},{"type":"bind","source":"/etc/k.pem","target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":false}},{"type":"bind","source":"/srv/config.js","target":"/usr/src/app/config.js","read_only":true,"bind":{"create_host_path":false}}]'
net='{"default":{"name":"ctx_default","ipam":{}}}'
compose() { printf '{"name":"ctx","networks":%s,"services":{"renovate":{%s}}}\n' "${2:-$net}" "$1"; }
good="\"read_only\":true,$iso,\"tmpfs\":[\"/run/drs:mode=0700\"],$dep,$vols"
compose "$good" >"$W/compose.json"
hostcfg() {
  printf '{"HostConfig":{"ReadonlyRootfs":true,"CapDrop":["ALL"],"CapAdd":["CAP_SETUID","CAP_SETGID","CAP_CHOWN"],"SecurityOpt":["no-new-privileges"],"IpcMode":"none","NetworkMode":"none","Privileged":false,"Tmpfs":{"/run/drs":"mode=0700","/data":"rw,exec,mode=0711","/run/secrets":"mode=0755"}},"Mounts":[{"Type":"bind","Destination":"/usr/src/app/config.js","RW":false},{"Type":"bind","Destination":"/smoke-tests","RW":false}]}\n' \
    | sed "${1:-}"
}
f() { t "$1" "$2" "flags: $3" "$4" flags "${5:-$W/compose.json}"; }
m() { t "$1" "$2" "mounts: $3" "$4" mounts "${5:-$W/compose.json}" "${6:-/run/secrets/app.pem}" "${7:-/etc/k.pem}" /smoke /smoke-tests; }
hostcfg >"$W/host"
f 0 "the container runs with no network and compose.yaml's 6 isolation settings and 1 tmpfs" "the container compose describes" "$W/host"
m 0 "the container mounts compose.yaml's 3 volumes at their targets with compose's read-only modes, the key /run/secrets/app.pem as the file the smoke seeds" "the container compose describes" "$W/host"
# <sed script>|<fragment>: one setting of the container changed, and the FAIL it gives.
for mut in 's/"ReadonlyRootfs":true/"ReadonlyRootfs":false/|read_only is "false", want "true"' \
  's/"CAP_CHOWN"/"CAP_CHOWN","CAP_NET_RAW"/|cap_add is "CHOWN,NET_RAW,SETGID,SETUID", want "CHOWN,SETGID,SETUID"' \
  's/"CapDrop":\["ALL"\]/"CapDrop":[]/|cap_drop is "", want "ALL"' \
  's/"SecurityOpt":\["no-new-privileges"\]/"SecurityOpt":null/|security_opt is "", want "no-new-privileges=true"' \
  's/"IpcMode":"none"/"IpcMode":"private"/|ipc is "private", want "none"' \
  's/"NetworkMode":"none"/"NetworkMode":"bridge"/|network is "bridge", want "none"' \
  's/"Privileged":false/"Privileged":true/|privileged is "true", want "false"' \
  's#"/run/drs":"mode=0700",##|tmpfs /run/drs is "not mounted", want "mode=0700"' \
  's#"/run/drs":"mode=0700"#"/run/drs":"mode=0755"#|tmpfs /run/drs is "mode=0755", want "mode=0700"'; do
  hostcfg "${mut%%|*}" >"$W/host-bad"
  f 1 "${mut#*|}" "a container whose ${mut#*|}" "$W/host-bad"
done
# The forms docker and compose both accept read alike.
compose "$(printf '%s' "$good" | sed 's/"no-new-privileges:true"/"no-new-privileges=true"/; s#/run/drs:mode=0700#/run/drs:mode=0700,noexec#')" >"$W/compose-forms"
hostcfg 's#"/run/drs":"mode=0700"#"/run/drs":"noexec,mode=0700"#' >"$W/host-forms"
f 0 "compose.yaml's 6 isolation settings" "no-new-privileges=true and tmpfs options in another order" "$W/host-forms" "$W/compose-forms"
# <sed script>|<fragment>: one change to compose's service, and the FAIL it gives.
for mut in 's/"read_only":true,/"read_only":true,"privileged":true,/|privileged is "false", want "true"' \
  's/"ipc":"none"/"ipc":"none","network_mode":"host"/|sets network_mode, which this check has no rule for' \
  's/"ipc":"none"/"ipc":"none","user":"1000"/|sets user, which this check has no rule for' \
  's/"ipc":"none"/"ipc":"none","pids_limit":100/|sets pids_limit, which this check has no rule for' \
  's/"networks":{"default":null}/"networks":{"default":null,"proxy":null}/|joins the networks default, proxy, want' \
  's/"command":null/"command":["sh"]/|sets command, so it would not run the image'"'"'s own' \
  's/"networks":{"default":null}/"networks":{"default":{"aliases":["renovate-alias"]}}/|joins its default network with {"aliases":["renovate-alias"]}, want no attachment setting'; do
  compose "$(printf '%s' "$good" | sed "${mut%%|*}")" >"$W/compose-bad"
  f 1 "${mut#*|}" "a compose service whose ${mut#*|}" "$W/host" "$W/compose-bad"
done
# <networks json>|<fragment>: compose's default network defined otherwise, and the FAIL it gives.
for mut in '{"default":{"name":"ctx_default","ipam":{},"external":true}}|compose defines its default network as {"name":"ctx_default","ipam":{},"external":true}, want' \
  '{"default":{"name":"ctx_default"}}|compose defines its default network as {"name":"ctx_default"}, want' \
  '{"default":{"name":"proxy","ipam":{}}}|compose defines its default network as {"name":"proxy","ipam":{}}, want the project'"'"'s own, ctx_default' \
  '{"default":{"name":"ctx_default","ipam":{},"driver":"macvlan"}}|"driver":"macvlan"}, want the project'"'"'s own, ctx_default, with no other setting' \
  '{"default":{"name":"ctx_default","ipam":{"config":[{"subnet":"192.0.2.0/24"}]}}}|"subnet":"192.0.2.0/24"}]}}, want' \
  '{}|compose defines its default network as null'; do
  compose "$good" "${mut%%|*}" >"$W/compose-bad"
  f 1 "${mut#*|}" "a compose project whose default network is ${mut%%|*}" "$W/host" "$W/compose-bad"
done
printf '{"services":{"a":{},"b":{}}}\n' >"$W/compose-two"
f 1 "want one service in the compose config, got 2" "a compose config of two services" "$W/host" "$W/compose-two"
compose "$iso,\"tmpfs\":[\"/run/drs:mode=0700\"]" >"$W/compose-nori"
nf=2 f 1 "compose's service sets no read_only, cap_drop or ipc, so this check would compare nothing" "a compose service with no read_only (so read_only differs too)" "$W/host" "$W/compose-nori"
compose "\"read_only\":true,$iso" >"$W/compose-notmpfs"
f 1 "compose's service mounts no tmpfs at /run/drs, drs's run folder" "a compose service with no tmpfs" "$W/host" "$W/compose-notmpfs"
# <sed script>|<fragment>: one change to compose's volumes, and the FAIL it gives.
for mut in 's#"target":"/run/secrets/app.pem","read_only":true#"target":"/run/secrets/app.pem","read_only":false#|want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got' \
  's#"target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":false}#"target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":true}#|want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got' \
  's#"target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":false}#"target":"/run/secrets/app.pem","read_only":true,"bind":{}#|want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got' \
  's#"target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":false}#"target":"/run/secrets/app.pem","read_only":true#|want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got' \
  's#"type":"bind","source":"/etc/k.pem"#"type":"volume","source":"/etc/k.pem"#|want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got [{"type":"volume","source":"/etc/k.pem"' \
  's#"source":"/etc/k.pem"#"source":"/srv/app.pem"#|want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got [{"type":"bind","source":"/srv/app.pem"' \
  's#"target":"/usr/src/app/config.js","read_only":true,"bind":{"create_host_path":false}#"target":"/usr/src/app/config.js","read_only":true,"bind":{"create_host_path":true}#|volume /usr/src/app/config.js sets bind.create_host_path true, so Docker would make a folder at a missing source' \
  's#"target":"/data","bind":{}#"target":"/data","bind":{"create_host_path":"yes"}#|volume /data sets bind.create_host_path "yes", so Docker would make a folder' \
  's#"target":"/usr/src/app/config.js","read_only":true,#"target":"/usr/src/app/config.js",#|mount at /usr/src/app/config.js is read-only, want writable' \
  's#"target":"/data",#"target":"/data","read_only":true,#|mount at /data is writable, want read-only' \
  's#"target":"/data","bind":{}#"target":"/data","consistency":"cached","bind":{}#|volume /data sets consistency, which this check has no rule for' \
  's#"target":"/data","bind":{}#"target":"/data","bind":{"propagation":"shared"}#|volume /data sets bind.propagation, which this check has no rule for' \
  's#"type":"bind","source":"/srv/data"#"type":"tmpfs","source":"/srv/data"#|is not a bind or volume with an absolute target'; do
  compose "$(printf '%s' "$good" | sed "${mut%%|*}")" >"$W/compose-bad"
  m 1 "${mut#*|}" "a compose volume set whose ${mut#*|}" "$W/host" "$W/compose-bad"
done
compose "$(printf '%s' "$good" | sed 's#"source":"/srv/data","target":"/data"#"source":"/srv/data","target":"/cache"#')" >"$W/compose-bad"
nf=3 m 1 "the container mounts nothing at /cache, which compose mounts" "a compose volume at /cache in place of /data (so compose keeps no state and the container's /data is no mount of compose's)" "$W/host" "$W/compose-bad"
compose "$(printf '%s' "$good" | sed 's#{"type":"bind","source":"/srv/data","target":"/data","bind":{}},##; s#"tmpfs":\["/run/drs:mode=0700"\]#"tmpfs":["/run/drs:mode=0700","/data:rw,exec,mode=0711"]#')" >"$W/compose-bad"
m 1 "compose's service mounts no volume at /data, where drs keeps its state" "a compose service that moves /data into a tmpfs" "$W/host" "$W/compose-bad"
# Every mount of the container is compose's or the test's own.
compose "$(printf '%s' "$good" | sed 's#{"type":"bind","source":"/srv/data","target":"/data","bind":{}},##')" >"$W/compose-bad"
nf=2 m 1 "the container mounts /data, which is no mount of compose's and none the test names as its own" "a compose service that no longer mounts /data (so it keeps no state)" "$W/host" "$W/compose-bad"
compose "$(printf '%s' "$good" | sed 's#"tmpfs":\["/run/drs:mode=0700"\]#"tmpfs":[]#')" >"$W/compose-bad"
m 1 "the container mounts /run/drs, which is no mount of compose's" "a compose service that no longer mounts its /run/drs tmpfs" "$W/host" "$W/compose-bad"
hostcfg 's#"Mounts":\[#&{"Type":"bind","Destination":"/var/run/docker.sock","RW":true},#' >"$W/host-sock"
m 1 "the container mounts /var/run/docker.sock, which is no mount of compose's" "a container with a mount of no one's" "$W/host-sock"
t 1 "the container mounts /smoke-tests, which is no mount of compose's" "mounts: the test's own mount not named" "$W/host" mounts "$W/compose.json" /run/secrets/app.pem /etc/k.pem
t 1 "mounts takes at least 3 arguments, got 2" "mounts: no key source" "$W/host" mounts "$W/compose.json" /run/secrets/app.pem
m 1 "want the key file as an absolute path of plain names in a folder below the root, got /app.pem" "a key file at the root" "$W/host" "$W/compose.json" /app.pem
# The key's stand-in holds for the file the smoke seeds alone, which compose's setting names.
compose "$(printf '%s' "$good" | sed 's#"GITHUB_APP_PRIVATE_KEY_FILE":"/run/secrets/app.pem"#"GITHUB_APP_PRIVATE_KEY_FILE":"/run/secrets/key.pem"#')" >"$W/compose-bad"
m 1 "compose's GITHUB_APP_PRIVATE_KEY_FILE is /run/secrets/key.pem, want /run/secrets/app.pem" "a compose key setting naming another file than its bind" "$W/host" "$W/compose-bad"
compose "$(printf '%s' "$good" | sed 's#"type":"bind","source":"/etc/k.pem"#"type":"volume","source":"k"#')" >"$W/compose-bad"
m 1 'want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got [{"type":"volume","source":"k"' "a named volume at the key file" "$W/host" "$W/compose-bad"
compose "$(printf '%s' "$good" | sed 's#"volumes":\[#&{"type":"bind","source":"/etc/k.pem","target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":false}},#')" >"$W/compose-bad"
m 1 'want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got [{"type":"bind","source":"/etc/k.pem","target":"/run/secrets/app.pem","read_only":true,"bind":{"create_host_path":false}},{' "two compose binds at the key file" "$W/host" "$W/compose-bad"
compose "$(printf '%s' "$good" | sed 's#"target":"/run/secrets/app.pem"#"target":"/run/secrets/key.pem"#')" >"$W/compose-bad"
nf=2 m 1 'want compose to mount /run/secrets/app.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got []' "a compose key bind at another file (so nothing is mounted there either)" "$W/host" "$W/compose-bad"
compose "$(printf '%s' "$good" | sed 's#"volumes":\[#&{"type":"bind","source":"/etc/k2.pem","target":"/run/secrets/k2.pem","read_only":true},#')" >"$W/compose-bad"
m 1 "the container mounts nothing at /run/secrets/k2.pem, which compose mounts" "a second compose bind into the key's tmpfs" "$W/host" "$W/compose-bad"
nf=3 m 1 "want compose to mount /run/secrets/other.pem once, as a read-only bind of /etc/k.pem with bind.create_host_path false, got []" "a stand-in key file compose does not bind (so its own key is mounted nowhere and its setting names another)" "$W/host" "$W/compose.json" /run/secrets/other.pem
hostcfg 's#,"/run/secrets":"mode=0755"##' >"$W/host-nosecrets"
m 1 "the container mounts nothing at /run/secrets/app.pem, which compose mounts" "a container with no tmpfs to hold the key's stand-in" "$W/host-nosecrets"
hostcfg 's#"Destination":"/usr/src/app/config.js","RW":false#"Destination":"/usr/src/app/config.js","RW":true#' >"$W/host-rw"
m 1 "the container's mount at /usr/src/app/config.js is writable, want read-only" "a container that mounts config.js writable" "$W/host-rw"
hostcfg 's#"/data":"rw,exec,mode=0711",##' >"$W/host-nodata"
m 1 "the container mounts nothing at /data, which compose mounts" "a container with no /data" "$W/host-nodata"
compose "\"read_only\":true,$iso,\"tmpfs\":[\"/run/drs:mode=0700\"]" >"$W/compose-novol"
nf=5 m 1 "compose's service mounts no volume at /data, where drs keeps its state" "a compose service with no volume or key setting (so it names and binds no key, and the container's /data and config.js are no mounts of compose's)" "$W/host" "$W/compose-novol"
printf 'smoke-check-cases: passed %s, failed %s\n' "$pass" "$bad"
[ "$bad" = 0 ]
