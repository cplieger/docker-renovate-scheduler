// A stand-in Forgejo for tests/image-smoke.conf: the API routes Renovate's forgejo
// platform reads for a pass over six repositories, and git smart HTTP through the
// image's own `git http-backend`. Every request must carry the token, as a real
// instance requires for a private repository, so a git client that drops the
// credentials on a follow-up request fails here the way it fails against a real forge.
// `listing` in the state folder holds `full`, `later` (v is gone already) or `empty`.
// SIGTERM seals the forge. The
// optional headers timeout, in ms, replaces Node's 60 s (tests/stub-cases.mjs uses it).
// Usage: node forge-stub.mjs <port> <token> <git-project-root> <state-dir> [<headers timeout>]
import { execFileSync, spawn } from 'node:child_process';
import { appendFileSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { join } from 'node:path';

const [port, token, projectRoot, stateDir, headersTimeout] = process.argv.slice(2);
if (!port || !token || !projectRoot || !stateDir) {
  console.error('usage: forge-stub.mjs <port> <token> <git-project-root> <state-dir>');
  process.exit(2);
}

const origin = `http://127.0.0.1:${port}`;
const owner = { id: 1, login: 'smoke', full_name: 'Smoke Bot', email: 'smoke@example.com' };
// a and b--aliases carry updates and their own task, f is a fork, n has nothing to
// update, o has no renovate.json, and v is listed once, then gone.
const names = ['a', 'b--aliases', 'f', 'n', 'o', 'v'];
const repos = new Map(
  names.map((name, i) => [
    `smoke/${name}`,
    {
      id: i + 1,
      name,
      full_name: `smoke/${name}`,
      owner,
      clone_url: `${origin}/smoke/${name}.git`,
      default_branch: 'main',
      permissions: { admin: false, push: true, pull: true },
      allow_merge_commits: true,
      default_merge_style: 'merge',
      has_issues: true,
      has_pull_requests: true,
      archived: false,
      mirror: false,
      empty: false,
      fork: name === 'f',
    },
  ]),
);
const gone = new Set();
const platform = new Map([
  ['/api/v1/user', owner],
  ['/api/v1/version', { version: '11.0.0+gitea-1.22.0' }],
]);
// The owner is a user, so the organization lookup is a known 404.
const absent = new Set(['/api/v1/orgs/smoke']);
// Lists a repository's run reads, answered empty: no pull request, issue or label exists.
const lists = new Set(['pulls', 'issues', 'labels']);

const logPath = join(stateDir, 'requests.log');
let seq = 0;
let taken = 0;
// The responses not yet closed. A response's close runs after its record or its
// unanswered line is written.
const pending = new Set();
// The git backends whose output pipes are still open: a backend's children can outlive it
// and hold them.
const backends = new Set();
let drained = false;
// Writes the seal once the server has closed, every response has closed and every backend's
// pipes have closed, under a temporary name first so a reader never sees it partly written.
function seal() {
  if (drained && pending.size === 0 && backends.size === 0) {
    writeFileSync(join(stateDir, 'sealed.tmp'), `${JSON.stringify({ requests: taken })}\n`);
    renameSync(join(stateDir, 'sealed.tmp'), join(stateDir, 'sealed'));
    process.exit(0);
  }
}
// One JSON line of requests.log per request: its route, the repository the stub serves
// it for (`listing` for a search), whether it carried the token, the status it was
// answered with, for git the backend's exit status, the UID that owns the client's
// socket, its method, its target as sent, and the path and query the stub read from
// that target (the URL parser's normal form).
function record(req, url, route, repo, authorized, status, exit = null) {
  seq += 1;
  const line = {
    n: seq,
    route,
    repo,
    authorized,
    status,
    exit,
    uid: req.socket.uid,
    method: req.method,
    target: req.url,
    path: url.pathname,
    query: url.search,
  };
  appendFileSync(logPath, `${JSON.stringify(line)}\n`);
}

const unknownLog = (line) => {
  appendFileSync(join(stateDir, 'unknown.log'), `${line}\n`);
};

// The UID that owns the client's socket, from the kernel's socket tables: the row whose
// local end is the client's port and whose remote end is ours, in tcp, or in tcp6 for a
// client on an IPv4-mapped IPv6 socket. null when no row matches.
function peerUid(sock) {
  const hex = (port) => port.toString(16).toUpperCase().padStart(4, '0');
  for (const [table, host] of [
    ['tcp', '0100007F'],
    ['tcp6', '0000000000000000FFFF00000100007F'],
  ]) {
    let rows;
    try {
      rows = readFileSync(`/proc/net/${table}`, 'utf8').split('\n').slice(1);
    } catch {
      continue;
    }
    for (const row of rows) {
      const f = row.trim().split(/\s+/);
      if (f[1] === `${host}:${hex(sock.remotePort)}` && f[2] === `${host}:${hex(sock.localPort)}`) {
        return Number(f[7]);
      }
    }
  }
  return null;
}

function listing() {
  try {
    return readFileSync(join(stateDir, 'listing'), 'utf8').trim();
  } catch {
    return 'full';
  }
}

// Forgejo takes a token as the API's `token`/`Bearer` scheme, or in either half of
// HTTP Basic, which is where git puts the credentials of a clone URL.
function authorized(header) {
  if (!header) {
    return false;
  }
  const [scheme, value = ''] = header.split(' ', 2);
  if (/^(token|bearer)$/i.test(scheme)) {
    return value === token;
  }
  if (/^basic$/i.test(scheme)) {
    const decoded = Buffer.from(value, 'base64').toString();
    const colon = decoded.indexOf(':');
    const user = colon < 0 ? decoded : decoded.slice(0, colon);
    const password = colon < 0 ? '' : decoded.slice(colon + 1);
    return user === token || password === token;
  }
  return false;
}

// done gets the status the request was answered with and the backend's exit status, once,
// unless the response closed first: then the backend is killed and the request keeps its
// unanswered line as its one outcome. The backend gets the repository by the fixture's name,
// so it serves what the log names.
function serveGit(req, res, url, repo, route, body, done) {
  const env = {
    ...process.env,
    GIT_PROJECT_ROOT: projectRoot,
    GIT_HTTP_EXPORT_ALL: '1',
    PATH_INFO: `/${repo}.git/${route}`,
    QUERY_STRING: url.search.slice(1),
    REQUEST_METHOD: req.method,
    CONTENT_TYPE: req.headers['content-type'] ?? '',
    CONTENT_LENGTH: String(body.length),
    // Set only after the token check, so receive-pack accepts the push.
    REMOTE_USER: owner.login,
    REMOTE_ADDR: '127.0.0.1',
  };
  if (req.headers['content-encoding']) {
    env.HTTP_CONTENT_ENCODING = req.headers['content-encoding'];
  }
  if (req.headers['git-protocol']) {
    env.HTTP_GIT_PROTOCOL = req.headers['git-protocol'];
  }
  // A GET has no body and http-backend never reads its stdin, so it gets none: a
  // write to a backend that already exited fails with EPIPE.
  const hasBody = body.length > 0;
  let answered = false;
  const fail = (err) => {
    process.stderr.write(`forge-stub: git http-backend: ${err.message}\n`);
    if (!answered) {
      answered = true;
      done(502, null);
      res.writeHead(502).end();
    }
  };
  let cgi;
  try {
    cgi = spawn('git', ['http-backend'], {
      env,
      stdio: [hasBody ? 'pipe' : 'ignore', 'pipe', 'pipe'],
    });
  } catch (err) {
    // Node throws for a start it cannot even attempt; no backend runs, so none is held.
    fail(err);
    return;
  }
  backends.add(cgi);
  // A start that failed emits 'error', then 'close'. When it failed for lack of descriptors
  // (EMFILE, ENFILE), the child has no pipes, so the listeners below are set only on those
  // that exist.
  cgi.on('error', fail);
  res.on('close', () => {
    if (!answered) {
      answered = true;
      cgi.kill('SIGKILL');
    }
  });
  const chunks = [];
  cgi.stdout?.on('data', (chunk) => chunks.push(chunk));
  cgi.stderr?.on('data', (chunk) => process.stderr.write(chunk));
  // The backend's CGI answer: its header lines, then its body.
  const reply = (out, code) => {
    const split = out.indexOf('\r\n\r\n');
    const end = split < 0 ? out.indexOf('\n\n') : split;
    if (end < 0) {
      done(502, code);
      res.writeHead(502).end();
      return;
    }
    let status = 200;
    const headers = {};
    for (const line of out.subarray(0, end).toString().split(/\r?\n/)) {
      const colon = line.indexOf(':');
      const name = line.slice(0, colon).trim();
      const value = line.slice(colon + 1).trim();
      if (name.toLowerCase() === 'status') {
        status = Number.parseInt(value, 10);
      } else if (name) {
        headers[name] = value;
      }
    }
    done(status, code);
    res.writeHead(status, headers);
    res.end(out.subarray(end + (split < 0 ? 2 : 4)));
  };
  // 'close' comes once the backend has exited and every pipe it had has closed.
  cgi.on('close', (code) => {
    backends.delete(cgi);
    if (!answered) {
      answered = true;
      reply(Buffer.concat(chunks), code);
    }
    seal();
  });
  if (hasBody && cgi.stdin) {
    // A backend that refuses a request exits without reading its body: the write
    // fails with EPIPE and the refusal is still on stdout.
    cgi.stdin.on('error', (err) => {
      if (err.code !== 'EPIPE') {
        process.stderr.write(`forge-stub: git http-backend stdin: ${err.message}\n`);
      }
    });
    cgi.stdin.end(body);
  }
}

// <owner>/<name> from two path segments, each decoded, as the fixture names it: Forgejo
// matches names case-insensitively. null when a segment does not decode.
function nameOf(owner, name) {
  let full;
  try {
    full = `${decodeURIComponent(owner)}/${decodeURIComponent(name)}`;
  } catch {
    return null;
  }
  return repos.has(full.toLowerCase()) ? full.toLowerCase() : full;
}

function answer(req, res, url, body) {
  const get = req.method === 'GET';
  const git = url.pathname.match(/^\/([^/]+)\/([^/]+)\.git\/(info\/refs|git-upload-pack|git-receive-pack)$/);
  const gitMethod = git && req.method === (git[3] === 'info/refs' ? 'GET' : 'POST');
  const route = gitMethod ? `git ${git[3]}` : `${req.method} ${url.pathname}`;
  const search = get && url.pathname === '/api/v1/repos/search';
  // The API's /repos/<owner>/<name> and what follows it in the path.
  const api = search ? null : url.pathname.match(/^\/api\/v1\/repos\/([^/]+)\/([^/]+)(\/.*)?$/);
  const repo = search ? 'listing' : git ? nameOf(git[1], git[2]) : api && nameOf(api[1], api[2]);
  const rest = api ? (api[3] ?? '') : null;
  // What the stub answers, decided before the login, so a route it does not know is
  // logged as unknown whether or not the request carried the token.
  let kind = null;
  if (gitMethod && repo) {
    kind = 'git';
  } else if (search) {
    kind = 'search';
  } else if (get && platform.has(url.pathname)) {
    kind = 'platform';
  } else if (get && absent.has(url.pathname)) {
    kind = 'absent';
  } else if (get && api && repo && rest === '') {
    kind = 'repo';
  } else if (get && api && repo && lists.has(rest.slice(1))) {
    kind = 'list';
  } else if (get && api && repo && rest.startsWith('/contents/') && rest.length > 10) {
    kind = 'contents';
  }
  // A Renovate release that starts to depend on a new route names it in the failure.
  if (!kind) {
    unknownLog(route);
  }
  const send = (status, json, headers = {}) => {
    record(req, url, route, repo, true, status);
    res.writeHead(status, { 'Content-Type': 'application/json', ...headers });
    res.end(JSON.stringify(json));
  };
  if (!authorized(req.headers.authorization)) {
    record(req, url, route, repo, false, 401);
    res.writeHead(401, { 'WWW-Authenticate': 'Basic realm="forge-stub"' }).end();
    return;
  }
  if (kind === 'search') {
    const which = listing();
    if (which === 'later') {
      gone.add('smoke/v');
    }
    const data = which === 'empty' ? [] : [...repos.values()].filter((r) => !gone.has(r.full_name));
    // v is in the first full listing only.
    gone.add('smoke/v');
    send(200, { ok: true, data }, { 'X-Total-Count': String(data.length) });
    return;
  }
  if (repo && (!repos.has(repo) || gone.has(repo))) {
    send(404, { message: 'not found' });
    return;
  }
  if (kind === 'git') {
    serveGit(req, res, url, repo, git[3], body, (status, exit) => record(req, url, route, repo, true, status, exit));
    return;
  }
  if (kind === 'platform') {
    send(200, platform.get(url.pathname));
    return;
  }
  if (kind === 'repo') {
    send(200, repos.get(repo));
    return;
  }
  if (kind === 'list') {
    send(200, [], { 'X-Total-Count': '0' });
    return;
  }
  // A file of the default branch, as Forgejo's contents API answers it.
  if (kind === 'contents') {
    let file;
    let content;
    try {
      file = decodeURIComponent(rest.slice(10));
      content = execFileSync(
        'git',
        ['--git-dir', join(projectRoot, `${repo}.git`), 'show', `HEAD:${file}`],
        { stdio: ['ignore', 'pipe', 'ignore'] },
      );
    } catch {
      send(404, { message: 'not found' });
      return;
    }
    send(200, {
      name: file.split('/').at(-1),
      path: file,
      type: 'file',
      encoding: 'base64',
      content: content.toString('base64'),
    });
    return;
  }
  send(404, { message: 'not found' });
}

// Each request a handler below takes is counted and gets one outcome line: its record in
// requests.log, or in unknown.log one of unanswered (closed before its answer), unreadable
// target (no URL), no Host, unsupported Expect. Node itself would answer the last two before
// any handler runs, so the server is told to pass a request with no Host on, and
// checkExpectation listens. unknown.log also takes diagnostic lines, which end no request: an
// unknown route beside its record, and the parser's refusal of a body cut short beside its
// unanswered line.
function take(req, res) {
  taken += 1;
  pending.add(res);
  res.on('close', () => {
    if (!res.writableEnded) {
      unknownLog(`unanswered ${req.method} ${req.url}`);
    }
    pending.delete(res);
    seal();
  });
}
function refuse(res, status, line) {
  unknownLog(line);
  res.writeHead(status).end();
}
const server = createServer(
  {
    requireHostHeader: false,
    ...(headersTimeout ? { headersTimeout: Number(headersTimeout), connectionsCheckingInterval: Number(headersTimeout) } : {}),
  },
  (req, res) => {
    take(req, res);
    if (req.headers.host === undefined) {
      refuse(res, 400, `no Host ${req.method} ${req.url}`);
      return;
    }
    let url;
    try {
      url = new URL(req.url, origin);
    } catch {
      refuse(res, 400, `unreadable target ${req.method} ${req.url}`);
      return;
    }
    const chunks = [];
    req.on('data', (chunk) => chunks.push(chunk));
    req.on('end', () => answer(req, res, url, Buffer.concat(chunks)));
  },
);
server.on('checkExpectation', (req, res) => {
  take(req, res);
  refuse(res, 417, `unsupported Expect ${req.method} ${req.url}`);
});
// The parser's refusal (HPE_*), of a head or of a body cut short, and a head that did not
// arrive within the headers timeout. A refused or late head reached no handler, so this is
// its one line; for a body cut short it is the diagnostic beside the request's unanswered
// line. A socket error, such as a reset, is the connection's: the stub cannot tell whether
// it cut a request's head.
server.on('clientError', (err, sock) => {
  if (err.code?.startsWith('HPE_') || err.code === 'ERR_HTTP_REQUEST_TIMEOUT') {
    unknownLog(`unreadable request (${err.code})`);
  }
  sock.destroy();
});
server.on('upgrade', (req, sock) => {
  unknownLog(`upgrade ${req.method} ${req.url}`);
  sock.destroy();
});
server.on('connect', (req, sock) => {
  unknownLog(`CONNECT ${req.url}`);
  sock.destroy();
});

// Each run of a pass runs as a UID of its own, so the UID that owns a client's socket
// names the run.
server.on('connection', (sock) => {
  sock.uid = peerUid(sock);
});

// SIGTERM drains the forge: it takes no new connection and waits for every open connection,
// every response and every backend's pipes to close, then writes `sealed` with the number of
// requests its handlers took and exits, so a reader of the logs after the seal knows each of
// those requests has its one line. The server's close callback can run before the last
// responses' close handlers.
process.on('SIGTERM', () => {
  server.close(() => {
    drained = true;
    seal();
  });
});

server.listen(Number(port), '127.0.0.1', () => {
  writeFileSync(join(stateDir, 'pid'), String(process.pid));
  writeFileSync(join(stateDir, 'ready'), origin);
});
