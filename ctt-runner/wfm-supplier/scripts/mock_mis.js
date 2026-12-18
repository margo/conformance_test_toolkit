#!/usr/bin/env node
// CTT mock MIS — the MIS role's two read-only endpoints (rc.3 Trust Bundle and
// Discovery), so the CTT can see how a WFM behaves as a Trust Bundle and
// discovery client. The operator points the WFM's MIS endpoint at it (and its
// TLS trust at the mock's TLS CA) for the run.
//
//   GET /.well-known/margo                discovery document
//   GET /.well-known/spiffe/bundle.json   SPIFFE bundle: the real MIS trust
//                                         anchors (svid-ca.pem) plus the CTT
//                                         test CA (for crafted-SVID checks)
//
// Not part of the Margo specification (the CTT's own controls):
//   GET /ctt/journal?since=N              requests received (method, path, Accept,
//                                         If-None-Match, status, time)
//   PUT /ctt/mode  {"mode": "<name>"}     how the endpoints answer (see MODES)
//   GET /v2/...                           CTT registry (OCI Distribution, read-only;
//                                         see "CTT registry" below)
//   GET /ctt/registry                     the package reference and its layer digests
//   GET /ctt/aia/intermediate.der         the intermediate CA the runner names in
//                                         the AIA extension of a crafted SVID; a
//                                         WFM that fetches it is journalled (IDENT-021)
//
// Two more listeners, used only by their modes: plain HTTP on port+1 (http-uri)
// and HTTPS on port+2 with a certificate from a CA the WFM was not given
// (other-origin). Every response carries Connection: close, so each fetch is a
// new TLS handshake and a mode change (or a certificate swap) applies at once.
//
// Usage: node mock_mis.js --host <ip-or-dns> [--port 9444] [--cert-dir <dir>] [--refresh-hint 20]
// Files (created once) in <cert-dir>/mock-mis/: tls-ca.pem (give it to the WFM
// as its MIS TLS trust), tls-server-*.pem, test-ca-*.pem.
'use strict';
const fs = require('fs');
const path = require('path');
const http = require('http');
const https = require('https');
const crypto = require('crypto');
const zlib = require('zlib');
const { execFileSync } = require('child_process');

const arg = (name, fallback) => {
  const i = process.argv.indexOf(`--${name}`);
  return i > 0 && process.argv[i + 1] ? process.argv[i + 1] : fallback;
};
const HOST = arg('host', '');
const PORT = Number(arg('port', '9444'));
const CERT_DIR = path.resolve(arg('cert-dir', path.join(__dirname, '..', 'utils', 'certs')));
const REFRESH_HINT = Number(arg('refresh-hint', '20'));
const DIR = path.join(CERT_DIR, 'mock-mis');
if (!HOST) {
  console.error('usage: node mock_mis.js --host <ip-or-dns the WFM uses to reach this host> [--port 9444] [--cert-dir <dir>] [--refresh-hint 20]');
  process.exit(2);
}

