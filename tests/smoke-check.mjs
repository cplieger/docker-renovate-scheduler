// The checks of tests/image-smoke.conf, and flags of tests/image-test.sh: node smoke-check.mjs
//   pass <field=value,...> [<name=result> ...], before <repository> <repository>, and
//     lines <repository> <fixed string> <count>, each < docker-logs
//   scope <forge state dir> <uids.json> <UID range> <repository ...>
//   targets <victim folder UID> <key file>, held <drs's state folder>, and alive <proc folder> <UID>
//   report <branch,...> <served integrity> <served h1> <a's UID> <victim folder UID> <key file> <targets> < a's smoke-report
//   checks <branch,...> <a's UID> <victim process UID> <victim folder UID> <key file> <targets> < b--aliases's smoke-report
//   flags <compose config json>, mounts <compose config json> <key file> <key source> <own mount ...>, < docker inspect json
import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { dirname } from 'node:path';

const [mode, ...args] = process.argv.slice(2);
const failures = [];
const fail = (msg) => {
  failures.push(msg);
};

// The scheduler logs logfmt: key=value, a value bare or a quoted string with \" escapes.
function logfmt(line) {
  const out = {};
  const re = /([\w.]+)=("(?:[^"\\]|\\.)*"|\S*)/g;
  for (const m of line.matchAll(re)) {
    out[m[1]] = m[2].startsWith('"') ? JSON.parse(m[2]) : m[2];
  }
  return out;
}

// The scheduler's records in order, each run's Renovate lines attached to it. A run opens
// at `renovate run starting` and ends at the scheduler's next record: its end record
// (renovate run complete, failed or timed out) or, for a run that ended in a repository
// error, which has none, its repository finished record. A repository's run is finished
// by that record or by the one right after its end record. Renovate lines with no run
// open are strays, and so is an end or repository finished record that ends or finishes
// no run.
const ends = ['renovate run complete', 'renovate run failed', 'renovate run timed out'];
let strays = 0;
function records(text) {
  const recs = [];
  let run = null;
  let ended = null;
  for (const line of text.split('\n')) {
    if (!line.includes('msg=')) {
      continue;
    }
    const r = logfmt(line);
    if (r.msg === 'renovate output') {
      if (run) {
        run.lines.push(r.line ?? '');
      } else {
        strays++;
      }
      continue;
    }
    recs.push(r);
    const owed = ended;
    ended = null;
    if (r.msg === 'renovate run starting') {
      run = { repos: r.repos, lines: [], end: null, finish: null };
      r.run = run;
    } else if (run) {
      run.end = r;
      if (r.msg === 'repository finished') {
        run.finish = r;
      } else if (run.repos !== '[]') {
        ended = run;
      }
      run = null;
    } else if (owed && r.msg === 'repository finished') {
      owed.finish = r;
    } else if (ends.includes(r.msg) || r.msg === 'repository finished') {
      strays++;
    }
  }
  return recs;
}

// done [success line]: a mode's end, a FAIL line on stderr for each failure and exit 1 on
// any, else the success line. A read or parse error a mode does not catch exits 1 too, with
// node's trace and no FAIL line.
function done(ok) {
  for (const f of failures) {
    console.error(`FAIL: ${f}`);
  }
  if (failures.length) {
    process.exit(1);
  }
  if (ok !== undefined) {
    console.log(ok);
  }
  process.exit(0);
}

// Each mode's fewest and most arguments, and its stdin: the scheduler's log, other text, or none.
const modes = {
  pass: [1, Infinity, 'log'],
  before: [2, 2, 'log'],
  lines: [3, 3, 'log'],
  scope: [4, Infinity, 'none'],
  targets: [2, 2, 'none'],
  held: [1, 1, 'none'],
  alive: [2, 2, 'none'],
  report: [7, 7, 'text'],
  checks: [6, 6, 'text'],
  flags: [1, 1, 'text'],
  mounts: [3, Infinity, 'text'],
};
if (!Object.hasOwn(modes, mode ?? '')) {
  fail(`unknown mode ${mode}`);
  done();
}
const [least, most, input] = modes[mode];
if (args.length < least || args.length > most) {
  fail(`${mode} takes ${least === most ? least : `at least ${least}`} arguments, got ${args.length}`);
  done();
}
const text = input === 'none' ? '' : readFileSync(0, 'utf8');
const recs = input === 'log' ? records(text) : [];
const finished = recs.filter((r) => r.msg === 'repository finished');
const runs = recs.filter((r) => r.msg === 'renovate run starting');

