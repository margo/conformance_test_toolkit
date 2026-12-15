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
});