// ── Certificates (openssl, created once) ─────────────────────────────────────
const isIp = /^[0-9.]+$|:/.test(HOST);
function openssl(...args) { execFileSync('openssl', args, { stdio: 'ignore' }); }
function ensureCa(name, cn, rsa = false) {
  const cert = path.join(DIR, `${name}-cert.pem`), key = path.join(DIR, `${name}-key.pem`);
  if (!fs.existsSync(cert)) {
    if (rsa) openssl('genrsa', '-out', key, '2048');
    else openssl('ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', key);
    openssl('req', '-new', '-x509', '-days', '3650', '-key', key, '-out', cert, '-subj', `/O=Margo CTT/CN=${cn}`,
      '-addext', 'basicConstraints=critical,CA:TRUE', '-addext', 'keyUsage=critical,keyCertSign,cRLSign');
  }
  return { cert, key };
}
function ensureServerCert(ca, name = 'tls-server', san = isIp ? `IP:${HOST}` : `DNS:${HOST}`) {
  const cert = path.join(DIR, `${name}-cert.pem`), key = path.join(DIR, `${name}-key.pem`);
  const current = fs.existsSync(cert) ? new crypto.X509Certificate(fs.readFileSync(cert)).subjectAltName || '' : '';
  if (!current.includes(san.replace(/^IP:/, 'IP Address:'))) {
    const csr = path.join(DIR, `${name}.csr`), ext = path.join(DIR, `${name}.ext`);
    openssl('ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', key);
    openssl('req', '-new', '-key', key, '-out', csr, '-subj', '/O=Margo CTT/CN=CTT mock MIS');
    fs.writeFileSync(ext, `subjectAltName=${san}\nextendedKeyUsage=serverAuth\nkeyUsage=critical,digitalSignature\n`);
    openssl('x509', '-req', '-in', csr, '-CA', ca.cert, '-CAkey', ca.key, '-CAcreateserial', '-days', '825', '-out', cert, '-extfile', ext);
    fs.unlinkSync(csr); fs.unlinkSync(ext);
  }
  return { cert, key };
}
fs.mkdirSync(DIR, { recursive: true });
const tlsCa = ensureCa('tls-ca', 'CTT mock MIS TLS CA');
const server = ensureServerCert(tlsCa);
const testCa = ensureCa('test-ca', 'CTT test CA (crafted SVIDs)');
// RSA test CA: the runner signs client SVIDs with RSASSA-PSS and PKCS#1 v1.5 (IDENT-011).
const testCaRsa = ensureCa('test-ca-rsa', 'CTT RSA test CA (crafted SVIDs)', true);
// Server certificates the WFM must refuse (IDENT-038/039/046/060).
const untrustedCa = ensureCa('untrusted-ca', 'CTT CA not given to the WFM');
const serverCerts = {
  normal: server,
  'untrusted-ca': ensureServerCert(untrustedCa, 'untrusted-ca-server'),
  'wrong-name': ensureServerCert(tlsCa, 'wrong-name-server', 'DNS:wrong-name.ctt.invalid'),
  'bundle-ca-cert': ensureServerCert(testCa, 'bundle-ca-server'),
};
const secureContext = (c) => ({ cert: fs.readFileSync(c.cert), key: fs.readFileSync(c.key) });

// ── Bundle ────────────────────────────────────────────────────────────────────
function pemCerts(file) {
  return (fs.readFileSync(file, 'utf8').match(/-----BEGIN CERTIFICATE-----[\s\S]+?-----END CERTIFICATE-----/g) || [])
    .map((pem) => new crypto.X509Certificate(pem));
}
function jwkOf(cert) {
  const jwk = cert.publicKey.export({ format: 'jwk' });
  return { ...jwk, use: 'x509-svid', x5c: [cert.raw.toString('base64')] };
}
const realAnchors = pemCerts(path.join(CERT_DIR, 'svid-ca.pem')).filter((c) => c.ca);
if (!realAnchors.length) { console.error(`no CA certificate in ${path.join(CERT_DIR, 'svid-ca.pem')} (run Setup MIAF Identity first)`); process.exit(2); }
const testAnchor = pemCerts(testCa.cert)[0];
const testAnchors = [testAnchor, pemCerts(testCaRsa.cert)[0]];
const ownSvid = pemCerts(path.join(CERT_DIR, 'svid-cert.pem'))[0];
const trustDomain = (/URI:spiffe:\/\/([^/,\s]+)/.exec(ownSvid.subjectAltName || '') || [])[1];
const origin = `https://${isIp && HOST.includes(':') ? `[${HOST}]` : HOST}:${PORT}`;

