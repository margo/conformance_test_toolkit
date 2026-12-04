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
//
// Usage: node mock_mis.js --host <ip-or-dns> [--port 9444] [--cert-dir <dir>] [--refresh-hint 20]
// Files (created once) in <cert-dir>/mock-mis/: tls-ca.pem (give it to the WFM
// as its MIS TLS trust), tls-server-*.pem, test-ca-*.pem.
'use strict';
const fs = require('fs');
const path = require('path');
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
function ensureCa(name, cn) {
  const cert = path.join(DIR, `${name}-cert.pem`), key = path.join(DIR, `${name}-key.pem`);
  if (!fs.existsSync(cert)) {
    openssl('ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', key);
    openssl('req', '-new', '-x509', '-days', '3650', '-key', key, '-out', cert, '-subj', `/O=Margo CTT/CN=${cn}`,
      '-addext', 'basicConstraints=critical,CA:TRUE', '-addext', 'keyUsage=critical,keyCertSign,cRLSign');
  }
  return { cert, key };
}
function ensureServerCert(ca) {
  const cert = path.join(DIR, 'tls-server-cert.pem'), key = path.join(DIR, 'tls-server-key.pem');
  const san = isIp ? `IP:${HOST}` : `DNS:${HOST}`;
  const current = fs.existsSync(cert) ? new crypto.X509Certificate(fs.readFileSync(cert)).subjectAltName || '' : '';
  if (!current.includes(isIp ? `IP Address:${HOST}` : `DNS:${HOST}`)) {
    const csr = path.join(DIR, 'tls-server.csr'), ext = path.join(DIR, 'tls-server.ext');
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
const ownSvid = pemCerts(path.join(CERT_DIR, 'svid-cert.pem'))[0];
const trustDomain = (/URI:spiffe:\/\/([^/,\s]+)/.exec(ownSvid.subjectAltName || '') || [])[1];
const origin = `https://${isIp && HOST.includes(':') ? `[${HOST}]` : HOST}:${PORT}`;

let sequence = 1;
const MODES = {
  normal: 'real MIS anchors + CTT test CA',
};
let mode = 'normal';
function bundle() {
  return { spiffe_sequence: sequence, spiffe_refresh_hint: REFRESH_HINT, keys: [...realAnchors, testAnchor].map(jwkOf) };
}
function discovery() {
  return { trustDomain, trustBundleUri: `${origin}/.well-known/spiffe/bundle.json` };
}

// ── Journal ───────────────────────────────────────────────────────────────────
const journal = [];
let seq = 0;
function record(req, status) {
  journal.push({ seq: ++seq, time: new Date().toISOString(), ts: Date.now() / 1000, remote: req.socket.remoteAddress,
    method: req.method, path: req.url.split('?')[0], accept: req.headers.accept || '', ifNoneMatch: req.headers['if-none-match'] || '',
    userAgent: req.headers['user-agent'] || '', status, mode });
  if (journal.length > 5000) journal.shift();
}

function send(res, status, body, headers = {}) {
  const text = body === undefined ? '' : JSON.stringify(body);
  res.writeHead(status, { ...(text ? { 'Content-Type': 'application/json' } : {}), ...headers });
  res.end(text);
}
function etagOf(body) { return `"${crypto.createHash('sha256').update(JSON.stringify(body)).digest('hex').slice(0, 32)}"`; }

const app = https.createServer({ cert: fs.readFileSync(server.cert), key: fs.readFileSync(server.key) }, (req, res) => {
  const p = req.url.split('?')[0];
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
      console.log(`[mock MIS] mode ${mode}: ${MODES[mode]}`);
      return send(res, 200, { mode, sequence });
    });
    return undefined;
  }
  if (req.method !== 'GET') { record(req, 405); return send(res, 405, { error: 'method not allowed' }); }
  let body;
  if (p === '/.well-known/margo') body = discovery();
  else if (p === '/.well-known/spiffe/bundle.json') body = bundle();
  else { record(req, 404); return send(res, 404, { type: 'about:blank', title: 'Not Found', status: 404 }); }
  const etag = etagOf(body);
  // A long HTTP freshness lifetime on the bundle: the refresh hint, not HTTP
  // caching, decides when the client refreshes (IDENT-068).
  const cache = p.endsWith('bundle.json') ? { 'Cache-Control': 'max-age=86400' } : {};
  if (req.headers['if-none-match'] === etag) { record(req, 304); return send(res, 304, undefined, { ETag: etag, ...cache }); }
  record(req, 200);
  return send(res, 200, body, { ETag: etag, ...cache });
});
// The runner finds the mock through this file (and trusts tls-ca-cert.pem).
fs.writeFileSync(path.join(DIR, 'url'), `${origin}\n`);
app.listen(PORT, () => {
  console.log(`[mock MIS] ${origin} (trust domain ${trustDomain}; refresh hint ${REFRESH_HINT} s)`);
  console.log(`[mock MIS] give the WFM this MIS TLS trust anchor: ${tlsCa.cert}`);
});
