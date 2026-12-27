// Stand-in registries for tests/image-smoke.conf, on the container's loopback: a Go
// module proxy under /go/ serving smoke.test/dep, an npm registry under /npm/ serving
// smoke-dep, each at 1.0.0 and 1.1.0, and a TCP listener on the port config.js names
// as redisUrl that only answers each connection with its number and closes it. Each
// HTTP request is one JSON line of registry.log.
// Usage: node registry-stub.mjs <http-port> <redis-port> <state-dir>
import { createHash } from 'node:crypto';
import { appendFileSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { createServer as createTcpServer } from 'node:net';
import { join } from 'node:path';
import { gzipSync } from 'node:zlib';

const [httpPort, redisPort, stateDir] = process.argv.slice(2);
if (!httpPort || !redisPort || !stateDir) {
  console.error('usage: registry-stub.mjs <http-port> <redis-port> <state-dir>');
  process.exit(2);
}
const origin = `http://127.0.0.1:${httpPort}`;
const versions = ['1.0.0', '1.1.0'];
const published = { '1.0.0': '2026-01-01T00:00:00Z', '1.1.0': '2026-01-02T00:00:00Z' };

const crcTable = Array.from({ length: 256 }, (_, n) => {
  let c = n;
  for (let k = 0; k < 8; k++) {
    c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  }
  return c >>> 0;
});
function crc32(buf) {
  let c = 0xffffffff;
  for (const b of buf) {
    c = crcTable[(c ^ b) & 0xff] ^ (c >>> 8);
  }
  return (c ^ 0xffffffff) >>> 0;
}

// A zip of stored entries, which is all the go command needs of a module zip.
function zip(files) {
  const local = [];
  const central = [];
  let offset = 0;
  for (const [name, text] of files) {
    const data = Buffer.from(text);
    const fname = Buffer.from(name);
    const head = Buffer.alloc(30);
    head.writeUInt32LE(0x04034b50, 0);
    head.writeUInt16LE(20, 4);
    head.writeUInt32LE(crc32(data), 14);
    head.writeUInt32LE(data.length, 18);
    head.writeUInt32LE(data.length, 22);
    head.writeUInt16LE(fname.length, 26);
    const dir = Buffer.alloc(46);
    dir.writeUInt32LE(0x02014b50, 0);
    dir.writeUInt16LE(20, 4);
    dir.writeUInt16LE(20, 6);
    dir.writeUInt32LE(crc32(data), 16);
    dir.writeUInt32LE(data.length, 20);
    dir.writeUInt32LE(data.length, 24);
    dir.writeUInt16LE(fname.length, 28);
    dir.writeUInt32LE(offset, 42);
    local.push(head, fname, data);
    central.push(dir, fname);
    offset += head.length + fname.length + data.length;
  }
  const dirBytes = Buffer.concat(central);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(files.length, 8);
  end.writeUInt16LE(files.length, 10);
  end.writeUInt32LE(dirBytes.length, 12);
  end.writeUInt32LE(offset, 16);
  return Buffer.concat([...local, dirBytes, end]);
}

// A gzipped ustar archive of one file, the shape of an npm package tarball.
function tgz(name, text) {
  const data = Buffer.from(text);
  const head = Buffer.alloc(512);
  head.write(name, 0);
  head.write('0000644\0', 100);
  head.write('0000000\0', 108);
  head.write('0000000\0', 116);
  head.write(`${data.length.toString(8).padStart(11, '0')}\0`, 124);
  head.write('00000000000\0', 136);
  head.write('        ', 148);
  head.write('0', 156);
  head.write('ustar\x0000', 257);
  let sum = 0;
  for (const b of head) {
    sum += b;
  }
  head.write(`${sum.toString(8).padStart(6, '0')}\0 `, 148);
  const pad = Buffer.alloc((512 - (data.length % 512)) % 512);
  return gzipSync(Buffer.concat([head, data, pad, Buffer.alloc(1024)]));
}

// The go.sum hash of a module zip (golang.org/x/mod/sumdb/dirhash Hash1): the SHA-256,
// in base64, of one "<sha256 hex>  <name>" line per file, in file name order.
function h1(files) {
  const names = files.map(([name]) => name).sort();
  const text = new Map(files);
  const sums = names.map((n) => `${createHash('sha256').update(text.get(n)).digest('hex')}  ${n}\n`);
  return `h1:${createHash('sha256').update(sums.join('')).digest('base64')}`;
}

const mod = 'module smoke.test/dep\n\ngo 1.21\n';
const goFiles = new Map(
  versions.map((v) => [
    `v${v}`,
    [
      [`smoke.test/dep@v${v}/go.mod`, mod],
      [
        `smoke.test/dep@v${v}/dep.go`,
        `// Package dep is the smoke test's Go dependency.\npackage dep\n\n// Version is the module version.\nconst Version = "${v}"\n`,
      ],
    ],
  ]),
);
const goZip = new Map([...goFiles].map(([v, files]) => [v, zip(files)]));
const npmTgz = new Map(
  versions.map((v) => [
    v,
    tgz('package/package.json', `${JSON.stringify({ name: 'smoke-dep', version: v })}\n`),
  ]),
);
const packument = {
  name: 'smoke-dep',
  'dist-tags': { latest: versions.at(-1) },
  time: { ...published },
  versions: Object.fromEntries(
    versions.map((v) => {
      const body = npmTgz.get(v);
      return [
        v,
        {
          name: 'smoke-dep',
          version: v,
          dist: {
            tarball: `${origin}/npm/smoke-dep/-/smoke-dep-${v}.tgz`,
            integrity: `sha512-${createHash('sha512').update(body).digest('base64')}`,
            shasum: createHash('sha1').update(body).digest('hex'),
          },
        },
      ];
    }),
  ),
};

for (const v of versions) {
  writeFileSync(join(stateDir, `integrity-${v}`), `${packument.versions[v].dist.integrity}\n`);
  writeFileSync(join(stateDir, `h1-${v}`), `${h1(goFiles.get(`v${v}`))}\n`);
}

const routes = new Map([
  ['/go/smoke.test/dep/@v/list', ['text/plain', versions.map((v) => `v${v}\n`).join('')]],
  [
    '/go/smoke.test/dep/@latest',
    [
      'application/json',
      JSON.stringify({ Version: `v${versions.at(-1)}`, Time: published[versions.at(-1)] }),
    ],
  ],
  ['/npm/smoke-dep', ['application/json', JSON.stringify(packument)]],
]);
for (const v of versions) {
  routes.set(`/go/smoke.test/dep/@v/v${v}.info`, [
    'application/json',
    JSON.stringify({ Version: `v${v}`, Time: published[v] }),
  ]);
  routes.set(`/go/smoke.test/dep/@v/v${v}.mod`, ['text/plain', mod]);
  routes.set(`/go/smoke.test/dep/@v/v${v}.zip`, ['application/zip', goZip.get(`v${v}`)]);
  routes.set(`/npm/smoke-dep/-/smoke-dep-${v}.tgz`, ['application/octet-stream', npmTgz.get(v)]);
}

const logPath = join(stateDir, 'registry.log');
const server = createServer((req, res) => {
  const { pathname } = new URL(req.url, origin);
  const found = req.method === 'GET' ? routes.get(pathname) : undefined;
  appendFileSync(
    logPath,
    `${JSON.stringify({ route: `${req.method} ${pathname}`, status: found ? 200 : 404 })}\n`,
  );
  if (!found) {
    res.writeHead(404, { 'Content-Type': 'text/plain' }).end('not found\n');
    return;
  }
  res.writeHead(200, { 'Content-Type': found[0] }).end(found[1]);
});

let connections = 0;
const redis = createTcpServer((socket) => {
  connections += 1;
  socket.end(`${connections}\n`);
});

server.listen(Number(httpPort), '127.0.0.1', () => {
  redis.listen(Number(redisPort), '127.0.0.1', () => {
    writeFileSync(join(stateDir, 'ready'), origin);
  });
});