const hostPort = (port) => `${isIp && HOST.includes(':') ? `[${HOST}]` : HOST}:${port}`;
const BUNDLE_PATH = '/.well-known/spiffe/bundle.json';
let sequence = 1;
const MODES = {
  normal: 'real MIS anchors + CTT test CAs (EC and RSA)',
  'test-ca-only': 'bundle with only the CTT test CA (the real anchors are gone)',
  extras: 'real anchors + test CA, plus a jwt-svid key and unknown fields (bundle and discovery)',
  'no-anchors': 'bundle with only a jwt-svid key, no X.509 anchor',
  unusable: 'bundle whose only x509-svid key has an x5c that is not a certificate',
  'other-domain': 'discovery names another trust domain; bundle with only the test CA',
  'untrusted-ca': 'MIS TLS certificate from a CA the WFM was not given',
  'wrong-name': 'MIS TLS certificate from the right CA but for another DNS name',
  'bundle-ca-cert': 'MIS TLS certificate from the CTT test CA (in the Trust Bundle, not the MIS TLS trust)',
  'http-uri': 'discovery gives an http:// trustBundleUri (port+1)',
  'other-origin': 'discovery gives a trustBundleUri on another origin (port+2, CA not given to the WFM)',
  'discovery-404': 'discovery document not found; the bundle path still answers',
  'retry-after': 'bundle 503 with Retry-After: 45',
  down: 'discovery and bundle 503 (the MIS is unavailable)',
};
let mode = 'normal';
const jwtKey = { kty: 'EC', crv: 'P-256', use: 'jwt-svid', kid: 'ctt-jwt-key',
  ...(({ x, y }) => ({ x, y }))(crypto.generateKeyPairSync('ec', { namedCurve: 'P-256' }).publicKey.export({ format: 'jwk' })) };
function bundle() {
  const keys = {
    'test-ca-only': [testAnchor].map(jwkOf),
    'other-domain': [testAnchor].map(jwkOf),
    extras: [...[...realAnchors, testAnchor].map((c) => ({ ...jwkOf(c), 'x-ctt-unknown': true })), jwtKey],
    'no-anchors': [jwtKey],
    unusable: [{ ...jwkOf(testAnchor), x5c: [Buffer.from('not a certificate').toString('base64')] }],
  }[mode] || [...realAnchors, ...testAnchors].map(jwkOf);
  return { spiffe_sequence: sequence, spiffe_refresh_hint: REFRESH_HINT, keys, ...(mode === 'extras' ? { 'x-ctt-unknown': { a: 1 } } : {}) };
}
function discovery() {
  const uri = mode === 'http-uri' ? `http://${hostPort(PORT + 1)}${BUNDLE_PATH}`
    : mode === 'other-origin' ? `https://${hostPort(PORT + 2)}${BUNDLE_PATH}` : `${origin}${BUNDLE_PATH}`;
  return { trustDomain: mode === 'other-domain' ? 'ctt-other.example' : trustDomain, trustBundleUri: uri,
    ...(mode === 'extras' ? { 'x-ctt-unknown': 'ignore me' } : {}) };
}

// ── CTT registry ──────────────────────────────────────────────────────────────
// Read-only OCI registry with the CTT's Application Packages and the sample's
// Compose Archive, per the Application Registry page (tag = metadata.version).
//   ctt/margo-ctt-package:1.0      utils/fixtures/margo-ctt-package (REG-001..004)
//   ctt/margo-ctt-sample:1.0       utils/fixtures/margo-ctt-sample/margo.yaml with
//                                  {{CTT_REGISTRY}} = this host:port (sample app checks)
//   ctt/margo-ctt-eligibility:1.0  utils/fixtures/margo-ctt-eligibility/margo.yaml
//                                  (one deployment profile per eligibility rule)
//   ctt/margo-ctt-params:1.0       utils/fixtures/margo-ctt-params/margo.yaml (parameters)
//   ctt/margo-ctt-bad-version:1.0  utils/fixtures/margo-ctt-bad-version/margo.yaml
//                                  (apiVersion v99, must be rejected: VER-001)
//   ctt/ctt-sample-compose:1.0.0   Compose Archive of the samples' components
//   ctt/margo-ctt-archives:1.0     utils/fixtures/margo-ctt-archives/margo.yaml: one profile
//                                  per Compose Archive below (WFM REG-005..007)
//   ctt/ctt-archive-<name>:1.0.0   Compose Archives with one defect each: symlink,
//                                  hardlink, absolute, traversal (security constraints),
//                                  digest (blob does not match its digest), dirname
//                                  (valid, top-level directory not named after the
//                                  component); guard is valid
const FIXTURES = path.join(__dirname, '..', 'utils', 'fixtures');
const PKG_REPO = 'ctt/margo-ctt-package';
const PKG_TAG = '1.0';
const SAMPLE_REPO = 'ctt/margo-ctt-sample';
const sha = (b) => `sha256:${crypto.createHash('sha256').update(b).digest('hex')}`;
const blobs = new Map();
const repos = {};
function blob(bytes, mediaType, annotations) {
  blobs.set(sha(bytes), bytes);
  return { mediaType, digest: sha(bytes), size: bytes.length, ...(annotations ? { annotations } : {}) };
}
function addRepo(name, tag, manifest) {
  const bytes = Buffer.from(JSON.stringify({ schemaVersion: 2, mediaType: 'application/vnd.oci.image.manifest.v1+json', ...manifest }));
  repos[name] = { tag, manifest: bytes, digest: sha(bytes), layers: manifest.layers.map((l) => l.digest) };
}
const title = (f) => ({ 'org.opencontainers.image.title': f });
const resource = (f, mediaType, kind) => blob(fs.readFileSync(path.join(FIXTURES, 'margo-ctt-package', f)), mediaType,
  { ...title(f), 'org.margo.app.resource': kind });
