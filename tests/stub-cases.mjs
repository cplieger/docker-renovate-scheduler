// The cases of tests/forge-stub.mjs and tests/registry-stub.mjs, run by tests/image-smoke.conf
// in the image before the pass: each stub is driven with raw requests. The forge's answers and
// logs are checked as smoke-check.mjs reads them; the registry's answers and its log (which
// smoke_report prints) and the Redis listener's numbering (which smoke_verify's connects read)
// are checked as they are. Every wait is on the stub's own effect, a file or line it writes, the
// connection it closes or a process it ends, polled to a deadline that fails with the case's name.
// The tally is this file's own, never a stub's. Usage: node stub-cases.mjs <tests dir>
import { execFileSync, spawn } from 'node:child_process';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { connect } from 'node:net';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';

const tests = process.argv[2];
const forgePort = 28080 + (process.pid % 1000);
const httpPort = forgePort + 1000;
const redisPort = forgePort + 2000;
const heldPort = forgePort + 3000;
const timeoutPort = forgePort + 4000;
const token = 'stub-cases-token';
let pass = 0;
let bad = 0;
const check = (ok, what, got) => {
  if (ok) {
    pass++;
    console.log(`ok   ${what}`);
  } else {
    bad++;
    console.log(`BAD  ${what}: ${got}`);
  }
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// Polls cond (sync or async) every 20 ms until it holds; past the deadline it throws, naming
// what it waited for.
async function until(cond, what, ms = 10000) {
  for (const end = Date.now() + ms; !(await cond()); await sleep(20)) {
    if (Date.now() > end) {
      throw new Error(`no ${what} within ${ms} ms`);
    }
  }
}
// until, but true when cond held and false at the deadline, for a case whose checks then show
// what is there.
const waitFor = (cond, what, ms) => until(cond, what, ms).then(
  () => true,
  () => false,
);
const children = [];
// Each stub runs under this node itself: the image's `node` on PATH is a wrapper script,
// which would take the signals meant for the stub. Ready once its ready file exists; a stub
// that exits first fails the run.
async function start(script, args, state, env = process.env) {
  const child = spawn(process.execPath, [join(tests, script), ...args], { stdio: ['ignore', 'inherit', 'inherit'], env });
  children.push(child);
  child.exited = new Promise((r) => child.on('exit', (code, signal) => r(code ?? signal)));
  let gone = null;
  child.exited.then((how) => {
    gone = how;
  });
  await until(() => gone !== null || existsSync(join(state, 'ready')), `ready file from ${script} in ${state}`);
  if (gone !== null) {
    throw new Error(`${script} exited (${gone}) before it was ready`);
  }
  return child;
}
// open <port> <bytes> <what> [end]: a connection that sends bytes as they are, then with end
// the client's end of the stream. got holds what came back, and closed resolves with it once the
// connection has closed; it never rejects, so it needs no handler while other waits run.
function open(port, bytes, what, end = false) {
  const c = { got: '', what };
  const s = connect(port, '127.0.0.1', () => {
    s.write(bytes);
    if (end) {
      s.end();
    }
  });
  c.socket = s;
  s.on('data', (d) => {
    c.got += d;
  });
  s.on('error', () => {});
  c.closed = new Promise((resolve) => s.on('close', () => resolve(c.got)));
  return c;
}
// What c's connection got back once the stub closed it; past the deadline, counted from this
// call, it drops the connection and fails, naming c.
async function closedWithin(c, ms = 5000) {
  let timer;
  const late = new Promise((_, reject) => {
    timer = setTimeout(() => {
      c.socket.destroy();
      reject(new Error(`${c.what}: the stub did not close the connection within ${ms} ms (got ${JSON.stringify(c.got)})`));
    }, ms);
  });
  try {
    return await Promise.race([c.closed, late]);
  } finally {
    clearTimeout(timer);
  }
}
const raw = (port, bytes, what, end = false) => closedWithin(open(port, bytes, what, end));
const head = (target, auth) => `${target} HTTP/1.1\r\nHost: x\r\n${auth ? `Authorization: token ${token}\r\n` : ''}`;
const get = (target, what, auth = true) => raw(forgePort, `GET ${head(target, auth)}Connection: close\r\n\r\n`, what);
// A git POST with a flush packet as its body.
const post = (target, what, auth = true) =>
  raw(forgePort, `POST ${head(target, auth)}Content-Length: 4\r\nConnection: close\r\n\r\n0000`, what);
const status = (answer) => Number(answer.split(' ')[1] ?? 0);
// The body of an answer, its chunks joined when it came chunked (the stubs' bodies are ASCII,
// so a chunk's size is its length here).
function bodyOf(answer) {
  const at = answer.indexOf('\r\n\r\n');
  let rest = at < 0 ? '' : answer.slice(at + 4);
  if (!/^transfer-encoding: chunked$/im.test(answer.slice(0, at))) {
    return rest;
  }
  let out = '';
  for (let n; (n = Number.parseInt(rest, 16)) > 0; rest = rest.slice(rest.indexOf('\r\n') + 2 + n + 2)) {
    out += rest.slice(rest.indexOf('\r\n') + 2, rest.indexOf('\r\n') + 2 + n);
  }
  return out;
}
// True once a new connection to port is refused: the stub stopped taking connections. Any other
// outcome, a connect or no answer within 1 s included, is false.
const refused = (port) =>
  new Promise((resolve) => {
    const s = connect(port, '127.0.0.1');
    const timer = setTimeout(() => {
      s.destroy();
      resolve(false);
    }, 1000);
    s.on('connect', () => {
      clearTimeout(timer);
      s.destroy();
      resolve(false);
    });
    s.on('error', (err) => {
      clearTimeout(timer);
      resolve(err.code === 'ECONNREFUSED');
    });
  });
// Whether the process runs: it exists and is not a zombie (state Z in /proc/<pid>/stat).
function runs(pid) {
  try {
    const stat = readFileSync(`/proc/${pid}/stat`, 'utf8');
    return stat[stat.lastIndexOf(')') + 2] !== 'Z';
  } catch {
    return false;
  }
}

const lines = (state, name) => {
  const path = join(state, name);
  return existsSync(path) ? readFileSync(path, 'utf8').split('\n').filter(Boolean) : [];
};
// The fixture's folders, set at the start of the try below: f.dir and, inside it, f.forge,
// f.held and f.timeout (the three forges' states), f.registry, f.git, f.bin and f.hold.
const f = {};
// The lines the forge's unknown.log gained since the last call, so each case sees only its
// own: the stub writes a request's line before it answers or closes, except the lines of a
// request the client cut, which follow the client's close, so want waits for those, to a
// deadline past which the case's check shows the lines there are.
let unknownSeen = 0;
async function newUnknown(what, want = 0) {
  await waitFor(() => lines(f.forge, 'unknown.log').length >= unknownSeen + want, `${want} new unknown.log line(s) for ${what}`);
  const all = lines(f.forge, 'unknown.log');
  const got = all.slice(unknownSeen);
  unknownSeen = all.length;
  return got;
}
const isOnly = (got, ...want) => got.length === want.length && got.toSorted().join('\n') === want.toSorted().join('\n');
// A body cut short is both a parser error at its end and a request with no answer.
const cut = ['unreadable request (HPE_INVALID_EOF_STATE)', 'unanswered POST /api/v1/user'];
// Lines of unknown.log that end a request the stub took, in place of its record.
const ending = /^(?:unanswered|unreadable target|no Host|unsupported Expect) /;
// The held forge's direct git backend, once it started.
let backend = null;

try {
  f.dir = mkdtempSync(join(tmpdir(), 'stub-cases-'));
  for (const name of ['forge', 'held', 'timeout', 'registry', 'git', 'bin', 'hold']) {
    f[name] = join(f.dir, name);
    mkdirSync(f[name]);
  }
  // smoke/a has one commit holding a file whose name has a space, behind git's routes, so the
  // backend and the contents route answer what the stub hands them; smoke/b--aliases is empty.
  const seed = join(f.dir, 'seed');
  const gitc = (...a) => execFileSync('git', ['-c', 'user.name=x', '-c', 'user.email=x@example.com', ...a]);
  gitc('init', '-q', '-b', 'main', seed);
  writeFileSync(join(seed, 'a b.json'), '{}\n');
  gitc('-C', seed, 'add', 'a b.json');
  gitc('-C', seed, 'commit', '-q', '-m', 'seed');
  gitc('init', '-q', '--bare', '-b', 'main', join(f.git, 'smoke', 'a.git'));
  gitc('-C', seed, 'push', '-q', join(f.git, 'smoke', 'a.git'), 'main');
  gitc('init', '-q', '--bare', '-b', 'main', join(f.git, 'smoke', 'b--aliases.git'));
  // The held forge's git. For b--aliases it starts the pipe holder, a child that keeps the
  // backend's output open until the case writes its release file, as a backend's leftover child
  // would; the holder marks its end, and its expiry after about 60 s is a failure of its own.
  // The backend itself then runs on, ignoring TERM, until something kills it, after writing its
  // PID. Any other request runs git.
  writeFileSync(
    join(f.bin, 'git'),
    `#!/bin/sh
if [ "$1" = http-backend ]; then
  case "$PATH_INFO" in /smoke/b--aliases.git/*)
    (i=0; until [ -e "$STUB_HOLD/release" ]; do
      i=$((i + 1)); [ "$i" -lt 3000 ] || { : >"$STUB_HOLD/expired"; exit 1; }; sleep 0.02
    done; : >"$STUB_HOLD/released") &
    echo $$ >"$STUB_HOLD/backend.tmp" && mv "$STUB_HOLD/backend.tmp" "$STUB_HOLD/backend"
    trap '' TERM
    exec sleep 59 ;;
  esac
fi
PATH=$STUB_PATH
exec git "$@"
`,
  );
  chmodSync(join(f.bin, 'git'), 0o755);

  const forge = await start('forge-stub.mjs', [String(forgePort), token, f.git, f.forge], f.forge);
  await start('registry-stub.mjs', [String(httpPort), String(redisPort), f.registry], f.registry);
  // The headers timeout case has a forge of its own, so its 300 ms limit holds no other case.
  await start('forge-stub.mjs', [String(timeoutPort), token, f.git, f.timeout, '300'], f.timeout);

  let what = 'a known route with the token is served';
  check(status(await get('/api/v1/user', what)) === 200, what, 'not 200');
  what = 'an encoded owner is served as its repository';
  check(status(await get('/api/v1/repos/sm%6Fke/a', what)) === 200, what, 'not 200');
  what = 'a case variant is served as its repository, as Forgejo matches names';
  check(status(await get('/api/v1/repos/SMOKE/A', what)) === 200, what, 'not 200');
  what = 'dot segments are served as the URL parser reads them';
  check(status(await get('/api/v1/repos/smoke/b/../a', what)) === 200, what, 'not 200');
  what = "a case variant of a git route is handed to the backend by the repository's own name";
  check(status(await get('/Smoke/A.git/info/refs?service=git-upload-pack', what)) === 200, what, 'not 200');
  what = 'the listing file chooses what a search answers';
  const listed = {};
  for (const which of ['later', 'empty', 'full']) {
    writeFileSync(join(f.forge, 'listing'), `${which}\n`);
    const answer = bodyOf(await get('/api/v1/repos/search', `${what} (${which})`));
    listed[which] = JSON.parse(answer).data.map((r) => r.name).join(' ');
  }
  rmSync(join(f.forge, 'listing'));
  check(
    listed.later === 'a b--aliases f n o' && listed.empty === '' && listed.full === listed.later,
    what,
    JSON.stringify(listed),
  );
  what = 'a file whose name has an encoded space is served from the repository';
  let got = await get('/api/v1/repos/smoke/a/contents/a%20b.json', what);
  let file = null;
  try {
    file = Buffer.from(JSON.parse(bodyOf(got)).content, 'base64').toString();
  } catch {}
  check(status(got) === 200 && file === '{}\n', what, JSON.stringify(got));
  what = 'a known API route and the three git routes without the token are refused';
  const tokenless = [
    await get('/api/v1/repos/smoke/a', what, false),
    await get('/smoke/a.git/info/refs?service=git-upload-pack', what, false),
    await post('/smoke/a.git/git-upload-pack', what, false),
    await post('/smoke/a.git/git-receive-pack', what, false),
  ];
  check(tokenless.every((a) => status(a) === 401), what, tokenless.map((a) => a.split('\r\n')[0]).join(' | '));
  what = 'the served and refused requests leave unknown.log empty';
  got = await newUnknown(what);
  check(got.length === 0, what, got.join(' | '));
  what = 'an unknown route without the token is refused';
  check(status(await get('/api/v1/new-route', what, false)) === 401, what, 'not 401');
  what = 'it is the one new line of unknown.log';
  got = await newUnknown(what);
  check(isOnly(got, 'GET /api/v1/new-route'), what, got.join(' | '));
  for (const [target, line, label] of [
    ['/smoke/a.git/foo', 'GET /smoke/a.git/foo', 'a non-git path under a repository'],
    ['/smoke/a.git/git-upload-pack', 'GET /smoke/a.git/git-upload-pack', "git's upload-pack route asked with GET"],
    ['/x/smoke/a.git/info/refs?service=git-upload-pack', 'GET /x/smoke/a.git/info/refs', 'a git route under a deeper prefix'],
  ]) {
    check(status(await get(target, label)) === 404, `${label} is not served`, 'not 404');
    got = await newUnknown(label);
    check(isOnly(got, line), `${label}: unknown.log gains ${line}`, got.join(' | '));
  }
  what = 'an upgrade request is its one line in unknown.log';
  await raw(forgePort, `GET ${head('/api/v1/user', true)}Connection: Upgrade\r\nUpgrade: websocket\r\n\r\n`, what);
  got = await newUnknown(what);
  check(isOnly(got, 'upgrade GET /api/v1/user'), what, got.join(' | '));
  what = 'a CONNECT is its one line in unknown.log';
  await raw(forgePort, 'CONNECT 127.0.0.1:1 HTTP/1.1\r\nHost: 127.0.0.1:1\r\n\r\n', what);
  got = await newUnknown(what);
  check(isOnly(got, 'CONNECT 127.0.0.1:1'), what, got.join(' | '));
  what = 'a request the parser refuses is its one line in unknown.log';
  await raw(forgePort, 'garbage\r\n\r\n', what);
  got = await newUnknown(what);
  check(got.length === 1 && /^unreadable request \(HPE_\w+\)$/.test(got[0]), what, got.join(' | '));
  // The timeout forge writes the line before it closes the connection.
  what = 'a head that does not arrive within the headers timeout is its one line in unknown.log';
  await raw(timeoutPort, `GET ${head('/api/v1/repos/smoke/v', true)}`, what);
  got = lines(f.timeout, 'unknown.log');
  check(isOnly(got, 'unreadable request (ERR_HTTP_REQUEST_TIMEOUT)'), what, got.join(' | '));
  for (const [bytes, code, line, label] of [
    [`GET // HTTP/1.1\r\nHost: x\r\nAuthorization: token ${token}\r\n`, 400, 'unreadable target GET //', 'a target that is no URL'],
    [`GET /api/v1/user HTTP/1.1\r\nAuthorization: token ${token}\r\n`, 400, 'no Host GET /api/v1/user', 'a request with no Host'],
    [`GET ${head('/api/v1/user', true)}Expect: x-later\r\n`, 417, 'unsupported Expect GET /api/v1/user', 'an Expect other than 100-continue'],
  ]) {
    got = await raw(forgePort, `${bytes}Connection: close\r\n\r\n`, label);
    check(status(got) === code, `${label} is answered ${code}`, got.split('\r\n')[0]);
    got = await newUnknown(label);
    check(isOnly(got, line), `${label} is its one line in unknown.log`, got.join(' | '));
  }
  what = 'a request whose client ends inside its body is its two lines in unknown.log';
  await raw(forgePort, `POST ${head('/api/v1/user', true)}Content-Length: 100\r\n\r\npartial`, what, true);
  got = await newUnknown(what, 2);
  check(isOnly(got, ...cut), what, got.join(' | '));
  what = 'the Redis listener numbers each connection, so an extra one moves the count';
  const redis = [];
  for (let i = 0; i < 3; i++) {
    redis.push((await raw(redisPort, '', what)).trim());
  }
  check(redis.join(' ') === '1 2 3', what, redis.join(' '));
  what = 'the registry answers a module route and logs each request with its status';
  got = await raw(httpPort, 'GET /go/smoke.test/dep/@v/list HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n', what);
  const missing = await raw(httpPort, 'GET /go/other/@v/list HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n', what);
  const reg = lines(f.registry, 'registry.log').map((l) => JSON.parse(l));
  check(
    status(got) === 200 && bodyOf(got) === 'v1.0.0\nv1.1.0\n' && status(missing) === 404 &&
      JSON.stringify(reg) === JSON.stringify([{ route: 'GET /go/smoke.test/dep/@v/list', status: 200 }, { route: 'GET /go/other/@v/list', status: 404 }]),
    what,
    JSON.stringify(reg),
  );

  // The seal: a request the forge admitted (its 100 Continue) is held while SIGTERM drains the
  // forge, so sealed must not appear; its client then ends inside its body, and sealed appears
  // only after that request's lines, counting every request the forge took.
  what = 'a request held across SIGTERM';
  const held = open(forgePort, `POST ${head('/api/v1/user', true)}Content-Length: 100\r\nExpect: 100-continue\r\n\r\n`, what);
  await until(() => held.got.startsWith('HTTP/1.1 100 Continue'), `100 Continue for ${what}`);
  forge.kill('SIGTERM');
  await until(() => refused(forgePort), `refused connection after SIGTERM for ${what}`);
  check(!existsSync(join(f.forge, 'sealed')), 'no seal while an admitted request is still open', 'sealed appeared');
  held.socket.end('partial');
  await closedWithin(held);
  await until(() => existsSync(join(f.forge, 'sealed')), `sealed after ${what}`);
  check((await forge.exited) === 0, 'the forge exits 0 at its seal', 'another exit');
  const reqs = lines(f.forge, 'requests.log').map((l) => JSON.parse(l));
  const unknown = lines(f.forge, 'unknown.log');
  const sealed = JSON.parse(readFileSync(join(f.forge, 'sealed'), 'utf8'));
  check(isOnly(unknown.slice(unknownSeen), ...cut), 'the request held at the seal has its lines before sealed', unknown.slice(unknownSeen).join(' | '));
  const ended = unknown.filter((l) => ending.test(l)).length;
  check(
    sealed.requests === reqs.length + ended,
    'sealed counts every request the forge took: each recorded, or ended by one unknown.log line',
    JSON.stringify({ sealed, recorded: reqs.length, ended }),
  );

  const byTarget = (t) => reqs.find((r) => r.target === t);
  const uid = process.getuid();
  check(reqs.every((r) => r.uid === uid), `every request carries the UID that owns the client's socket (${uid})`, JSON.stringify(reqs.map((r) => r.uid)));
  check(byTarget('/api/v1/repos/sm%6Fke/a')?.repo === 'smoke/a', 'the encoded owner is logged as its repository', JSON.stringify(byTarget('/api/v1/repos/sm%6Fke/a')));
  check(byTarget('/api/v1/repos/SMOKE/A')?.repo === 'smoke/a', 'the case variant is logged as its repository', JSON.stringify(byTarget('/api/v1/repos/SMOKE/A')));
  const variant = byTarget('/Smoke/A.git/info/refs?service=git-upload-pack');
  check(variant?.repo === 'smoke/a' && variant.status === 200 && variant.exit === 0, 'the git case variant is logged as its repository, served by the backend', JSON.stringify(variant));
  const dots = byTarget('/api/v1/repos/smoke/b/../a');
  check(dots?.path === '/api/v1/repos/smoke/a', 'dot segments: the target as sent beside the path the stub read', JSON.stringify(dots));
  const refusedRecs = reqs.filter((r) => !r.authorized);
  check(
    JSON.stringify(refusedRecs.map((r) => [r.route, r.repo, r.status])) ===
      JSON.stringify([
        ['GET /api/v1/repos/smoke/a', 'smoke/a', 401],
        ['git info/refs', 'smoke/a', 401],
        ['git git-upload-pack', 'smoke/a', 401],
        ['git git-receive-pack', 'smoke/a', 401],
        ['GET /api/v1/new-route', null, 401],
      ]),
    'the requests without the token are logged unauthorized, each with its route and repository',
    JSON.stringify(refusedRecs),
  );
  const userPosts = reqs.filter((r) => r.method === 'POST' && r.target === '/api/v1/user');
  check(userPosts.length === 0, 'the unanswered requests have no record of an answer', JSON.stringify(userPosts));

  // A backend whose client leaves: the backend runs on, ignoring TERM, and a child of it holds
  // its output pipes. The response closes, so the request keeps its unanswered line as its one
  // outcome; the stub kills the backend, and the seal waits until the pipes close.
  const env = { ...process.env, PATH: `${f.bin}${delimiter}${process.env.PATH}`, STUB_PATH: process.env.PATH, STUB_HOLD: f.hold };
  const heldForge = await start('forge-stub.mjs', [String(heldPort), token, f.git, f.held], f.held, env);
  const target = '/smoke/b--aliases.git/info/refs?service=git-upload-pack';
  what = 'a client that leaves while its git backend runs';
  const leaver = open(heldPort, `GET ${head(target, true)}Connection: close\r\n\r\n`, what);
  await until(() => existsSync(join(f.hold, 'backend')), `the held backend's start for ${what}`);
  backend = Number(readFileSync(join(f.hold, 'backend'), 'utf8'));
  heldForge.kill('SIGTERM');
  await until(() => refused(heldPort), `refused connection after SIGTERM for ${what}`);
  leaver.socket.end();
  await closedWithin(leaver);
  // On the response's close the stub writes the unanswered line, decides on the seal, then
  // kills the backend, so the backend's end comes after that decision.
  await waitFor(() => !runs(backend) || existsSync(join(f.held, 'sealed')), `the held backend's end for ${what}`);
  check(isOnly(lines(f.held, 'unknown.log'), `unanswered GET ${target}`), `${what}: its one line is unanswered`, lines(f.held, 'unknown.log').join(' | '));
  check(!existsSync(join(f.held, 'sealed')), "no seal while a backend's pipes are open", 'sealed appeared');
  check(!runs(backend), `${what}: the stub kills its backend, which ignores TERM`, `pid ${backend} still runs`);
  writeFileSync(join(f.hold, 'release'), '');
  await until(() => existsSync(join(f.held, 'sealed')), `sealed after the release for ${what}`);
  check((await heldForge.exited) === 0, 'the held forge exits 0 at its seal', 'another exit');
  check(!existsSync(join(f.hold, 'expired')), 'the pipe holder held the pipes until its release', 'it expired first');
  const heldSeal = JSON.parse(readFileSync(join(f.held, 'sealed'), 'utf8'));
  check(
    lines(f.held, 'requests.log').length === 0 && heldSeal.requests === 1,
    `${what}: no record after its unanswered line, and sealed counts the one request`,
    JSON.stringify({ heldSeal, records: lines(f.held, 'requests.log') }),
  );
} catch (err) {
  bad++;
  console.log(`BAD  ${err.message}`);
}
// Cleanup, in order: the stubs, killed and waited for; the held backend, if this fixture's
// `sleep 59` still runs under its PID; the pipe holder, released and waited for; then the
// folders. A step that fails is a BAD line of its own, so the tally still comes last.
async function step(name, run) {
  try {
    await run();
  } catch (err) {
    bad++;
    console.log(`BAD  cleanup, ${name}: ${err.message}`);
  }
}
await step('the stubs', async () => {
  for (const c of children) {
    c.kill('SIGKILL');
  }
  await until(() => children.every((c) => c.exitCode !== null || c.signalCode !== null), 'exit of every stub', 5000);
});
await step('the held backend', () => {
  let cmd = '';
  try {
    cmd = readFileSync(`/proc/${backend}/cmdline`, 'utf8');
  } catch {}
  if (backend && cmd === 'sleep\u000059\u0000') {
    process.kill(backend, 'SIGKILL');
  }
});
await step('the pipe holder', async () => {
  if (f.hold) {
    writeFileSync(join(f.hold, 'release'), '');
    if (existsSync(join(f.hold, 'backend'))) {
      await until(() => existsSync(join(f.hold, 'released')) || existsSync(join(f.hold, 'expired')), "the pipe holder's end", 5000);
    }
  }
});
await step('the folders', () => {
  if (f.dir) {
    rmSync(f.dir, { recursive: true, force: true, maxRetries: 5 });
  }
});
console.log(`stub-cases: passed ${pass}, failed ${bad}`);
process.exit(bad ? 1 : 0);