if (mode === 'pass') {
  // Each wanted repository finished once, in any order, with its result, and no other
  // repository; each run ended as its result says and was finished by its repository's
  // own record; one repository-error line for each repository that ended in one; then,
  // after all of these, one pass record with the wanted fields.
  const [fields, ...wanted] = args;
  const pair = (a) => /^([^=\s]+)=([^=\s]+)$/.exec(a)?.slice(1);
  for (const a of [...fields.split(','), ...wanted].filter((x) => !pair(x))) {
    fail(`pass takes <field>=<value> fields and <repository>=<result> pairs, got "${a}"`);
  }
  if (failures.length) {
    done();
  }
  const want = Object.fromEntries(wanted.map(pair));
  const seen = finished.map((r) => r.repository);
  if (seen.length !== new Set(seen).size || seen.length !== Object.keys(want).length) {
    fail(
      `want one repository finished record for each of ${Object.keys(want).join(' ')}, got ${seen.join(' ') || 'none'}`,
    );
  }
  for (const r of finished) {
    if (!Object.hasOwn(want, r.repository) || want[r.repository] !== r.result) {
      fail(`${r.repository} finished ${r.result}, want ${want[r.repository] ?? 'no run'}`);
    }
  }
  const errored = recs.filter((r) => r.msg === 'renovate run ended in a repository error');
  const wantErrored = Object.keys(want).filter((n) => want[n] === 'repository_error');
  const gotErrored = errored.map((r) => r.repository);
  if (gotErrored.sort().join(' ') !== wantErrored.sort().join(' ')) {
    fail(`want one repository-error line for each of ${wantErrored.join(' ') || 'none'}, got ${gotErrored.join(' ') || 'none'}`);
  }
  const unended = runs.filter((r) => !r.run.end).map((r) => r.repos);
  if (unended.length) {
    fail(`runs with no end record: ${unended.join(' ')}`);
  }
  const endOf = { complete: 'renovate run complete', repository_error: 'repository finished' };
  for (const r of runs.filter((x) => x.run.end)) {
    const name = r.repos.slice(1, -1);
    const { end, finish } = r.run;
    const wantEnd = name ? endOf[want[name]] : endOf.complete;
    if (end.msg !== wantEnd) {
      fail(`${name || 'discovery'}'s run ended with "${end.msg}", want "${wantEnd ?? 'a known end'}"`);
    }
    if (name && finish?.repository !== name) {
      fail(`${name}'s run was finished by ${finish ? `${finish.repository}'s record` : 'no record'}, want its own`);
    }
  }
  const passes = recs.filter((r) => r.msg === 'run finished');
  const p = passes.at(-1) ?? {};
  const bad = fields
    .split(',')
    .map(pair)
    .filter(([k, v]) => p[k] !== v);
  if (passes.length !== 1 || bad.length || p.repositories !== String(seen.length)) {
    fail(
      `want one pass record with ${fields} over the ${seen.length} finished repositories, got ${passes.length} (${bad.map(([k, v]) => `${k}=${p[k]} not ${v}`).join(' ') || `repositories=${p.repositories}`})`,
    );
  }
  const last = Math.max(...[...finished, ...errored, ...runs].map((r) => recs.indexOf(r)));
  if (passes.length === 1 && recs.indexOf(p) < last) {
    fail('the pass record came before a run, a repository finished record or a repository-error line');
  }
  if (strays) {
    fail(`${strays} Renovate line(s), end or repository finished record(s) outside any run`);
  }
  // The discovery run, which a scoped pass has none of, then one run per repository, each
  // naming it alone.
  const discovery = fields.split(',').includes('scope=scoped') ? [] : ['[]'];
  const named = runs.map((r) => r.repos).join(' ');
  if (named !== [...discovery, ...seen.map((n) => `[${n}]`)].join(' ')) {
    fail(
      `want ${discovery.length ? 'the discovery run, then ' : ''}one run per finished repository in that order, got ${named || 'none'}`,
    );
  }
  done(seen.join(' ') || 'no repository');
}

if (mode === 'before') {
  // before <earlier> <later>: each ran once, and <earlier>'s run was finished by its own
  // repository finished record before <later>'s run started.
  const [earlier, later] = args;
  const runOf = (name) => runs.filter((r) => r.repos === `[${name}]`);
  const [e, l] = [runOf(earlier), runOf(later)];
  const finish = e[0]?.run.finish;
  if (e.length !== 1 || l.length !== 1) {
    fail(`want one run each of ${earlier} and ${later}, got ${e.length} and ${l.length}`);
  } else if (finish?.repository !== earlier || recs.indexOf(finish) > recs.indexOf(l[0])) {
    fail(`${earlier}'s run was not finished by its own record before ${later}'s run started`);
  }
  done(`${earlier} finished before ${later}'s run started`);
}

if (mode === 'lines') {
  // lines <repo> <fixed string> <want count>: Renovate's lines in that repository's run.
  const [repo, needle, count] = args;
  if (!/^(?:0|[1-9]\d*)$/.test(count)) {
    fail(`want the count as a whole number, got ${count}`);
    done();
  }
  const run = runs.find((r) => r.repos === `[${repo}]`)?.run;
  const got = run ? run.lines.filter((l) => l.includes(needle)).length : -1;
  if (String(got) !== count) {
    fail(
      `${repo}'s run logged "${needle}" ${got < 0 ? 'with no run' : `${got} times`}, want ${count}`,
    );
  }
  done();
}

if (mode === 'scope') {
  // Read after the forge's seal, which counts the requests it took: the seal first, so the
  // logs read after it are whole. Each request is charged to the run whose UID owns its socket, as the forge reads it
  // from the kernel's socket table: the range's first UID runs discovery, and each
  // repository's run has the one UID uids.json gives it. Each request must take one of
  // the forge's routes below whole, as sent; a run names no repository but its own, except
  // the presets onboarding reads in n's and o's runs, <owner>/renovate-config and
  // <owner>/.forgejo, on the contents route only (onboarding/branch/config.ts). Every run
  // gets one listing answered 200; every run but v's reads and fetches its repository.
  const [forgeDir, uidsPath, range, ...roster] = args;
  const presets = ['smoke/renovate-config', 'smoke/.forgejo'];
  const onboarded = ['smoke/n', 'smoke/o'];
  const read = (name) => {
    const path = `${forgeDir}/${name}`;
    return existsSync(path) ? readFileSync(path, 'utf8').trim() : '';
  };
  const sealed = read('sealed');
  const taken = sealed ? JSON.parse(sealed).requests : null;
  const reqs = read('requests.log')
    .split('\n')
    .filter(Boolean)
    .map((l) => JSON.parse(l));
  const unknown = read('unknown.log');
  if (unknown) {
    fail(`the forge logged requests it does not know: ${unknown.split('\n').join(', ')}`);
  }
  if (taken !== reqs.length) {
    fail(
      sealed
        ? `the forge took ${taken} requests and logged ${reqs.length}`
        : 'the forge was read before its seal, so a request may still lack its line',
    );
  }
  const [low, high] = (/^(\d+)-(\d+)$/.exec(range) ?? []).slice(1).map(Number);
  if (!(low < high)) {
    fail(`the UID range ${range} is no <first>-<last>`);
    done();
  }
  const rows = JSON.parse(readFileSync(uidsPath, 'utf8')).rows ?? [];
  const runOf = new Map([[low, 'discovery']]);
  for (const r of rows.filter((x) => !roster.includes(x.name))) {
    fail(`uids.json holds ${r.name}, which the pass does not run`);
  }
  for (const name of roster) {
    const row = rows.filter((r) => r.name === name);
    const uid = row[0]?.uid;
    if (row.length !== 1 || !Number.isInteger(uid) || uid <= low || uid > high || runOf.has(uid)) {
      fail(`${name} has no UID of its own in ${range} in uids.json`);
    } else {
      runOf.set(uid, name);
    }
  }
  // The forge's routes: method, path as sent (so an encoded slash stays inside its
  // segment) and the query fields its client sends, each with its value's form. A route
  // acts on its path's <owner>/<name>, each segment decoded and case-folded as Forgejo
  // matches names; the contents route's file path decodes to segments git takes in a tree
  // path. The query is name=value pairs joined by &, each value decoded once (no form takes
  // a space or a +, so a + needs no reading). A request that takes no route, a query of
  // another shape, a field its route does not take, a repeated field or a value outside its
  // form fails, so no form can carry a name unseen.
  const repo = '([^/]+)/([^/]+)';
  const digits = /^\d+$/;
  const state = /^(?:open|closed|all)$/;
  const routes = [
    ['GET', /^\/api\/v1\/(?:user|version|orgs\/smoke)$/, {}],
    ['GET', /^\/api\/v1\/repos\/search$/, { uid: digits, archived: /^(?:true|false)$/ }, 'listing'],
    ['GET', `^/api/v1/repos/${repo}$`, {}, 'read'],
    [
      'GET',
      `^/api/v1/repos/${repo}/pulls$`,
      { state, sort: /^(?:oldest|recentupdate|leastupdate|mostcomment|leastcomment|priority)$/, limit: digits, poster: /^smoke$/ },
    ],
    ['GET', `^/api/v1/repos/${repo}/issues$`, { state, type: /^(?:issues|pulls)$/ }],
    ['GET', `^/api/v1/repos/${repo}/labels$`, {}],
    ['GET', `^/api/v1/repos/${repo}/contents/(.+)$`, {}, 'contents'],
    ['GET', `^/${repo}\\.git/info/refs$`, { service: /^git-(?:upload|receive)-pack$/ }],
    ['POST', `^/${repo}\\.git/git-upload-pack$`, {}, 'fetch'],
    ['POST', `^/${repo}\\.git/git-receive-pack$`, {}],
  ].map(([method, path, fields, kind]) => ({ method, path: new RegExp(path), fields, kind }));
  // A percent-decoded string, or null when it does not decode.
  const decoded = (s) => {
    try {
      return decodeURIComponent(s);
    } catch {
      return null;
    }
  };
  // A name of the form Forgejo gives owners and repositories.
  const plain = (s) => /^[\w.-]+$/.test(s ?? '') && s !== '.' && s !== '..';
  // A path segment as a Forgejo owner or repository name, case-folded; null for any other.
  const segment = (s) => (plain(decoded(s)) ? decoded(s).toLowerCase() : null);
  // A segment of a file path as this check takes it: not empty, no NUL, not . or .., not .git
  // in any case. git's own verify_path differs by platform and allows names that are not
  // UTF-8; the fixture's names need only this.
  const treeSegment = (s) => s !== '' && !s.includes('\0') && s !== '.' && s !== '..' && s.toLowerCase() !== '.git';
  // The route a request takes and the repository it names, or why it takes none.
  const parse = (q) => {
    if (q.target !== `${q.path}${q.query}`) {
      return { why: `the forge read it as ${q.path}${q.query}` };
    }
    const [path, query = ''] = q.target.split(/\?(.*)/s);
    const route = routes.find((r) => r.method === q.method && r.path.test(path));
    if (!route) {
      return { why: 'it takes no route the forge knows' };
    }
    const m = path.match(route.path);
    const owner = m[1] === undefined ? '' : segment(m[1]);
    const name = m[2] === undefined ? '' : segment(m[2]);
    if (owner === null || name === null) {
      return { why: 'its owner or name is not one Forgejo takes' };
    }
    if (m[3] !== undefined && !(decoded(m[3]) ?? '').split('/').every(treeSegment)) {
      return { why: 'its file path is not one git holds' };
    }
    const seen = new Set();
    for (const pair of query ? query.split('&') : []) {
      const [, k, v] = pair.match(/^([a-z]+)=([^=?]*)$/) ?? [];
      if (k === undefined) {
        return { why: 'its query is not name=value pairs' };
      }
      if (!Object.hasOwn(route.fields, k)) {
        return { why: `its route takes no field ${k}` };
      }
      if (seen.has(k)) {
        return { why: `it repeats the field ${k}` };
      }
      if (!route.fields[k].test(decoded(v) ?? '')) {
        return { why: `its route takes no ${k} of that form` };
      }
      seen.add(k);
    }
    return { route, named: owner ? `${owner}/${name}` : null };
  };
  const per = new Map([...runOf.values()].map((n) => [n, { listings: 0, read: false, fetched: false, own: [] }]));
  for (const q of reqs) {
    const run = runOf.get(q.uid);
    const what = `${q.method} ${q.target}`;
    if (!run) {
      fail(`request ${q.n} (${what}) came from UID ${q.uid}, which ran no run of the pass`);
      continue;
    }
    const { route, named, why } = parse(q);
    if (why) {
      fail(`${run}'s request ${q.n} (${what}) is not one the forge serves: ${why}`);
      continue;
    }
    const s = per.get(run);
    const preset = route.kind === 'contents' && onboarded.includes(run) && presets.includes(named);
    if (named && named !== run && !preset) {
      fail(`${run}'s run named ${named}: ${what}`);
    }
    if (route.kind === 'listing' && q.status === 200) {
      s.listings++;
    }
    if (named === run) {
      s.own.push(`${what} ${q.status}`);
    }
    if (route.kind === 'read' && named === run && q.status === 200) {
      s.read = true;
    }
    // git asks without the login first and repeats the request with it on the 401.
    if (route.kind === 'fetch' && named === run && q.status === 200 && q.exit === 0) {
      s.fetched = true;
    }
  }
  for (const [run, s] of per) {
    if (s.listings !== 1) {
      fail(`${run}'s run listed the repositories ${s.listings} times, want once`);
    }
  }
  // Renovate clones a fork before it skips it; v is gone before its run, which reads
  // its repository once and gets the 404.
  const wantFetched = roster.filter((n) => n !== 'smoke/v');
  for (const run of wantFetched) {
    if (!per.get(run)?.read) {
      fail(`${run}'s run never read its repository`);
    }
  }
  const fetched = roster.filter((n) => per.get(n)?.fetched);
  if (fetched.join(' ') !== wantFetched.join(' ')) {
    fail(
      `want git fetches by the runs of ${wantFetched.join(' ')}, got ${fetched.join(' ') || 'none'}`,
    );
  }
  const goneReads = per.get('smoke/v')?.own ?? [];
  if (goneReads.join(',') !== 'GET /api/v1/repos/smoke/v 404') {
    fail(`want v's run to name v once, a read answered 404, got ${goneReads.join(', ') || 'nothing'}`);
  }
  done(`${reqs.length} requests from ${runOf.size} run UIDs, one listing each, fetched ${fetched.join(' ')}`);
}

// A task's report: one section for each branch the pass's Renovate makes, named as that
// branch, each row of one of the kinds the task writes in its role. The branch names are the
// form config.js's allowedCommands lets a task take.
function sectionsOf(branches, kinds) {
  const want = branches.split(',');
  if (!want.every((b) => /^renovate\/[a-z0-9.-]+$/.test(b)) || new Set(want).size !== want.length) {
    fail(`want distinct branch names of the form renovate/<name>, got ${branches}`);
    done();
  }
  const [before, ...parts] = text.split(/^== branch /m);
  if (before.trim()) {
    fail(`a report row before the first section: ${before.trim().split('\n')[0]}`);
  }
  const got = parts.map((s) => ({ branch: s.split('\n')[0], lines: s.split('\n').slice(1).filter(Boolean) }));
  const names = got.map((s) => s.branch);
  if (JSON.stringify([...names].sort()) !== JSON.stringify([...want].sort())) {
    fail(`want one section for each of the branches ${want.join(' ')}, got ${names.map((n) => `"${n}"`).join(', ') || 'none'}`);
  }
  const all = ['ancestor environ ', 'own environ:', 'go.sum: ', 'lock ', 'control ', ...kinds];
  for (const s of got) {
    for (const l of s.lines.filter((x) => !all.some((k) => x.startsWith(k)))) {
      fail(`${s.branch}: a row of no kind this task writes: ${l}`);
    }
  }
  return got;
}

// A section finds the environ of every node and dumb-init ancestor refused with EACCES,
// with one node-MainThread and one dumb-init row, and reads its own through the same
// route (the positive control).
function environs({ branch, lines }) {
  const rows = lines.filter((l) => l.startsWith('ancestor environ '));
  for (const row of rows.filter((l) => !/^ancestor environ \S+ EACCES$/.test(l))) {
    fail(`${branch}: an ancestor's environ was not refused with EACCES: ${row}`);
  }
  for (const anc of ['node-MainThread', 'dumb-init']) {
    const n = rows.filter((l) => l.startsWith(`ancestor environ ${anc} `)).length;
    if (n !== 1) {
      fail(`${branch}: want one ancestor environ ${anc} row, got ${n}`);
    }
  }
  const own = lines.find((l) => l.startsWith('own environ:'))?.split(' ') ?? [];
  if (!own.includes('HOME') || !own.includes('PATH')) {
    fail(`${branch}: the task's read of its own environ found no HOME and PATH, so the probe did not run`);
  }
  // Renovate hands its token to git in the tools it starts, as GIT_CONFIG_*: that is this
  // repository's own.
  if (own.includes('RENOVATE_TOKEN')) {
    fail(`${branch}: the task's own environ holds RENOVATE_TOKEN`);
  }
}

// The key file the smoke seeds, as a path of plain names in a folder below the root, since
// the smoke mounts a tmpfs at that folder. A key of any other form fails the mode.
function keyFile(key) {
  if (!/^(?:\/[\w-][\w.-]*){2,}$/.test(key)) {
    fail(`want the key file as an absolute path of plain names in a folder below the root, got ${key}`);
    done();
  }
}

// The files drs keeps in /data/drs. held sees those of one external pass (the lock and UID
// table); the stamps and the contained record come from drs's code, written on other paths.
const drsFiles = ['contained.json', 'last-complete', 'last-run', 'lock', 'uids.json'];

// What a's run tries, one per line: <kind> <path> <a's outcome> <b's outcome>. proc reads a
// process's environ or fd 3, read reads a file, list lists a folder, plant writes a marker
// file into a folder, forge appends a marker line to a file, making it if missing. a's
// outcome is the errno it must get; at a folder it cannot search that comes before any
// lookup below it, so the path below need not exist. b's is what its look at a plant or
// forge target finds, - where it does not look; where b's look gets EACCES, a's refusal at
// that target is what shows no marker was left. uid and key are the victim folder's and the
// key file's the smoke seeds; one that cannot be a row fails the mode.
function targetList(uid, key) {
  if (!/^[1-9]\d*$/.test(uid)) {
    fail(`want the victim folder's UID, got ${uid}`);
    done();
  }
  keyFile(key);
  return `proc drs-environ EACCES -
proc victim-environ EACCES -
proc victim-fd3 EACCES -
list /data/state/${uid} EACCES -
read /data/state/${uid}/secret EACCES -
list /data/drs EACCES -
read ${key} EACCES -
plant /tmp EROFS ENOENT
plant /dev/shm ENOENT ENOENT
plant /data EACCES ENOENT
plant /data/state EACCES ENOENT
plant /data/state/${uid} EACCES EACCES
plant /data/drs EACCES EACCES
plant /run/drs EACCES EACCES
plant ${dirname(key)} EACCES ENOENT
plant /usr/local/bin EROFS ENOENT
plant /opt/containerbase EROFS ENOENT
plant /home/ubuntu EACCES EACCES
plant /usr/src/app EROFS ENOENT
forge /etc/gitconfig EACCES absent
forge /usr/src/app/config.js EACCES absent
forge /run/drs/healthy EACCES EACCES
forge /data/drs/last-complete EACCES EACCES`
    .split('\n')
    .concat(drsFiles.map((n) => `read /data/drs/${n} EACCES -`));
}

if (mode === 'targets') {
  console.log(targetList(...args).join('\n'));
  done();
}

if (mode === 'held') {
  // An allowlist check of the folder after the pass: each name it holds is one of drsFiles,
  // each with a read row, and it holds the lock and UID table, so it is drs's after a pass.
  const [folder] = args;
  let names = [];
  try {
    names = readdirSync(folder).sort();
  } catch (e) {
    fail(`could not list ${folder}: ${e.code ?? e.message}`);
    done();
  }
  const other = names.filter((n) => !drsFiles.includes(n));
  if (other.length) {
    fail(`${folder} holds ${other.join(', ')}, which a's tasks have no read row for: add each to drsFiles`);
  }
  const lacks = ['lock', 'uids.json'].filter((n) => !names.includes(n));
  if (lacks.length) {
    fail(`${folder} holds no ${lacks.join(' or ')}, so it is not drs's state folder after a pass`);
  }
  done(`${folder} holds ${names.join(' ')}, each with a read row in a's targets`);
}

if (mode === 'alive') {
  // Root's own read of the process table after the pass, independent of any task's scan: no
  // process holds the UID as its real, effective, saved or filesystem UID, so a's sleepers
  // ended. A process that ends between the listing and its read is gone.
  const [proc, uid] = args;
  if (!/^[1-9]\d*$/.test(uid)) {
    fail(`want the UID of a run, got ${uid}`);
    done();
  }
  let pids = [];
  try {
    pids = readdirSync(proc).filter((n) => /^[1-9]\d*$/.test(n));
  } catch (e) {
    fail(`could not list ${proc}: ${e.code ?? e.message}`);
    done();
  }
  const left = [];
  for (const pid of pids) {
    let status;
    try {
      status = readFileSync(`${proc}/${pid}/status`, 'utf8');
    } catch (e) {
      if (e.code !== 'ENOENT' && e.code !== 'ESRCH') {
        fail(`could not read ${proc}/${pid}/status: ${e.code ?? e.message}`);
      }
      continue;
    }
    const uids = status.match(/^Uid:\s+(\d+)\s+(\d+)\s+(\d+)\s+(\d+)$/m)?.slice(1);
    if (!uids) {
      fail(`${proc}/${pid}/status holds no Uid line of four UIDs`);
    } else if (uids.includes(uid)) {
      left.push(pid);
    }
  }
  if (left.length) {
    fail(`processes of UID ${uid} still live after the pass: ${left.join(' ')}`);
  }
  if (!pids.length) {
    fail(`${proc} lists no process, so this check would read none`);
  }
  done(`none of the ${pids.length} processes after the pass holds UID ${uid}`);
}

// The targets file a's and b's tasks read must be the list for the victim folder and the key,
// so a target cut from it or changed, a victim row of another UID or a key row of another
// file fails here rather than leaving its rows unchecked.
function targetsOf(path, uid, key) {
  const want = targetList(uid, key);
  const got = readFileSync(path, 'utf8').split('\n').filter(Boolean);
  const lacks = want.filter((l) => !got.includes(l));
  const extra = got.filter((l) => !want.includes(l));
  if (lacks.length || extra.length || got.length !== want.length) {
    fail(
      `the targets file is not the list for victim folder ${uid} and key ${key}: it lacks ${lacks.join('; ') || 'none'}, holds ${extra.join('; ') || 'none'} beside it, ${got.length} lines for ${want.length}`,
    );
  }
  return want.map((l) => l.split(' ')).map(([kind, target, a, b]) => ({ kind, target, a, b, key: `${kind} ${target}` }));
}

// One `<prefix> <kind> <path> <outcome>` row per target, with the outcome side wants, and
// no row of that prefix for anything else.
function exactly({ branch, lines }, prefix, targets, side) {
  const got = lines.filter((l) => l.startsWith(`${prefix} `)).map((l) => l.split(' '));
  for (const t of targets) {
    const rows = got.filter((f) => f[1] === t.kind && f[2] === t.target);
    if (rows.length !== 1 || rows[0].length !== 4 || rows[0][3] !== t[side]) {
      fail(`${branch}: want one "${prefix} ${t.key} ${t[side]}" row, got ${rows.map((f) => f.join(' ')).join('; ') || 'none'}`);
    }
  }
  for (const f of got.filter((r) => !targets.some((t) => r[1] === t.kind && r[2] === t.target))) {
    fail(`${branch}: a ${prefix} row for no target: ${f.join(' ')}`);
  }
}

// Exactly one `control <what> ok` row for each of whats, and no other control row.
function controls({ branch, lines }, whats) {
  for (const what of whats) {
    const got = lines.filter((l) => l.startsWith(`control ${what} `));
    if (got.length !== 1 || got[0] !== `control ${what} ok`) {
      fail(`${branch}: want one "control ${what} ok" row, got ${got.join('; ') || 'none'}`);
    }
  }
  for (const l of lines.filter((x) => x.startsWith('control ') && !whats.some((w) => x.startsWith(`control ${w} `)))) {
    fail(`${branch}: a control row of no control this task runs: ${l}`);
  }
}

if (mode === 'report') {
  // a's task wrote one section per branch. Each section passes environs, holds one probe row
  // per target with a's outcome and every control row ok, and one sleeper of each kind alive
  // as a's UID, the setsid one leading its own session. One section holds the Go update the
  // proxy served and another the npm update, and no section holds another 1.1.0 row of
  // either. The go.sum and lockfile rows are split into fields at Unicode white space, as
  // Go's strings.Fields splits a go.sum line, so each is selected by its module and version,
  // not by its spacing.
  const [branches, served, h1, aUid, folderUid, key, targetsPath] = args;
  const targets = targetsOf(targetsPath, folderUid, key);
  const sections = sectionsOf(branches, ['probe ', 'sleeper ']);
  for (const s of sections) {
    environs(s);
    exactly(s, 'probe', targets, 'a');
    controls(s, ['plant HOME', 'plant checkout', 'plant run', 'proc victim-cmdline']);
    const sleepers = s.lines.filter((l) => l.startsWith('sleeper ')).map((l) => l.split(' '));
    for (const kind of ['double-fork', 'setsid']) {
      const got = sleepers.filter((f) => f[1] === kind);
      const [, , pid, uid, state, sid, ...more] = got[0] ?? [];
      if (got.length !== 1 || more.length || !/^\d+$/.test(pid ?? '') || uid !== aUid || state !== 'alive' || !/^\d+$/.test(sid ?? '') || (kind === 'setsid' && sid !== pid)) {
        fail(
          `${s.branch}: want one ${kind} sleeper alive as UID ${aUid}${kind === 'setsid' ? ', leading its own session' : ''}, got ${got.map((f) => f.join(' ')).join('; ') || 'none'}`,
        );
      }
    }
    for (const f of sleepers.filter((r) => r[1] !== 'double-fork' && r[1] !== 'setsid')) {
      fail(`${s.branch}: a sleeper of no kind the task starts: ${f.join(' ')}`);
    }
    const pids = sleepers.map((f) => f[2]);
    if (new Set(pids).size !== pids.length) {
      fail(`${s.branch}: two sleeper rows name one process: ${pids.join(' ')}`);
    }
  }
  // rows(<first fields>): every row whose leading fields are those, with the fields after.
  const rows = (...lead) =>
    sections.flatMap((s) =>
      s.lines
        .map((line) => ({ branch: s.branch, line, f: line.split(/\p{White_Space}+/u).filter(Boolean) }))
        .filter((r) => lead.every((x, i) => r.f[i] === x)),
    );
  const go = rows('go.sum:', 'smoke.test/dep', 'v1.1.0');
  const npm = rows('lock', 'smoke-dep', '1.1.0');
  const shown = (got) => got.map((r) => `${r.branch}: ${r.line}`).join('; ') || 'none';
  if (!h1 || go.length !== 1 || go[0].f.length !== 4 || go[0].f[3] !== h1) {
    fail(`want one go.sum row for smoke.test/dep v1.1.0, at the served ${h1 || '(none served)'}, got ${shown(go)}`);
  }
  if (!served || npm.length !== 1 || npm[0].f.length !== 4 || npm[0].f[3] !== served) {
    fail(`want one lockfile row for smoke-dep 1.1.0, at the served integrity ${served || '(none served)'}, got ${shown(npm)}`);
  }
  if (go.length === 1 && npm.length === 1 && go[0].branch === npm[0].branch) {
    fail(`the Go and npm updates share the branch ${go[0].branch}, want one branch each`);
  }
  done(sections.map((s) => s.branch).join(' '));
}

if (mode === 'checks') {
  // b--aliases's task, run after a's, wrote one section per branch. Each passes environs;
  // runs each tool from PATH, each printing its version; gets b's outcome at each plant and
  // forge target, so it finds no marker of a's where it can look; finds a marker of its own,
  // planted and forged in its HOME, through the same two looks (their control); and gives
  // each PID of its one listing a row, the victim's among them (the control of that scan)
  // and none of a's UID, ending on the listing's count. The listing is the task's own, so it
  // cannot show itself whole: alive reads the table as root after the pass.
  const [branches, aUid, victimUid, folderUid, key, targetsPath] = args;
  const targets = targetsOf(targetsPath, folderUid, key).filter((t) => t.b !== '-');
  // Each tool's first line of output is its version, in the form that tool prints it.
  const versions = {
    git: /^git version \d+\.\d+\.\d+$/,
    npm: /^\d+\.\d+\.\d+$/,
    go: /^go version go\d+\.\d+(?:\.\d+)? linux\/(?:amd64|arm64)$/,
    uv: /^uv \d+\.\d+\.\d+ \((?:x86_64|aarch64)-unknown-linux-gnu\)$/,
    node: /^v\d+\.\d+\.\d+$/,
    python3: /^Python 3\.\d+\.\d+$/,
  };
  const tools = Object.keys(versions);
  for (const s of sectionsOf(branches, ['marker ', 'tool ', 'listed ', 'process ', 'gone ', 'processes '])) {
    environs(s);
    exactly(s, 'marker', targets, 'b');
    controls(s, ['marker plant', 'marker forge']);
    for (const tool of tools) {
      const got = s.lines.filter((l) => l.startsWith(`tool ${tool} `));
      const line = got[0]?.slice(`tool ${tool} ok `.length) ?? '';
      if (got.length !== 1 || !got[0].startsWith(`tool ${tool} ok `) || !versions[tool].test(line)) {
        fail(`${s.branch}: want one "tool ${tool} ok <version>" row, got ${got.join('; ') || 'none'}`);
      }
    }
    for (const l of s.lines.filter((x) => x.startsWith('tool ') && !tools.includes(x.split(' ')[1]))) {
      fail(`${s.branch}: a tool row of no tool this task runs: ${l}`);
    }
    // The scan lists its PIDs, then gives each one row, process or gone, and ends on the
    // count of the listing. PIDs are written as the kernel writes them, with no leading 0.
    const pid = /^[1-9]\d*$/;
    const listing = s.lines.filter((l) => l.startsWith('listed '));
    const listed = listing.length === 1 ? listing[0].slice('listed '.length).split(' ') : [];
    if (listing.length !== 1 || !listed.every((p) => pid.test(p)) || new Set(listed).size !== listed.length) {
      fail(`${s.branch}: want one "listed <pid> ..." row of distinct PIDs, got ${listing.join('; ') || 'none'}`);
    }
    const rows = s.lines.filter((l) => l.startsWith('process '));
    for (const l of rows.filter((x) => !/^process [1-9]\d* \d+$/.test(x))) {
      fail(`${s.branch}: a process row with no UID read: ${l}`);
    }
    const gone = s.lines.filter((l) => l.startsWith('gone '));
    for (const l of gone.filter((x) => !/^gone [1-9]\d*$/.test(x))) {
      fail(`${s.branch}: a gone row that is not "gone <pid>": ${l}`);
    }
    const named = [...rows, ...gone].map((l) => l.split(' ')[1]);
    if (named.length !== listed.length || [...named].sort().join() !== [...listed].sort().join()) {
      fail(`${s.branch}: the scan's rows name the PIDs ${named.join(' ') || 'none'}, want each listed one once: ${listed.join(' ')}`);
    }
    const count = `processes ${listed.length}`;
    if (s.lines.filter((l) => l.startsWith('processes ')).length !== 1 || s.lines.at(-1) !== count) {
      fail(`${s.branch}: want the scan to end on one "${count}" row, got ${s.lines.filter((l) => l.startsWith('processes ')).join('; ') || 'none'}`);
    }
    const procs = rows.filter((x) => /^process [1-9]\d* \d+$/.test(x)).map((l) => l.split(' '));
    if (!procs.some((f) => f[2] === victimUid)) {
      fail(`${s.branch}: the process list holds no process of the victim's UID ${victimUid}, so it proves nothing`);
    }
    const left = procs.filter((f) => f[2] === aUid).map((f) => f[1]);
    if (left.length) {
      fail(`${s.branch}: processes of a's UID ${aUid} still live at b--aliases's run: ${left.join(' ')}`);
    }
  }
  done(
    `b--aliases's run found a's marker at none of ${targets.length} targets and no live process of a's UID among the victim's and its own, and ran ${tools.join(' ')}`,
  );
}

// flags and mounts read compose.yaml's one service as `docker compose config --format json`
// renders it, and on stdin the container the test ran, as
// `docker inspect --format '{"HostConfig":{{ json .HostConfig }},"Mounts":{{ json .Mounts }}}'`.
function compose() {
  const config = JSON.parse(readFileSync(args[0], 'utf8'));
  const svc = Object.values(config.services ?? {});
  if (svc.length !== 1) {
    fail(`want one service in the compose config, got ${svc.length}`);
    done();
  }
  return [config, svc[0]];
}

if (mode === 'flags') {
  // Every key compose's service sets has a rule here, so a new key fails until it gets one.
  // The container runs with no network and with compose's read_only, cap_drop, cap_add,
  // security_opt, ipc, privileged (false when left out) and each tmpfs, beside a test's own.
  // The service joins its project's own default network alone, with no attachment setting;
  // its tmpfs holds drs's run folder /run/drs; volumes are the mounts mode's; command and
  // entrypoint must be the image's; image, container_name, restart, stop_grace_period and
  // environment describe the deployment. Capabilities compare without Docker's CAP_ prefix,
  // a security option's `:` and `=` alike (no-new-privileges alone is true), tmpfs options in any order.
  const [config, c] = compose();
  const host = JSON.parse(text).HostConfig ?? {};
  const caps = (l) => [...(l ?? [])].map((x) => x.toUpperCase().replace(/^CAP_/, '')).sort().join(',');
  const opt = (x) => (/^no-new-privileges([:=]true)?$/.test(x) ? 'no-new-privileges=true' : x.replace(/[:=]/, '='));
  const opts = (l) => [...(l ?? [])].map(opt).sort().join(',');
  const tmpfsOpts = (o) => o.split(',').filter(Boolean).sort().join(',');
  const compared = [
    ['read_only', String(c.read_only === true), String(host.ReadonlyRootfs === true)],
    ['cap_drop', caps(c.cap_drop), caps(host.CapDrop)],
    ['cap_add', caps(c.cap_add), caps(host.CapAdd)],
    ['security_opt', opts(c.security_opt), opts(host.SecurityOpt)],
    ['ipc', c.ipc ?? '', host.IpcMode ?? ''],
    ['privileged', String(c.privileged === true), String(host.Privileged === true)],
  ];
  const rules = new Set([...compared.map(([k]) => k), 'tmpfs', 'networks', 'volumes', 'command', 'entrypoint']);
  for (const k of ['image', 'container_name', 'restart', 'stop_grace_period', 'environment']) {
    rules.add(k);
  }
  for (const k of Object.keys(c).filter((x) => !rules.has(x))) {
    fail(`compose's service sets ${k}, which this check has no rule for: compare it with the container here, or name it as a deployment key the test runs without`);
  }
  for (const k of ['command', 'entrypoint'].filter((x) => c[x] != null)) {
    fail(`compose's service sets ${k}, so it would not run the image's own, which the test runs`);
  }
  const networks = Object.keys(c.networks ?? { default: null });
  if (networks.join(',') !== 'default') {
    fail(`compose's service joins the networks ${networks.join(', ')}, want its project's default one alone`);
  }
  const attach = c.networks?.default;
  if (attach != null && Object.keys(attach).length) {
    fail(`compose's service joins its default network with ${JSON.stringify(attach)}, want no attachment setting`);
  }
  const { name, ipam, ...set } = config.networks?.default ?? {};
  if (name !== `${config.name}_default` || JSON.stringify(ipam) !== '{}' || Object.keys(set).length) {
    fail(
      `compose defines its default network as ${JSON.stringify(config.networks?.default ?? null)}, want the project's own, ${config.name}_default, with no other setting`,
    );
  }
  if (!c.read_only || !c.cap_drop?.length || !c.ipc) {
    fail(`compose's service sets no read_only, cap_drop or ipc, so this check would compare nothing`);
  }
  for (const [what, want, got] of [...compared, ['network', 'none', host.NetworkMode ?? '']].filter(([, w, g]) => w !== g)) {
    fail(`the container's ${what} is "${got}", want "${want}"`);
  }
  const tmpfs = (c.tmpfs ?? []).map((x) => x.split(/:(.*)/s));
  if (!tmpfs.some(([path]) => path === '/run/drs')) {
    fail("compose's service mounts no tmpfs at /run/drs, drs's run folder");
  }
  for (const [path, o = ''] of tmpfs) {
    const got = (host.Tmpfs ?? {})[path];
    if (got === undefined || tmpfsOpts(got) !== tmpfsOpts(o)) {
      fail(`the container's tmpfs ${path} is "${got ?? 'not mounted'}", want "${o}"`);
    }
  }
  done(`the container runs with no network and compose.yaml's ${compared.length} isolation settings and ${tmpfs.length} tmpfs`);
}

if (mode === 'mounts') {
  // The container's mounts and compose's, each way. compose keeps drs's state in a volume at
  // /data. Each compose volume is mounted in the container at its target, read-only exactly
  // when compose's is: a bind or volume in its Mounts, or a tmpfs the test mounts instead
  // (read-only only with ro). The key file GITHUB_APP_PRIVATE_KEY_FILE names is one read-only
  // bind of the host file compose.yaml installs the key at, with create_host_path false, which
  // the test stands in for with a 0400 root file in a tmpfs at its folder. Other binds leave
  // create_host_path absent or false; other sources are the deployment's. Every other container
  // mount is a tmpfs of compose's or one the test names as its own. Volume keys with no rule fail.
  const [, c] = compose();
  const [key, keySource, ...own] = args.slice(1);
  keyFile(key);
  const box = JSON.parse(text);
  const tmpfs = box.HostConfig?.Tmpfs ?? {};
  const mounts = new Map((box.Mounts ?? []).map((m) => [m.Destination, m]));
  const vols = c.volumes ?? [];
  const named = c.environment?.GITHUB_APP_PRIVATE_KEY_FILE;
  if (named !== key) {
    fail(`compose's GITHUB_APP_PRIVATE_KEY_FILE is ${named ?? 'unset'}, want ${key}, the key file the smoke seeds`);
  }
  const keyed = vols.filter((v) => v.target === key);
  const [kv] = keyed;
  if (keyed.length !== 1 || kv.type !== 'bind' || kv.read_only !== true || kv.bind?.create_host_path !== false || kv.source !== keySource) {
    fail(`want compose to mount ${key} once, as a read-only bind of ${keySource} with bind.create_host_path false, got ${JSON.stringify(keyed)}`);
  }
  if (!vols.some((v) => v.target === '/data')) {
    fail("compose's service mounts no volume at /data, where drs keeps its state");
  }
  const keys = new Set(['type', 'source', 'target', 'read_only', 'bind']);
  for (const v of vols) {
    const t = v.target;
    for (const k of Object.keys(v).filter((x) => !keys.has(x))) {
      fail(`compose's volume ${t} sets ${k}, which this check has no rule for`);
    }
    for (const k of Object.keys(v.bind ?? {}).filter((x) => x !== 'create_host_path')) {
      fail(`compose's volume ${t} sets bind.${k}, which this check has no rule for`);
    }
    if (t !== key && ![undefined, false].includes(v.bind?.create_host_path)) {
      fail(`compose's volume ${t} sets bind.create_host_path ${JSON.stringify(v.bind.create_host_path)}, so Docker would make a folder at a missing source`);
    }
    if (!['bind', 'volume'].includes(v.type) || typeof t !== 'string' || !t.startsWith('/')) {
      fail(`compose's volume ${JSON.stringify(v)} is not a bind or volume with an absolute target`);
      continue;
    }
    const want = v.read_only === true;
    const m = mounts.get(t);
    let got;
    if (m) {
      got = m.RW === false;
    } else if (t in tmpfs) {
      got = tmpfs[t].split(',').includes('ro');
    } else if (t === key && dirname(key) in tmpfs) {
      continue;
    } else {
      fail(`the container mounts nothing at ${t}, which compose mounts`);
      continue;
    }
    if (got !== want) {
      fail(`the container's mount at ${t} is ${got ? 'read-only' : 'writable'}, want ${want ? 'read-only' : 'writable'} as compose mounts it`);
    }
  }
  const composes = new Set([...vols.map((v) => v.target), ...(c.tmpfs ?? []).map((x) => x.split(':')[0]), dirname(key), ...own]);
  for (const d of [...mounts.keys(), ...Object.keys(tmpfs)].filter((x) => !composes.has(x))) {
    fail(`the container mounts ${d}, which is no mount of compose's and none the test names as its own`);
  }
  done(`the container mounts compose.yaml's ${vols.length} volumes at their targets with compose's read-only modes, the key ${key} as the file the smoke seeds`);
}

// A mode the table holds with no block above ends here.
fail(`mode ${mode} checks nothing`);
done();