function appPackage(name, description) {
  addRepo(name, PKG_TAG, {
    artifactType: 'application/vnd.margo.app.v1+json',
    config: blob(Buffer.from('{}'), 'application/vnd.oci.empty.v1+json'),
    layers: [
      blob(Buffer.from(description), 'application/vnd.margo.app.description.v1+yaml', title('margo.yaml')),
      resource('resources/opentelemtry-logo.png', 'application/vnd.margo.app.icon.v1+png', 'icon'),
      resource('resources/description.md', 'application/vnd.margo.app.descriptionFile.v1+markdown', 'descriptionFile'),
      resource('resources/license.txt', 'application/vnd.margo.app.licenseFile.v1+plain', 'licenseFile'),
      resource('resources/release-notes.md', 'application/vnd.margo.app.releaseNotes.v1+markdown', 'releaseNotes'),
    ],
    annotations: { 'org.opencontainers.image.version': PKG_TAG },
  });
}
appPackage(PKG_REPO, fs.readFileSync(path.join(FIXTURES, 'margo-ctt-package', 'margo.yaml'), 'utf8'));
const sampleDescription = fs.readFileSync(path.join(FIXTURES, 'margo-ctt-sample', 'margo.yaml'), 'utf8').replaceAll('{{CTT_REGISTRY}}', hostPort(PORT));
appPackage(SAMPLE_REPO, sampleDescription);
const ELIG_REPO = 'ctt/margo-ctt-eligibility';
const eligDescription = fs.readFileSync(path.join(FIXTURES, 'margo-ctt-eligibility', 'margo.yaml'), 'utf8').replaceAll('{{CTT_REGISTRY}}', hostPort(PORT));
appPackage(ELIG_REPO, eligDescription);
const fixture = (dir) => fs.readFileSync(path.join(FIXTURES, dir, 'margo.yaml'), 'utf8').replaceAll('{{CTT_REGISTRY}}', hostPort(PORT));
const paramsDescription = fixture('margo-ctt-params');
appPackage('ctt/margo-ctt-params', paramsDescription);
appPackage('ctt/margo-ctt-bad-version', fixture('margo-ctt-bad-version'));
// The sample's Compose Archive: one top-level directory with compose.yaml.
const composeSrc = path.join(DIR, 'compose-src', 'ctt-sample');
fs.mkdirSync(composeSrc, { recursive: true });
fs.writeFileSync(path.join(composeSrc, 'compose.yaml'), 'services:\n  ctt-sample:\n    image: busybox:1.36\n    command: ["sleep", "infinity"]\n');
execFileSync('tar', ['-czf', path.join(DIR, 'ctt-sample-compose.tar.gz'), '-C', path.dirname(composeSrc), 'ctt-sample']);
addRepo('ctt/ctt-sample-compose', '1.0.0', {
  artifactType: 'application/vnd.org.margo.component.compose+json',
  config: blob(Buffer.from('{}'), 'application/vnd.oci.empty.v1+json'),
  layers: [blob(fs.readFileSync(path.join(DIR, 'ctt-sample-compose.tar.gz')), 'application/vnd.org.margo.component.compose.tar+gzip',
    { 'org.margo.component.type': 'compose', 'org.margo.component.version': '1.0.0', ...title('ctt-sample-compose.tar.gz') })],
});
// Compose Archives for the WFM's archive checks, written entry by entry (ustar)
// so that each one breaks exactly one rule of the Compose Archive Structure.
function tarGz(entries) {
  const blocks = [];
  for (const e of entries) {
    const data = Buffer.from(e.data || '');
    const h = Buffer.alloc(512);
    const put = (text, at, len) => h.write(text, at, len, 'latin1');
    const oct = (n, len) => (n.toString(8).padStart(len - 1, '0') + '\0');
    put(e.name, 0, 100);
    put(oct(e.mode || (e.type === 'dir' ? 0o755 : 0o644), 8), 100, 8);
    put(oct(0, 8), 108, 8); put(oct(0, 8), 116, 8);
    put(oct(e.type === 'file' ? data.length : 0, 12), 124, 12);
    put(oct(1765843200, 12), 136, 12);
    put({ file: '0', link: '1', symlink: '2', dir: '5' }[e.type], 156, 1);
    put(e.linkname || '', 157, 100);
    put('ustar\0', 257, 6); put('00', 263, 2);
    put('        ', 148, 8);
    let sum = 0; for (const b of h) sum += b;
    put(sum.toString(8).padStart(6, '0') + '\0 ', 148, 8);
    blocks.push(h);
    if (e.type === 'file') blocks.push(data, Buffer.alloc((512 - (data.length % 512)) % 512));
  }
  blocks.push(Buffer.alloc(1024));
  return zlib.gzipSync(Buffer.concat(blocks));
}
const composeFor = (svc) => `services:\n  ${svc}:\n    image: busybox:1.36\n    command: ["sleep", "infinity"]\n`;
const archiveEntries = (dir, extra = []) => [{ name: `${dir}/`, type: 'dir' }, { name: `${dir}/compose.yaml`, type: 'file', data: composeFor(dir) }, ...extra];
const ARCHIVES = {
  guard: archiveEntries('arch-guard'),
  dirname: archiveEntries('ctt-unrelated-directory-name'),
  symlink: archiveEntries('arch-symlink', [{ name: 'arch-symlink/passwd', type: 'symlink', linkname: '/etc/passwd' }]),
  hardlink: archiveEntries('arch-hardlink', [{ name: 'arch-hardlink/passwd', type: 'link', linkname: '/etc/passwd' }]),
  absolute: archiveEntries('arch-absolute', [{ name: '/tmp/ctt-absolute.txt', type: 'file', data: 'absolute path\n' }]),
  traversal: archiveEntries('arch-traversal', [{ name: 'arch-traversal/../ctt-traversal.txt', type: 'file', data: 'path traversal\n' }]),
  digest: archiveEntries('arch-digest'),
};
const archiveDigests = {};
for (const [name, entries] of Object.entries(ARCHIVES)) {
  const bytes = tarGz(entries);
  const layer = blob(bytes, 'application/vnd.org.margo.component.compose.tar+gzip',
    { 'org.margo.component.type': 'compose', 'org.margo.component.version': '1.0.0', ...title(`ctt-archive-${name}.tar.gz`) });
  // digest: the registry serves other bytes (another compose.yaml) under the layer's digest.
  if (name === 'digest') blobs.set(layer.digest, tarGz(archiveEntries('arch-digest', [{ name: 'arch-digest/changed.txt', type: 'file', data: 'not the published archive\n' }])));
  archiveDigests[`ctt/ctt-archive-${name}`] = layer.digest;
  addRepo(`ctt/ctt-archive-${name}`, '1.0.0', { artifactType: 'application/vnd.org.margo.component.compose+json',
    config: blob(Buffer.from('{}'), 'application/vnd.oci.empty.v1+json'), layers: [layer] });
}
const ARCHIVES_REPO = 'ctt/margo-ctt-archives';
const archivesDescription = fixture('margo-ctt-archives');
appPackage(ARCHIVES_REPO, archivesDescription);

function serveRegistry(req, res, p) {
  const ociError = (status, code) => { record(req, status); send(res, status, { errors: [{ code, message: code.toLowerCase() }] }); };
  if (p === '/v2/' || p === '/v2') { record(req, 200); return send(res, 200, {}); }
  const m = /^\/v2\/(.+)\/(tags\/list|manifests\/[^/]+|blobs\/[^/]+)$/.exec(p);
  const repo = m && repos[m[1]];
  if (!repo) return ociError(404, 'NAME_UNKNOWN');
  const head = req.method === 'HEAD';
  const reply = (body, type, digest) => {
    record(req, 200);
    res.writeHead(200, { 'Content-Type': type, 'Content-Length': body.length, ...(digest ? { 'Docker-Content-Digest': digest } : {}), Connection: 'close' });
    return res.end(head ? undefined : body);
  };
  if (m[2] === 'tags/list') return reply(Buffer.from(JSON.stringify({ name: m[1], tags: [repo.tag] })), 'application/json');
  const ref = m[2].split('/')[1];
  if (m[2].startsWith('manifests/')) {
    return ref === repo.tag || ref === repo.digest ? reply(repo.manifest, 'application/vnd.oci.image.manifest.v1+json', repo.digest) : ociError(404, 'MANIFEST_UNKNOWN');
  }
  return blobs.has(ref) ? reply(blobs.get(ref), 'application/octet-stream', ref) : ociError(404, 'BLOB_UNKNOWN');
}

// ── Journal ───────────────────────────────────────────────────────────────────
const journal = [];
let seq = 0;
function push(entry) {
  journal.push({ seq: ++seq, time: new Date().toISOString(), ts: Date.now() / 1000, mode, ...entry });
  if (journal.length > 5000) journal.shift();
}
function record(req, status) {
  push({ port: req.socket.localPort, remote: req.socket.remoteAddress, method: req.method, path: req.url.split('?')[0],
    accept: req.headers.accept || '', ifNoneMatch: req.headers['if-none-match'] || '', userAgent: req.headers['user-agent'] || '', status });
}
// A client that refuses the mock's certificate shows up as a failed handshake.
function recordTlsError(port) {
  return (err, socket) => push({ port, remote: socket && socket.remoteAddress, tlsError: err.code || err.message });
}

function send(res, status, body, headers = {}) {
  const text = body === undefined ? '' : JSON.stringify(body);
  res.writeHead(status, { ...(text ? { 'Content-Type': `application/${status >= 400 ? 'problem+' : ''}json` } : {}), Connection: 'close', ...headers });
  res.end(text);
}
function etagOf(body) { return `"${crypto.createHash('sha256').update(JSON.stringify(body)).digest('hex').slice(0, 32)}"`; }

const problem = (status, name, title) => ({ type: `https://docs.margo.org/problem-types/${name}`, title, status });
function serveMis(req, res) {
  const p = req.url.split('?')[0];
  if (p.startsWith('/v2')) return serveRegistry(req, res, p);
  if (req.method !== 'GET') { record(req, 405); return send(res, 405, { error: 'method not allowed' }); }
  let body;
  if (p === '/.well-known/margo') {
    if (mode === 'down') { record(req, 503); return send(res, 503, problem(503, 'service-unavailable', 'MIS unavailable')); }
    if (mode === 'discovery-404') { record(req, 404); return send(res, 404, problem(404, 'discovery-document-not-found', 'Discovery document not found')); }
    body = discovery();
  } else if (p === BUNDLE_PATH) {
    if (mode === 'down') { record(req, 503); return send(res, 503, problem(503, 'service-unavailable', 'MIS unavailable')); }
    if (mode === 'retry-after') { record(req, 503); return send(res, 503, problem(503, 'service-unavailable', 'Try again later'), { 'Retry-After': '45' }); }
    body = bundle();
  } else { record(req, 404); return send(res, 404, { type: 'about:blank', title: 'Not Found', status: 404 }); }
  const etag = etagOf(body);
  // A long HTTP freshness lifetime on the bundle: the refresh hint, not HTTP
  // caching, decides when the client refreshes (IDENT-068).
  const cache = p === BUNDLE_PATH ? { 'Cache-Control': 'max-age=86400' } : {};
  if (req.headers['if-none-match'] === etag) { record(req, 304); return send(res, 304, undefined, { ETag: etag, ...cache }); }
  record(req, 200);
  return send(res, 200, body, { ETag: etag, ...cache });
}

const app = https.createServer(secureContext(server), (req, res) => {
  const p = req.url.split('?')[0];
  if (p === '/ctt/registry' && req.method === 'GET') {
    return send(res, 200, { reference: `${hostPort(PORT)}/${PKG_REPO}:${PKG_TAG}`, repo: PKG_REPO, tag: PKG_TAG, layers: repos[PKG_REPO].layers,
      ca: tlsCa.cert, sample: { reference: `${hostPort(PORT)}/${SAMPLE_REPO}:${PKG_TAG}`, description: sampleDescription },
      eligibility: { reference: `${hostPort(PORT)}/${ELIG_REPO}:${PKG_TAG}`, description: eligDescription },
      params: { reference: `${hostPort(PORT)}/ctt/margo-ctt-params:${PKG_TAG}`, description: paramsDescription,
        badVersion: `${hostPort(PORT)}/ctt/margo-ctt-bad-version:${PKG_TAG}` },
      archives: { reference: `${hostPort(PORT)}/${ARCHIVES_REPO}:${PKG_TAG}`, description: archivesDescription, blobs: archiveDigests } });
  }
  if (p === '/ctt/aia/intermediate.der') {
    const der = path.join(DIR, 'crafted', 'aia-intermediate.der');
    record(req, fs.existsSync(der) ? 200 : 404);
    if (!fs.existsSync(der)) return send(res, 404, undefined);
    res.writeHead(200, { 'Content-Type': 'application/pkix-cert', Connection: 'close' });
    return res.end(fs.readFileSync(der));
  }
  if (p === '/ctt/journal' && req.method === 'GET') {
    const since = Number(new URL(req.url, origin).searchParams.get('since') || 0);
    return send(res, 200, { last: seq, mode, refreshHint: REFRESH_HINT, requests: journal.filter((e) => e.seq > since) });
  }
  if (p === '/ctt/mode' && req.method === 'PUT') {
    let data = '';
    req.on('data', (c) => { data += c; });
    req.on('end', () => {
      let want;
      try { want = JSON.parse(data).mode; } catch { want = undefined; }
      if (!MODES[want]) return send(res, 400, { error: `unknown mode; one of: ${Object.keys(MODES).join(', ')}` });
      if (want !== mode) sequence++;
      mode = want;
      app.setSecureContext(secureContext(serverCerts[mode] || server));
      console.log(`[mock MIS] mode ${mode}: ${MODES[mode]}`);
      return send(res, 200, { mode, sequence });
    });
    return undefined;
  }
  return serveMis(req, res);
});
app.on('tlsClientError', recordTlsError(PORT));
// The http:// and other-origin targets: any request that arrives here is the
// WFM accepting a trustBundleUri it must reject.
http.createServer(serveMis).listen(PORT + 1);
https.createServer(secureContext(ensureServerCert(untrustedCa, 'other-origin-server')), serveMis)
  .on('tlsClientError', recordTlsError(PORT + 2)).listen(PORT + 2);
// The runner finds the mock through this file (and trusts tls-ca-cert.pem).
fs.writeFileSync(path.join(DIR, 'url'), `${origin}\n`);
app.listen(PORT, () => {
  console.log(`[mock MIS] ${origin} (trust domain ${trustDomain}; refresh hint ${REFRESH_HINT} s)`);
  console.log(`[mock MIS] give the WFM this MIS TLS trust anchor: ${tlsCa.cert}`);
  console.log(`[mock MIS] CTT registry (same TLS certificate): ${Object.keys(repos).map((r) => `${hostPort(PORT)}/${r}:${repos[r].tag}`).join(', ')}`);
});
