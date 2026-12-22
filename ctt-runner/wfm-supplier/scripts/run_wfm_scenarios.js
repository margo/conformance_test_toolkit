#!/usr/bin/env node

const fs = require('fs');
const path = require('path');
const https = require('https');
const crypto = require('crypto');
const { execFileSync } = require('child_process');
// js-yaml 4.1.0 (MIT), vendored so no npm install is needed: the WFM serves an
// ApplicationDeployment as YAML, read through the "_yaml." field prefix.
const yaml = require('./vendor/js-yaml.min.js');

function usage() {
  console.error(
    'Usage: node run_wfm_scenarios.js <base-url> <scenarios.json> <report.html> <cert-dir> [group-name] [group-version] [--miaf-url <url>]\n' +
    '\n' +
    '  <base-url>    WFM SBI URL; use the mTLS port for Symphony, e.g.:\n' +
    '    https://wfm.vendor.com:4443\n' +
    '    https://symphony.machine:8084/v1alpha2/margo   (Symphony mTLS SBI)\n' +
    '\n' +
    '  --miaf-url    Override URL for mtls:true steps (use only when WFM has separate\n' +
    '                mTLS and plain-TLS ports); defaults to <base-url> when omitted\n' +
    '\n' +
    '   or: node run_wfm_scenarios.js --curl <METHOD> <endpoint> --base-url <url> --cert-dir <dir> ' +
    '[--body <json>] [--header "Name: value"]... [--unsigned]\n' +
    '   or: node run_wfm_scenarios.js --fetch-trust-bundle <mis-base-url> <output-ca.pem>'
  );
  process.exit(2);
}

// --fetch-trust-bundle: the MIAF "one-time, at suite startup" step — fetch the
// WFM supplier's published trust bundle from their MIS and write it out as a CA
// PEM file, once, before any scenario runs. Not a per-test-case operation and not
// wired into the scenario loop at all: run this once (e.g. in CI setup, or by
// hand), then point a cert dir's svid-ca.pem at the output for every later run.
// No identity of our own is needed for this — MIS's discovery/bundle endpoints
// are unauthenticated by design (MIAF spec) — so this branches out before any
// cert loading happens below, unlike --curl mode.
const isTrustBundleMode = process.argv[2] === '--fetch-trust-bundle';
if (isTrustBundleMode) {
  fetchTrustBundleMode(process.argv.slice(3))
    .then((ok) => process.exit(ok ? 0 : 1))
    .catch((err) => { console.error(err.stack || err); process.exit(1); });
  return;
}

// --declarations-summary <cert-dir>: for the CTT CLI, before it asks the
// person running the CTT to confirm the declarations. Creates the declaration
// sheet in the cert folder when it is missing and prints KEY=value lines.
if (process.argv[2] === '--declarations-summary') {
  const st = declarationStatus(process.argv[3] || '.');
  const c = st ? st.count : { '': 0, no: 0 };
  const total = st ? st.declared.length : 0;
  console.log(`DECLARED=${total}`);
  console.log(`ANSWERED=${total - c['']}`);
  console.log(`ANSWERED_NO=${c.no}`);
  console.log(`NOT_ANSWERED=${c['']}`);
  console.log(`SHEET=${st ? st.sheet.file : ''}`);
  console.log(`CREATED=${st && st.sheet.created ? 'yes' : 'no'}`);
  return;
}

// --curl debug mode: sign and fire ONE ad-hoc request, print the equivalent curl
// command plus the raw response — for manually poking at a requirement on the CLI,
// the way you'd use Postman. Reuses signRequest/prepareContentDigest/request/
// injectCertificate below (hoisted function declarations) instead of a second,
// separate signing implementation. See runCurlMode() further down.
const isCurlMode = process.argv[2] === '--curl';

let baseUrlArg, scenariosFile, reportFile, certDir, groupName, groupVersion, curlArgs;
let miafUrlArg;
if (isCurlMode) {
  curlArgs = parseCurlArgs(process.argv.slice(3));
  baseUrlArg = curlArgs.baseUrl;
  certDir = curlArgs.certDir;
  if (!baseUrlArg || !certDir || !curlArgs.method || !curlArgs.endpoint) usage();
} else {
  const rawArgs = process.argv.slice(2);
  const miafIdx = rawArgs.indexOf('--miaf-url');
  if (miafIdx !== -1) {
    miafUrlArg = rawArgs[miafIdx + 1];
    rawArgs.splice(miafIdx, 2);
  }
  [baseUrlArg, scenariosFile, reportFile, certDir, groupName, groupVersion] = rawArgs;
  if (!baseUrlArg || !scenariosFile || !reportFile || !certDir) usage();
}

const baseUrl = baseUrlArg.replace(/\/+$/, '');
const miafUrl = (miafUrlArg || '').replace(/\/+$/, '') || baseUrl;
const privateKeyPath = path.join(certDir, 'device.key');
const deviceCertPath = path.join(certDir, 'device-cert.pem');
const caCertPath = path.join(certDir, 'ca-cert.pem');

// CTT Margo Version — the Margo spec version this conformance tool validates against
function readCttMargoVersion() {
  try {
    const specText = fs.readFileSync(path.join(__dirname, 'spec.yaml'), 'utf8');
    const match = specText.match(/^\s*version:\s*(\S+)/m);
    return match ? match[1] : 'unknown';
  } catch {
    return 'unknown';
  }
}
const cttMargoVersion = readCttMargoVersion();

// Compute SHA-256 hex thumbprint of PKIX DER public key — matches ComputeKeyIDFromPrivateKeyPEM
// in shared-lib/crypto/keyid.go so the WFM can correlate the keyid to the registered cert.
function computeKeyId(privateKeyPem) {
  try {
    const privObj = crypto.createPrivateKey(privateKeyPem);
    const pubDer = crypto.createPublicKey(privObj).export({ format: 'der', type: 'spki' });
    return crypto.createHash('sha256').update(pubDer).digest('hex');
  } catch {
    return 'device-key'; // fallback for unexpected key formats
  }
}

let privateKey = fs.readFileSync(privateKeyPath, 'utf8');
let deviceCertificate = fs.readFileSync(deviceCertPath, 'utf8');
let deviceCertificateBase64 = Buffer.from(deviceCertificate).toString('base64');
const caCertificate = fs.existsSync(caCertPath) ? fs.readFileSync(caCertPath) : undefined;

let keyid = computeKeyId(privateKey);

// MIAF (mTLS) identity — loaded only if present, so scenarios/environments that
// don't have one yet are completely unaffected. Same certDir as the RFC 9421
// identity above; separate files because it's a different credential (an
// X.509-SVID with a SPIFFE URI SAN), not a replacement for the old one.
// See wfm-supplier/fixtures/miaf/README.md for how to generate/replace it.
const svidCertPath = path.join(certDir, 'svid-cert.pem');
const svidKeyPath  = path.join(certDir, 'svid-key.pem');
const svidCaPath   = path.join(certDir, 'svid-ca.pem');
const miafIdentity = (fs.existsSync(svidCertPath) && fs.existsSync(svidKeyPath))
  ? {
      cert: fs.readFileSync(svidCertPath, 'utf8'),
      key: fs.readFileSync(svidKeyPath, 'utf8'),
      ca: fs.existsSync(svidCaPath) ? fs.readFileSync(svidCaPath, 'utf8') : caCertificate,
    }
  : null;

// The SVID this suite used before its client SVID was last re-issued, kept by
// Setup MIAF Identity. Only the SVID Rotation scenario uses it.
const svidPreviousCertPath = path.join(certDir, 'svid-previous-cert.pem');
const svidPreviousKeyPath  = path.join(certDir, 'svid-previous-key.pem');
const previousIdentity = (miafIdentity && fs.existsSync(svidPreviousCertPath) && fs.existsSync(svidPreviousKeyPath))
  ? {
      cert: fs.readFileSync(svidPreviousCertPath, 'utf8'),
      key: fs.readFileSync(svidPreviousKeyPath, 'utf8'),
      ca: miafIdentity.ca,
    }
  : null;

// Optional extra SVIDs, issued by the same MIS and placed in the cert folder as
// <name>-cert.pem / <name>-key.pem. A step that needs one is NOT RUN without it.
//   other-wfm-client-svid  a client of another WFM (different wfm-id)      IDENT-093/108/118
//   non-client-svid        a SPIFFE ID without /client/<id> (WFM shape)    IDENT-092/101
//   expired-client-svid    the CTT's own client SPIFFE ID, already expired IDENT-015/036/037
//   second-client-svid     another authorized client of the same WFM       MGMT-016
//   retired-client-svid    a still-valid client of the same WFM whose      MGMT-019/023,
//                          relationship the operator has retired           IDENT-106/125
const OPTIONAL_SVIDS = {
  'other-wfm': 'other-wfm-client-svid',
  'non-client': 'non-client-svid',
  expired: 'expired-client-svid',
  'second-client': 'second-client-svid',
  'retired-client': 'retired-client-svid',
  // Minted by the operator just before the run with the CTT's own client
  // SPIFFE ID and a short TTL: the connection-lifetime checks hold a
  // connection authenticated by it until it has expired.
  'short-lived': 'short-lived-client-svid',
};
function optionalIdentity(source) {
  const base = path.join(certDir, OPTIONAL_SVIDS[source]);
  if (!miafIdentity || !fs.existsSync(`${base}-cert.pem`) || !fs.existsSync(`${base}-key.pem`)) return null;
  return { cert: fs.readFileSync(`${base}-cert.pem`, 'utf8'), key: fs.readFileSync(`${base}-key.pem`, 'utf8'), ca: miafIdentity.ca };
}

// "Recognition by the WFM Client" (MIAF WFM Identity Profile): the WFM this
// client may talk to is fixed by its own SVID — a client named
// spiffe://<trust-domain>/margo/wfm/<wfm-id>/client/<wfm-client-id> belongs to
// the WFM spiffe://<trust-domain>/margo/wfm/<wfm-id>, and the server's SVID
// must carry exactly that SPIFFE ID.
function spiffeIdOf(subjectAltName) {
  const match = /URI:(spiffe:\/\/[^,\s]+)/.exec(subjectAltName || '');
  return match ? match[1] : null;
}

const ownSpiffeId = miafIdentity ? spiffeIdOf(new crypto.X509Certificate(miafIdentity.cert).subjectAltName) : null;
const expectedWfmSpiffeId =
  ownSpiffeId && ownSpiffeId.includes('/client/') ? ownSpiffeId.slice(0, ownSpiffeId.lastIndexOf('/client/')) : null;

function recognizeWfm(peerCertificate) {
  if (!expectedWfmSpiffeId) {
    return new Error(
      `this suite's SVID (${ownSpiffeId || 'no SPIFFE ID'}) is not a WFM Client identity — ` +
      'expected spiffe://<trust-domain>/margo/wfm/<wfm-id>/client/<wfm-client-id>'
    );
  }
  const presented = spiffeIdOf(peerCertificate.subjectaltname);
  if (presented !== expectedWfmSpiffeId) {
    return new Error(`WFM presented ${presented || 'no SPIFFE ID'}, expected ${expectedWfmSpiffeId} (the WFM this client SVID belongs to)`);
  }
  return undefined;
}

// step.svid_source "untrusted": a certificate with the CTT's own SPIFFE ID that
// the MIS did not issue (self-signed, made here with openssl). A WFM must refuse it.
let untrustedIdentityCache = null;
function untrustedIdentity() {
  if (untrustedIdentityCache) return untrustedIdentityCache;
  const { execFileSync } = require('child_process');
  const dir = fs.mkdtempSync(path.join(require('os').tmpdir(), 'ctt-untrusted-'));
  const keyFile = path.join(dir, 'key.pem');
  const certFile = path.join(dir, 'cert.pem');
  try {
    execFileSync('openssl', ['ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', keyFile], { stdio: 'ignore' });
    execFileSync('openssl', ['req', '-new', '-x509', '-days', '1', '-key', keyFile, '-out', certFile,
      '-subj', '/CN=ctt-untrusted-client',
      '-addext', `subjectAltName=URI:${ownSpiffeId}`,
      '-addext', 'basicConstraints=critical,CA:FALSE',
      '-addext', 'extendedKeyUsage=clientAuth'], { stdio: 'ignore' });
    untrustedIdentityCache = { cert: fs.readFileSync(certFile, 'utf8'), key: fs.readFileSync(keyFile, 'utf8'), ca: miafIdentity.ca };
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
  return untrustedIdentityCache;
}

// step.svid_source "forged-chain": a leaf for another client of the same WFM,
// signed with the CTT's own SVID key and presented with the CTT's SVID as its
// "intermediate". The chain reaches the Trust Bundle, but an X.509-SVID has
// cA=false and cannot sign certificates (rc.3 X.509-SVID validation), so a WFM
// must refuse it.
let forgedChainIdentityCache = null;
function forgedChainIdentity() {
  if (forgedChainIdentityCache) return forgedChainIdentityCache;
  const dir = fs.mkdtempSync(path.join(require('os').tmpdir(), 'ctt-forged-'));
  const file = (name) => path.join(dir, name);
  try {
    fs.writeFileSync(file('ext'), [
      `subjectAltName=URI:${ownSpiffeId.replace(/\/client\/[^/]+$/, '/client/ctt-forged-client')}`,
      'basicConstraints=critical,CA:FALSE',
      'extendedKeyUsage=clientAuth',
    ].join('\n') + '\n');
    execFileSync('openssl', ['ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', file('key.pem')], { stdio: 'ignore' });
    execFileSync('openssl', ['req', '-new', '-key', file('key.pem'), '-subj', '/CN=ctt-forged-client', '-out', file('req.csr')], { stdio: 'ignore' });
    execFileSync('openssl', ['x509', '-req', '-in', file('req.csr'), '-CA', svidCertPath, '-CAkey', svidKeyPath,
      '-set_serial', String(Date.now()), '-days', '1', '-extfile', file('ext'), '-out', file('cert.pem')], { stdio: 'ignore' });
    forgedChainIdentityCache = {
      cert: fs.readFileSync(file('cert.pem'), 'utf8') + miafIdentity.cert,
      key: fs.readFileSync(file('key.pem'), 'utf8'),
      ca: miafIdentity.ca,
    };
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
  return forgedChainIdentityCache;
}

// step.svid_source "anchor-toggled" (IDENT-024): the CTT's own SVID chain in the
// other form the spec allows, compared with what every other step sends. With
// the CA in the TLS store, OpenSSL completes a leaf-only svid-cert.pem up to
// and including the trust anchor, so the usual form is "anchor included",
// except when svid-cert.pem carries intermediates without the anchor.
//   - usual form includes the anchor: present svid-cert.pem without it. A
//     leaf-only chain is sent with omitAnchor (see request()).
//   - usual form omits it: append the svid-ca.pem anchor that issued the chain.
// A WFM must accept both. null when no anchor in svid-ca.pem issued the chain.
const pemCerts = (text) => text.match(/-----BEGIN CERTIFICATE-----[\s\S]+?-----END CERTIFICATE-----/g) || [];
function anchorToggledIdentity() {
  const file = pemCerts(miafIdentity.cert);
  const tail = new crypto.X509Certificate(file[file.length - 1]);
  const hasAnchor = file.length > 1 && tail.checkIssued(tail);
  const chain = hasAnchor ? file.slice(0, -1) : file;
  const top = new crypto.X509Certificate(chain[chain.length - 1]);
  const anchor = pemCerts(miafIdentity.ca).find((p) => {
    const a = new crypto.X509Certificate(p);
    return top.checkIssued(a) && top.verify(a.publicKey);
  });
  if (!anchor) return null;
  const pem = (certs) => certs.join('\n') + '\n';
  if (hasAnchor || chain.length === 1) return { ...miafIdentity, cert: pem(chain), omitAnchor: chain.length === 1 };
  return { ...miafIdentity, cert: pem([...chain, anchor]) };
}

// For mtls.omitAnchor: the CTT's own check of the WFM's SVID chain, done right
// after the handshake because the TLS store is left empty. Each certificate must
// be valid now and signed by the next one sent, ending at a svid-ca.pem anchor;
// then the same SPIFFE ID rule as recognizeWfm(). Returns an error text or ''.
function wfmChainError(socket, caPem) {
  const anchors = pemCerts(caPem).map((p) => new crypto.X509Certificate(p));
  const sent = [];
  for (let c = socket.getPeerCertificate(true); c && c.raw && !sent.some((x) => x.raw.equals(c.raw)); c = c.issuerCertificate) sent.push(c);
  if (!sent.length) return 'the WFM presented no certificate';
  const certs = sent.map((c) => new crypto.X509Certificate(c.raw));
  const now = new Date();
  for (let cur = certs[0], depth = 0; cur && depth < 8; depth++) {
    if (new Date(cur.validFrom) > now || new Date(cur.validTo) < now) return `WFM certificate "${cur.subject}" is not valid now`;
    if (anchors.some((a) => cur.checkIssued(a) && cur.verify(a.publicKey))) {
      const err = recognizeWfm(sent[0]);
      return err ? err.message : '';
    }
    const issuer = cur;
    cur = certs.find((c) => c !== issuer && c.ca && issuer.checkIssued(c) && issuer.verify(c.publicKey));
  }
  return 'the WFM SVID does not chain to a trust anchor in svid-ca.pem';
}

// step.svid_source drives the SVID Rotation scenario: "previous" presents the
// SVID in use before the rotation, "refreshed" the current one. Without a kept
// previous SVID no rotation has happened, so there is nothing to test — the
// step is reported as NOT RUN instead of passing on the unrotated SVID.
// Returns the reason a step cannot run, or ''.
function svidSourceBlocker(step) {
  if (step.applies_if_wfm_key && !(lastWfmKey && lastWfmKey[step.applies_if_wfm_key])) {
    return `the WFM's SVID key is not ${step.applies_if_wfm_key.toUpperCase()}`;
  }
  if (step.svid_source === 'anchor-toggled') {
    return anchorToggledIdentity() ? '' : 'no trust anchor in svid-ca.pem issued the CTT\'s client SVID chain';
  }
  if (['untrusted', 'forged-chain', 'none', undefined].includes(step.svid_source)) return '';
  if (OPTIONAL_SVIDS[step.svid_source]) {
    const name = OPTIONAL_SVIDS[step.svid_source];
    const identity = optionalIdentity(step.svid_source);
    if (!identity) return `no ${name} — issue it with the MIS and place it in the CTT cert folder as ${name}-cert.pem and ${name}-key.pem`;
    const cert = new crypto.X509Certificate(identity.cert);
    const id = spiffeIdOf(cert.subjectAltName);
    if (step.svid_source === 'expired' && id !== ownSpiffeId) return `${name} must carry the CTT's own client SPIFFE ID (${ownSpiffeId}), not ${id}`;
    if (step.svid_source === 'expired' && new Date(cert.validTo) > new Date()) return `${name} has not expired yet (valid until ${cert.validTo})`;
    if (step.svid_source === 'second-client' && (id === ownSpiffeId || !id || !id.startsWith(ownSpiffeId.replace(/[^/]+$/, '')))) {
      return `${name} must be another client of the same WFM (${ownSpiffeId.replace(/[^/]+$/, '')}<other-id>), not ${id}`;
    }
    if (step.svid_source === 'short-lived') {
      if (id !== ownSpiffeId) return `${name} must carry the CTT's own client SPIFFE ID (${ownSpiffeId}), not ${id}`;
      const left = (new Date(cert.validTo) - Date.now()) / 1000;
      if (left < 60 || left > 1200) {
        return `${name} expires at ${cert.validTo}: it must expire 1 to 20 minutes from now — mint it again just before the run`;
      }
    }
    if (step.svid_source === 'retired-client') {
      const clients = ownSpiffeId.replace(/[^/]+$/, '');
      const second = optionalIdentity('second-client');
      const secondId = second && spiffeIdOf(new crypto.X509Certificate(second.cert).subjectAltName);
      if (!id || id === ownSpiffeId || id === secondId || !id.startsWith(clients)) {
        return `${name} must be a retired client of the same WFM (${clients}<retired-id>), not the CTT's own or second client: ${id}`;
      }
      if (new Date(cert.validFrom) > new Date() || new Date(cert.validTo) < new Date()) {
        return `${name} is not valid now (valid ${cert.validFrom} to ${cert.validTo}); a refusal would then come from its validity, not from local policy`;
      }
    }
    return '';
  }
  if (!previousIdentity) {
    return 'no SVID rotation to test — re-issue the client SVID for the same SPIFFE ID and run Setup MIAF Identity again (it keeps the SVID it replaces)';
  }
  const previous = new crypto.X509Certificate(previousIdentity.cert);
  if (spiffeIdOf(previous.subjectAltName) !== ownSpiffeId) {
    return 'the kept pre-rotation SVID belongs to a different SPIFFE ID than the current SVID';
  }
  if (step.svid_source === 'previous' && new Date(previous.validTo) < new Date()) {
    return 'the pre-rotation SVID has expired';
  }
  return '';
}

// Identity/certs are loaded above exactly as the normal run does — curl mode exits
// here, before anything below that depends on a scenarios file (a bare top-level
// `return` is valid because Node wraps this file in a function).
if (isCurlMode) {
  runCurlMode(curlArgs)
    .then((failed) => process.exit(failed ? 1 : 0))
    .catch((err) => { console.error(err.stack || err); process.exit(1); });
  return;
}

// ─────────────────────────────────────────────────────────────────────────────
// Postman collection format detection and conversion
// ─────────────────────────────────────────────────────────────────────────────

function isPostmanCollection(data) {
  if (!data || typeof data !== 'object' || Array.isArray(data)) return false;
  if (!Array.isArray(data.item)) return false;
  // Standard Postman v2.1 / portman generated: info.schema points to getpostman.com
  if (data.info && typeof data.info.schema === 'string' && data.info.schema.includes('getpostman.com')) return true;
  // Postman export with info but without schema (older/different formats)
  if (data.info && typeof data.info === 'object' && (data.info.name || data.info._postman_id)) return true;
  // Portman/openapi-to-postman style: metadata lives in _ key instead of info
  if (data._ && typeof data._ === 'object' && data._.postman_id) return true;
  return false;
}

// A Postman collection is converted to one scenario of mTLS steps (rc.3 has no
// other transport). Postman variables become the runner's context placeholders:
// ":name" path segments and "{{name}}" anywhere turn into "{name}".
function postmanVarsToPlaceholders(value) {
  if (typeof value === 'string') return value.replace(/\{\{\s*([^}\s]+)\s*\}\}/g, '{$1}');
  if (Array.isArray(value)) return value.map(postmanVarsToPlaceholders);
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.entries(value).map(([k, v]) => [k, postmanVarsToPlaceholders(v)]));
  }
  return value;
}

// The spec names the path parameter "digest" on both the bundle and the
// deployment endpoint; they are different values, so they get different names.
// A ":name" segment takes the variable its Path Variables row refers to
// ("{{myDevice}}"), otherwise the variable called "name". A literal typed in
// that row is ignored: generated collections fill it with sample text.
function postmanSegToContextVar(seg, precedingPath, pathVariables) {
  const match = /^:(.+)$/.exec(seg) || /^\{\{\s*([^}\s]+)\s*\}\}$/.exec(seg);
  if (!match) return postmanVarsToPlaceholders(seg);
  const row = (pathVariables || []).find((v) => v.key === match[1]);
  const reference = /^\{\{\s*([^}\s]+)\s*\}\}$/.exec((row && row.value) || '');
  const name = reference ? reference[1] : match[1];
  if (name === 'digest') {
    return precedingPath[precedingPath.length - 1] === 'bundles' ? '{bundleDigest}' : '{deploymentDigest}';
  }
  return `{${name}}`;
}

// The request path after the base URL, as segments. Uses url.path when the
// export has it, otherwise the raw URL without "{{baseUrl}}" or scheme and host.
function postmanRequestPath(url) {
  if (url && typeof url === 'object' && Array.isArray(url.path) && url.path.length) return url.path;
  const raw = (typeof url === 'string' ? url : (url && url.raw) || '')
    .replace(/^\{\{[^}]+\}\}/, '')
    .replace(/^[a-z]+:\/\/[^/]+/i, '')
    .split('?')[0];
  return raw.split('/').filter(Boolean);
}

function postmanPathToEndpoint(pathArr, pathVariables) {
  return '/' + pathArr.map((seg, i) => postmanSegToContextVar(seg, pathArr.slice(0, i), pathVariables)).join('/');
}

// The JSON request body. A bare {{name}} used as a value (for example a number)
// is quoted first so the body parses; substitute() puts the typed value back.
function postmanRequestBody(req) {
  const raw = req.body && req.body.raw;
  if (!raw) return null;
  const parseable = raw.replace(/([:\[,]\s*)\{\{\s*([^}\s]+)\s*\}\}(\s*[,}\]])/g, '$1"{{$2}}"$3');
  try {
    return postmanVarsToPlaceholders(JSON.parse(parseable));
  } catch (_) {
    return null;
  }
}

// What the runner knows about the rc.3 endpoints.
//  - extract_context: values kept from a successful response, so later requests
//    can use {deploymentId}, {deploymentDigest}, {bundleDigest}, {manifestVersion}, {manifestEtag}.
//  - order, headers, request_body: used only for a request that documents several
//    responses (an API description, typically generated from the OpenAPI file).
//    Its sample values are not a usable request, so the runner sends this one
//    and places the endpoint in device lifecycle order.
const POSTMAN_ENDPOINT_RULES = {
  'PUT /api/v1/capabilities/{deviceId}': {
    order: 0,
    request_body: {
      properties: {
        id: '{deviceId}', vendor: 'Conformance Test Suite', modelNumber: 'CTS-POSTMAN-1', serialNumber: 'SN-POSTMAN-001',
        cpus: [{ cores: 4, architecture: 'arm64' }], memory: '16Gi', storage: '256Gi',
        interfaces: [{ type: 'ethernet' }], peripherals: [], otelCollector: false,
        supportedRuntimes: ['oci'], supportedDeploymentTypes: ['helm', 'compose'],
      },
    },
  },
  'GET /api/v1/deployments': {
    order: 1,
    headers: { Accept: 'application/vnd.margo.manifest.v1+json' },
    extract_context: {
      deploymentId: 'deployments.0.deploymentId',
      deploymentDigest: 'deployments.0.digest',
      bundleDigest: 'bundle.digest',
      manifestVersion: 'manifestVersion',
      manifestEtag: '_headers.etag',
    },
  },
  'GET /api/v1/deployments/{deploymentId}/{deploymentDigest}': { order: 2, headers: { Accept: 'application/yaml' } },
  'GET /api/v1/bundles/{bundleDigest}': { order: 3, headers: { Accept: 'application/vnd.margo.bundle.v1+tar+gzip' } },
  'POST /api/v1/deployments/{deploymentId}/status': {
    order: 4,
    request_body: {
      deploymentId: '{deploymentId}', adoptedManifestVersion: '{manifestVersion}',
      status: { state: 'installing' }, components: [],
    },
  },
  // Unregistering ends the device's session, so it comes last.
  'DELETE /api/v1/capabilities/{deviceId}': { order: 9 },
};
const POSTMAN_UNKNOWN_ENDPOINT_ORDER = 5;

const ZERO_DIGEST = 'sha256:' + '0'.repeat(64);

// For a request that documents several responses: how to change the request
// so the WFM should answer with this error. Returns null when a client cannot
// provoke it (for example 403 by WFM policy) — that example is reported NOT RUN.
function deriveErrorRequest(code, method, endpoint) {
  if (code === 304) {
    if (endpoint === '/api/v1/deployments') return { headers: { 'If-None-Match': '{manifestEtag}' } };
    if (endpoint.includes('{bundleDigest}')) return { headers: { 'If-None-Match': '"{bundleDigest}"' } };
    if (endpoint.includes('{deploymentDigest}')) return { headers: { 'If-None-Match': '"{deploymentDigest}"' } };
    return null;
  }
  if (code === 406) return { headers: { Accept: 'text/plain' } };
  // The success response of this request has already unregistered the device.
  if (code === 404 && method === 'DELETE' && endpoint.startsWith('/api/v1/capabilities/')) return {};
  if (code === 404 && /\{(bundle|deployment)Digest\}/.test(endpoint)) {
    return { endpoint: endpoint.replace(/\{(bundle|deployment)Digest\}/, ZERO_DIGEST) };
  }
  if (code === 422) {
    if (endpoint.includes('/capabilities/')) {
      return {
        request_body: {
          properties: {
            id: '{deviceId}', vendor: 'Conformance Test Suite', modelNumber: 'CTS-1', serialNumber: 'SN-1',
            supportedRuntimes: ['oci'], supportedDeploymentTypes: ['__invalid_deployment_type__'],
          },
        },
      };
    }
    if (endpoint.endsWith('/status')) {
      return {
        request_body: {
          deploymentId: '{deploymentId}', adoptedManifestVersion: '{manifestVersion}',
          status: { state: '__invalid_state__' }, components: [],
        },
      };
    }
  }
  return null;
}

function derivePostmanValidations(item) {
  const validations = [];
  const scripts = (item.event || [])
    .filter((e) => e.listen === 'test')
    .flatMap((e) => e.script?.exec || [])
    .join('\n');

  // Content-Type header check: ...headers.get("Content-Type")...to.include("value")
  const ctMatch = scripts.match(/headers\.get\(["']Content-Type["']\)[^"']*["']([^"']+)["']\)/);
  if (ctMatch) {
    validations.push({ field: '_headers.content-type', operation: 'contains', value: ctMatch[1] });
  }

  // Top-level schema fields: extract simple string/number properties
  const schemaMatch = scripts.match(/const schema = (\{[\s\S]*?\})\s*\n\n/);
  if (schemaMatch) {
    try {
      const schema = JSON.parse(schemaMatch[1]);
      for (const [key, def] of Object.entries(schema.properties || {})) {
        if (!Array.isArray(def.type)) {
          if (def.type === 'string') validations.push({ field: key, operation: 'is_string' });
          else if (def.type === 'number') validations.push({ field: key, operation: 'is_number' });
        }
      }
    } catch (_) { /* large or complex schemas may not parse — skip */ }
  }

  return validations;
}

function postmanTestScript(item) {
  return (item.event || [])
    .filter((e) => e.listen === 'test')
    .flatMap((e) => (e.script && e.script.exec) || [])
    .join('\n');
}

// The status a request without saved examples expects, read from the two usual
// Postman assertions: to.have.status(N) and expect([N, M]).to.include(pm.response.code).
function postmanStatusesFromScript(item) {
  const script = postmanTestScript(item);
  const one = /to\.have\.status\((\d{3})\)/.exec(script);
  if (one) return [Number(one[1])];
  const several = /expect\(\[([\d\s,]+)\]\)\.to\.(?:include|contain)\(pm\.response\.code\)/.exec(script);
  if (several) return several[1].split(',').map((n) => Number(n.trim())).filter(Boolean);
  return [];
}

// Requirement IDs of a request: its "crIds" field, otherwise every ID written in
// its name or description — the description survives a Postman import and export.
function postmanRequirementIds(item, resp) {
  const explicit = resp.crIds || resp.crids || item.crIds || item.crids;
  if (explicit) return explicit;
  const description = item.request && item.request.description;
  const text = [item.name, typeof description === 'object' && description ? description.content : description].join(' ');
  return [...new Set(text.match(/MARGO-[A-Z]+-[A-Z]+-\d{3}/g) || [])];
}

function postmanHasAssertions(item) {
  return /pm\.(expect|test)\(/.test(postmanTestScript(item));
}

// One request item becomes one step per saved example (or a single step when
// it has none). Besides the standard Postman fields, an item — or one of its
// examples — may carry "crIds", "validations", "extract_context",
// "accepted_statuses" and "expected_status", written exactly as in a scenario file.
function convertPostmanItem(item) {
  const req = item.request;
  const url = req.url && typeof req.url === 'object' ? req.url : {};
  const endpoint = postmanPathToEndpoint(postmanRequestPath(req.url), url.variable);
  const method = (req.method || 'GET').toUpperCase();
  const rules = POSTMAN_ENDPOINT_RULES[`${method} ${endpoint}`] || {};
  const itemId = item.id || String(item.name || 'request').trim().toLowerCase().replace(/\s+/g, '_');

  const examples = item.response || [];
  // Several saved responses: an API description, not a ready request (see POSTMAN_ENDPOINT_RULES).
  const isApiDescription = examples.length > 1;

  let headers = {};
  for (const h of req.header || []) {
    if (!h.disabled) headers[h.key] = postmanVarsToPlaceholders(h.value);
  }
  let request_body = postmanRequestBody(req);
  if (isApiDescription && rules.order !== undefined) {
    headers = { ...(rules.headers || {}) };
    request_body = rules.request_body || null;
  }

  const scriptStatuses = postmanStatusesFromScript(item);
  const variants = examples.length
    ? examples.map((resp) => ({ resp, code: resp.expected_status ?? resp.code ?? 200 }))
    : [{ resp: {}, code: item.expected_status ?? scriptStatuses[0] ?? 200 }];
  const isSuccess = (code) => code >= 200 && code < 300;
  const successCodes = variants.map((v) => v.code).filter(isSuccess);
  // A request's success response runs before its error responses.
  variants.sort((x, y) => Number(isSuccess(y.code)) - Number(isSuccess(x.code)));

  return variants.map(({ resp, code }) => {
    const step = {
      id: resp.id || (isApiDescription ? `${itemId}-${code}` : itemId),
      name: isApiDescription ? `${item.name} — ${resp.name || resp.status || code}` : item.name,
      crIds: postmanRequirementIds(item, resp),
      method,
      endpoint,
      headers: { ...headers },
      ...(request_body !== null ? { request_body } : {}),
      expected_status: code,
      mtls: true,
      validations: resp.validations || item.validations || (isSuccess(code) ? derivePostmanValidations(item) : []),
      extract_context: isSuccess(code) ? { ...(rules.extract_context || {}), ...(item.extract_context || {}) } : {},
    };

    // Other statuses that also pass: the author's field, the list in the test
    // script, or — when the API documents several success codes — any of those.
    let accepted = resp.accepted_statuses || item.accepted_statuses;
    if (!accepted && !examples.length && scriptStatuses.length > 1) accepted = scriptStatuses;
    if (!accepted && isApiDescription && isSuccess(code) && successCodes.length > 1) accepted = successCodes;
    accepted = (accepted || []).filter((c) => c !== code);
    if (accepted.length) step.accepted_statuses = accepted;

    // A lone error example is the author's own negative request and is sent as
    // written. Only a request that documents several responses needs deriving.
    if (!isSuccess(code) && isApiDescription) {
      const change = deriveErrorRequest(code, method, endpoint);
      if (!change) {
        step.not_run_reason =
          `the CTT cannot make the WFM answer ${code} from this API description — it depends on the WFM's own state or policy`;
      } else {
        if (change.endpoint) step.endpoint = change.endpoint;
        if (change.headers) Object.assign(step.headers, change.headers);
        if (change.request_body) step.request_body = change.request_body;
      }
    }
    return step;
  }).map((step) => Object.assign(step, { _order: isApiDescription ? (rules.order ?? POSTMAN_UNKNOWN_ENDPOINT_ORDER) : null }));
}

function parsePostmanCollection(collection) {
  const steps = [];
  let itemsWithScripts = 0;
  // Folders are walked in order; every request in them becomes steps of the one scenario.
  (function walk(items) {
    for (const item of items || []) {
      if (Array.isArray(item.item)) {
        walk(item.item);
      } else if (item.request) {
        if (postmanHasAssertions(item) && !item.validations) itemsWithScripts++;
        steps.push(...convertPostmanItem(item));
      }
    }
  })(collection.item);

  // Requests run in collection order. Only a collection of API descriptions is
  // put in lifecycle order, because its order is the order of the OpenAPI file.
  if (steps.length && steps.every((s) => s._order !== null)) {
    steps.sort((x, y) => x._order - y._order);   // stable: keeps each request's own steps together
  }
  steps.forEach((s) => delete s._order);

  // Collection variables are the starting values of {name} placeholders.
  const initial_context = {};
  for (const v of collection.variable || []) {
    if (v && v.key && v.key !== 'baseUrl' && v.value !== undefined && v.value !== '' && !v.disabled) {
      initial_context[v.key] = v.value;
    }
  }

  if (itemsWithScripts > 0) {
    console.log(
      ` ℹ  ${itemsWithScripts} request(s) have Postman test scripts. Postman scripts are not executed here: each ` +
      'request is checked against the status of its saved example(s) and its "validations" field.'
    );
  }

  const info = collection.info || {};
  const description =
    (typeof info.description === 'object' ? info.description.content : info.description) ||
    collection._?.description ||
    'Converted from a Postman collection';

  return [
    {
      id: info._postman_id || collection._?.postman_id || 'postman-collection',
      name: info.name || 'Postman Collection',
      description,
      initial_context,
      steps,
    },
  ];
}

// ─────────────────────────────────────────────────────────────────────────────

const rawData = JSON.parse(fs.readFileSync(scenariosFile, 'utf8'));
const scenarios = isPostmanCollection(rawData) ? parsePostmanCollection(rawData) : rawData;
let context = {};
const results = [];
const scenarioResults = [];
// scenario id → reason: set when a precondition of the scenario was not met
// (poll.on_timeout "skip_scenario"); its remaining steps are reported NOT RUN.
const scenarioBlockers = new Map();

function regenerateCertificate() {
  const { execSync } = require('child_process');
  const tempDeviceId = `device-${Date.now()}-${Math.floor(Math.random() * 100000)}`;
  execSync(`openssl ecparam -name prime256v1 -genkey -noout -out "${privateKeyPath}"`);
  execSync(
    `openssl req -new -x509 -days 365 -key "${privateKeyPath}" -out "${deviceCertPath}"` +
      ` -subj "/C=IN/ST=GGN/L=Sector48/O=Margo/OU=Conformance/CN=${tempDeviceId}"`
  );
  privateKey = fs.readFileSync(privateKeyPath, 'utf8');
  deviceCertificate = fs.readFileSync(deviceCertPath, 'utf8');
  deviceCertificateBase64 = Buffer.from(deviceCertificate).toString('base64');
  keyid = computeKeyId(privateKey);
}

// Fallback values for context vars that are empty or not yet set.
// These are used in URL path segments to produce a valid (but non-existent) URL
// instead of a double-slash like /deployments// which triggers redirects.
// A well-formed fake ID ensures the WFM returns a proper 404 rather than 301.
const CONTEXT_FALLBACKS = {
  deviceId:        'wfm-core-device',
  deploymentId:    'deployment-none-00000000',
  deploymentDigest:'sha256:0000000000000000000000000000000000000000000000000000000000000000',
  bundleDigest:    'sha256:0000000000000000000000000000000000000000000000000000000000000000',
};

function substitute(value) {
  if (typeof value === 'string') {
    // A value that is exactly one placeholder keeps the context value's own
    // type — a number extracted from a response is sent back as a number
    // (e.g. adoptedManifestVersion), not as its string form.
    const whole = /^\{([^}]+)\}$/.exec(value);
    if (whole) {
      const raw = context[whole[1]];
      if (raw !== undefined && raw !== null && typeof raw !== 'string') return raw;
    }
    return value.replace(/\{([^}]+)\}/g, (_, key) => {
      const val = context[key];
      if (val !== undefined && val !== null && val !== '') return String(val);
      return CONTEXT_FALLBACKS[key] ?? '';
    });
  }
  if (Array.isArray(value)) return value.map(substitute);
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.entries(value).map(([k, v]) => [k, substitute(v)]));
  }
  return value;
}

function getField(source, field) {
  if (field === '_body') return source._body;
  const parts = field.split('.');
  let current = source;
  let inHeaders = false;
  for (const part of parts) {
    if (current == null) return undefined;
    if (part === '_yaml') { current = parseYaml(current._body); continue; }
    if (part === '_headers') { current = current._headers; inHeaders = true; continue; }
    if (inHeaders) {
      // Node.js lowercases all response header names; do case-insensitive lookup
      // so the JSON can use conventional capitalization like "ETag" or "Content-Type".
      const lower = part.toLowerCase();
      const key = Object.keys(current || {}).find((k) => k.toLowerCase() === lower);
      current = current ? current[key ?? part] : undefined;
      continue;
    }
    if (/^\d+$/.test(part)) { current = current[Number(part)]; continue; }
    current = current[part];
  }
  return current;
}

// The response body read as YAML, e.g. "_yaml.spec.applicationId" for an
// ApplicationDeployment; undefined when the body is not a YAML mapping.
function parseYaml(text) {
  try {
    const doc = yaml.load(String(text ?? ''));
    return doc && typeof doc === 'object' ? doc : undefined;
  } catch {
    return undefined;
  }
}

// Every value a field path reaches, where "*" means each item of a list or
// each value of a map: "_yaml.spec.parameters.*.targets.*" gives every target.
// Parts that are missing give nothing, so the result can be [].
function getAll(source, field) {
  let values = [source];
  for (const part of field.split('.')) {
    const next = [];
    for (const v of values) {
      if (v == null || typeof v !== 'object') continue;
      if (part === '_yaml') { const doc = parseYaml(v._body); if (doc) next.push(doc); }
      else if (part === '*') next.push(...Object.values(v));
      else if (part === '~') next.push(...Object.keys(v));
      else if (part.endsWith('*')) next.push(...Object.keys(v).filter((k) => k.startsWith(part.slice(0, -1))).map((k) => v[k]));
      else if (v[part] !== undefined) next.push(v[part]);
    }
    values = next;
  }
  return values;
}

// Signs the request following RFC 9421 HTTP Message Signatures.
// Components signed: @method, @target-uri, @authority (always) + content-digest (when body present).
// @authority is required by the WFM verifier (shared-lib/crypto verifier.go WithComponents).
// Content-Digest is computed and stored in headers before this function is called.
function signRequest(method, url, headers, bodyText) {
  const parsedUrl = new URL(url);
  const authority = parsedUrl.host; // hostname:port

  const components = ['@method', '@target-uri', '@authority'];
  const lines = [
    `"@method": ${method.toUpperCase()}`,
    `"@target-uri": ${url}`,
    `"@authority": ${authority}`,
  ];

  // Include content-digest in signature only when it has a non-empty value.
  if (bodyText && headers['Content-Digest']) {
    components.push('content-digest');
    lines.push(`"content-digest": ${headers['Content-Digest']}`);
  }

  const created = Math.floor(Date.now() / 1000);
  const signatureParams =
    `(${components.map((c) => `"${c}"`).join(' ')});created=${created};keyid="${keyid}"`;
  lines.push(`"@signature-params": ${signatureParams}`);

  // Use ieee-p1363 dsaEncoding so ECDSA signatures are emitted as raw r||s (64 bytes for P-256)
  // rather than DER/ASN.1. The Go verifier (dsig.UnpackECDSASignature) checks len == keySize*2
  // and rejects DER-encoded signatures.
  const signatureBytes = crypto.sign('sha256', Buffer.from(lines.join('\n')), {
    key: privateKey,
    dsaEncoding: 'ieee-p1363',
  });

  headers['Signature-Input'] = `sig1=${signatureParams}`;
  headers.Signature = `sig1=:${signatureBytes.toString('base64')}:`;
}

// Prepares Content-Digest for any request that carries a body.
// If the step has already set Content-Digest (even to "") in its headers, that value is
// preserved so negative tests can exercise the empty-digest path.
function prepareContentDigest(headers, bodyText) {
  if (!bodyText) return;
  if (Object.prototype.hasOwnProperty.call(headers, 'Content-Digest')) return;
  const digest = crypto.createHash('sha256').update(bodyText).digest('base64');
  headers['Content-Digest'] = `sha-256=:${digest}:`;
}

// What the mTLS connection itself shows, read as "_tls.<name>" in validations:
// negotiated protocol, HTTP version, port, and the WFM's SVID (SPIFFE ID, key,
// signature algorithm). sameWfmId: the WFM's wfm-id is the one in the CTT's SVID.
// client: the same details for the SVID the CTT presented. lastWfmKey keeps the
// WFM's key details for step.applies_if_wfm_key.
let lastWfmKey = null;
function tlsDetails(res, port, mtls) {
  const socket = res.socket;
  const peer = socket.getPeerX509Certificate();
  const wfmIdOf = (id) => (/\/margo\/wfm\/([^/]*)/.exec(id || '') || [])[1];
  const peerSpiffeId = peer ? spiffeIdOf(peer.subjectAltName) : null;
  return {
    protocol: socket.getProtocol(),
    httpVersion: res.httpVersion,
    port: Number(port),
    authorized: socket.authorized === true,
    peerSpiffeId,
    sameWfmId: !!peerSpiffeId && wfmIdOf(peerSpiffeId) === wfmIdOf(ownSpiffeId),
    ...(peer ? (lastWfmKey = svidKey(peer.toString())) : {}),
    client: mtls.cert ? svidKey(mtls.cert) : undefined,
  };
}

// HTTP Content-Encoding (gzip, br, deflate) is removed before any check: Margo
// digests and ETags refer to the decoded body (MGMT-056). The WFM only
// compresses when a step sends Accept-Encoding. A body that does not decode is
// replaced by an error text (a client could not read it either), so its digest
// check fails and the report shows why.
function decodeContent(body, encoding) {
  const zlib = require('zlib');
  const decode = { gzip: zlib.gunzipSync, 'x-gzip': zlib.gunzipSync, br: zlib.brotliDecompressSync, deflate: zlib.inflateSync };
  try {
    return String(encoding || '').split(',').map((e) => e.trim().toLowerCase()).filter(Boolean).reverse()
      .reduce((buf, e) => (decode[e] ? decode[e](buf) : buf), body);
  } catch (err) {
    return Buffer.from(`<response body could not be decoded as Content-Encoding "${encoding}": ${err.message}>`);
  }
}

// step.manifest_history (MGMT-035, across runs): like a real WFM client, the CTT
// keeps the last manifestVersion and ETag it saw per WFM URL and client SPIFFE
// ID, in .manifest-history.json in the cert folder. When the manifest has
// changed (another ETag), its manifestVersion must be strictly greater.
const manifestHistoryPath = path.join(certDir, '.manifest-history.json');
function manifestHistory(response, source) {
  if (response.status !== 200 || typeof source.manifestVersion !== 'number') return {};
  let all = {};
  try { all = JSON.parse(fs.readFileSync(manifestHistoryPath, 'utf8')); } catch {}
  const key = `${miafUrl} ${ownSpiffeId}`;
  const prev = all[key];
  const cur = { manifestVersion: source.manifestVersion, etag: response.headers.etag || '', seen: new Date().toISOString() };
  all[key] = cur;
  try { fs.writeFileSync(manifestHistoryPath, JSON.stringify(all, null, 2) + '\n'); } catch {}
  const again = 'change the deployment assigned to the CTT\'s client and run the group again';
  if (!prev) return { notRun: `first manifest seen from this WFM for this client; its manifestVersion is stored now — ${again}` };
  if (prev.etag === cur.etag) return { notRun: `the manifest has not changed since ${prev.seen} (same ETag) — ${again}` };
  if (cur.manifestVersion > prev.manifestVersion) return {};
  return { failure: `manifestVersion ${cur.manifestVersion} is not greater than ${prev.manifestVersion} of the previous manifest (ETag ${prev.etag}, seen ${prev.seen})` };
}

// step.problem_types_seen (MGMT-106): every problem details `type` the WFM
// returns during the run is recorded here, except about:blank and the Margo
// catalogue types (docs.margo.org/specification/problem-types). What is left
// is vendor-defined, and must be an absolute URI on the supplier's own domain,
// outside the namespace the Margo specification reserves for itself.
const MARGO_PROBLEM_TYPES = new Set([
  'deployment-not-found', 'device-not-found', 'discovery-document-not-found', 'gateway-not-found',
  'invalid-bundle', 'invalid-request', 'not-authorized', 'semantic-error',
  'server-cannot-generate-response', 'spiffe-bundle-not-found',
].map((name) => `https://docs.margo.org/specification/problem-types#${name}`));
const vendorProblemTypesSeen = new Map(); // type -> first response that carried it
function recordProblemType(method, urlPath, res, body) {
  if (!/application\/problem\+json/i.test(res.headers['content-type'] || '')) return;
  let type;
  try { type = JSON.parse(body.toString('utf8')).type; } catch { return; }
  if (typeof type !== 'string' || type === 'about:blank' || MARGO_PROBLEM_TYPES.has(type)) return;
  if (!vendorProblemTypesSeen.has(type)) vendorProblemTypesSeen.set(type, `${method} ${urlPath} -> ${res.statusCode}`);
}
function vendorProblemTypes() {
  if (!vendorProblemTypesSeen.size) {
    return { notRun: 'the WFM returned no vendor-defined problem type during this run (only about:blank or Margo catalogue types)' };
  }
  const bad = [];
  for (const [type, where] of vendorProblemTypesSeen) {
    let url = null;
    try { url = new URL(type); } catch {}
    const reason = /^https?:\/\/docs\.margo\.org\/specification\/problem-types/i.test(type)
      ? 'is in the Margo problem-types namespace, which is reserved for the specification, but is not a catalogue type'
      : !url || !/^https?:$/.test(url.protocol) || !url.hostname ? 'is not an absolute http(s) URI on the supplier\'s own domain'
      : /(^|\.)margo\.org$/i.test(url.hostname) ? 'is on margo.org, not on the supplier\'s own domain'
      : '';
    if (reason) bad.push(`problem type "${type}" (first seen on ${where}) ${reason}`);
  }
  return bad.length ? { failure: bad.join('; ') } : {};
}

// step.transient_seen = { status, check } (MGMT-006/007/008/009/017/018/021):
// the CTT cannot cause a 429, 500 or 503 on purpose, so every one the WFM
// returns during the run is recorded here. Retry semantics table (Management
// Interface API requirements): 429 and 503 need retryable true, backoffStrategy
// exponential and a Retry-After header (REQUIRED); 500 needs the same two fields
// and Retry-After is RECOMMENDED. check "retry" judges the two body fields,
// check "retry_after" the header (delay-seconds or HTTP-date, RFC 9110).
const transientSeen = new Map(); // status -> [{ where, retryable, backoffStrategy, retryAfter }]
function recordTransient(method, urlPath, res, body) {
  if (![429, 500, 503].includes(res.statusCode)) return;
  let problem = {};
  try { problem = JSON.parse(body.toString('utf8')) || {}; } catch {}
  const list = transientSeen.get(res.statusCode) || [];
  list.push({
    where: `${method} ${urlPath} -> ${res.statusCode}`,
    retryable: problem.retryable,
    backoffStrategy: problem.backoffStrategy,
    retryAfter: res.headers['retry-after'],
  });
  transientSeen.set(res.statusCode, list);
}
function transientResponses({ status, check }) {
  const seen = transientSeen.get(status) || [];
  if (!seen.length) {
    return { notRun: `the WFM returned no ${status} response during this run (the CTT cannot cause one on purpose)` };
  }
  const bad = [];
  for (const r of seen) {
    if (check === 'retry_after') {
      const v = r.retryAfter === undefined ? undefined : String(r.retryAfter).trim();
      if (v === undefined) bad.push(`${r.where} has no Retry-After header`);
      else if (!/^\d+$/.test(v) && Number.isNaN(Date.parse(v))) {
        bad.push(`${r.where} has Retry-After "${v}", which is neither delay-seconds nor an HTTP-date`);
      }
    } else {
      const wrong = [];
      const shown = (v) => (v === undefined ? 'missing' : JSON.stringify(v));
      if (r.retryable !== true) wrong.push(`retryable ${shown(r.retryable)} (expected true)`);
      if (r.backoffStrategy !== 'exponential') wrong.push(`backoffStrategy ${shown(r.backoffStrategy)} (expected "exponential")`);
      if (wrong.length) bad.push(`${r.where} has ${wrong.join(' and ')}`);
    }
  }
  if (!bad.length) return {};
  const more = bad.length > 3 ? `; and ${bad.length - 3} more ${status} response(s) like these` : '';
  return { failure: bad.slice(0, 3).join('; ') + more };
}

// Key type and signature algorithm of an SVID. Only the entry for its own key
// type is set (ec, eddsa or rsa), so a step about RSA keys can use
// applies_if "_tls.rsa"; rsaSignature is set when the CA signed it with RSA.
const svidKeyCache = new Map();
function svidKey(pem) {
  if (svidKeyCache.has(pem)) return svidKeyCache.get(pem);
  const key = new crypto.X509Certificate(pem).publicKey;
  const details = key.asymmetricKeyDetails || {};
  let sigAlg = '';
  try {
    const text = execFileSync('openssl', ['x509', '-noout', '-text'], { input: pem, encoding: 'utf8' });
    sigAlg = [/Signature Algorithm: (\S+)/.exec(text), /Hash Algorithm: (\S+)/.exec(text)]
      .filter(Boolean).map((m) => m[1]).join(' ');
  } catch {}
  const out = { sigAlg };
  if (key.asymmetricKeyType === 'ec') out.ec = { curve: details.namedCurve };
  if (/^ed/.test(key.asymmetricKeyType)) out.eddsa = { type: key.asymmetricKeyType };
  if (/^rsa/.test(key.asymmetricKeyType)) out.rsa = { bits: details.modulusLength };
  if (/rsa/i.test(sigAlg)) out.rsaSignature = sigAlg;
  // ECDSA P-256 with SHA-256, the algorithm every MIAF component must implement
  if (out.ec && out.ec.curve === 'prime256v1' && /ecdsa-with-SHA256/i.test(sigAlg)) out.p256sha256 = true;
  svidKeyCache.set(pem, out);
  return out;
}

// `mtls` is optional: { cert, key, ca } to present a client certificate for MIAF's
// mutual-TLS handshake. Omitted for every existing (RFC 9421 / server-TLS-only)
// call site — this only changes behavior for callers that opt in.
function request(method, url, headers, bodyText, mtls) {
  return new Promise((resolve) => {
    const parsedUrl = new URL(url);
    const options = {
      method,
      hostname: parsedUrl.hostname,
      port: parsedUrl.port || 443,
      path: parsedUrl.pathname + parsedUrl.search,
      headers,
      ca: (mtls && mtls.ca) || caCertificate,
      rejectUnauthorized: !!(mtls && mtls.ca),
      // X.509-SVIDs carry only a SPIFFE URI SAN, never a DNS/IP SAN, so the
      // server is identified by its SPIFFE ID instead of its hostname, on top
      // of the CA chain verification.
      ...(mtls && mtls.ca ? { checkServerIdentity: (_host, cert) => recognizeWfm(cert) } : {}),
      timeout: 30000,
    };
    if (mtls) {
      options.cert = mtls.cert;
      options.key = mtls.key;
      // A full handshake per step, never a resumed TLS session: the WFM then
      // validates the SVID on every connection, and the WFM's own SVID is
      // readable for the _tls checks (Node gives no peer certificate on resume).
      options.agent = false;
    }
    if (mtls && mtls.maxVersion) {
      // step.tls_max_version: offer only protocol versions up to this one, e.g.
      // "TLSv1.1" to check that the WFM refuses anything older than TLS 1.2.
      // step.tls_ciphers: offer only these cipher suites (e.g. the NULL and
      // anonymous suites RFC 9325 forbids for TLS 1.2).
      Object.assign(options, { minVersion: 'TLSv1', maxVersion: mtls.maxVersion, ciphers: mtls.ciphers || 'DEFAULT@SECLEVEL=0' });
    }
    // step.tls_sigalgs: offer only these signature algorithms (e.g. RSA PKCS#1
    // v1.5 only, to check that an RSA-keyed WFM signs the handshake with PSS).
    if (mtls && mtls.sigalgs) options.sigalgs = mtls.sigalgs;
    if (mtls && mtls.omitAnchor) {
      delete options.ca;
      delete options.checkServerIdentity;
      options.rejectUnauthorized = false;
    }
    // step.plain_http: the same host and port without TLS (must not be served).
    const plain = !!(mtls && mtls.plainHttp);

    const req = (plain ? require('http') : https).request(options, (res) => {
      const chunks = [];
      const tls = mtls && !plain ? tlsDetails(res, options.port, mtls) : undefined;
      if (tls && mtls.omitAnchor) tls.authorized = true; // checked by wfmChainError
      res.on('data', (chunk) => chunks.push(chunk));
      res.on('end', () => {
        const rawBody = decodeContent(Buffer.concat(chunks), res.headers['content-encoding']);
        recordProblemType(method, parsedUrl.pathname, res, rawBody);
        recordTransient(method, parsedUrl.pathname, res, rawBody);
        resolve({ status: res.statusCode, headers: res.headers, body: rawBody.toString('utf8'), rawBody, tls });
      });
    });

    // Destroys the socket before the request is written when the WFM's chain fails.
    if (mtls && mtls.omitAnchor) {
      req.on('socket', (socket) => socket.prependOnceListener('secureConnect', () => {
        const err = wfmChainError(socket, mtls.ca);
        if (err) socket.destroy(new Error(err));
      }));
    }
    req.on('timeout', () => {
      req.destroy(new Error('request timed out after 30s'));
    });
    req.on('error', (err) => {
      resolve({ status: 0, headers: {}, body: '', transportError: err.message });
    });

    if (bodyText) req.write(bodyText);
    req.end();
  });
}

// ─────────────────────────────────────────────────────────────────────────────
// --curl debug mode
// ─────────────────────────────────────────────────────────────────────────────

// Parses: --curl <METHOD> <endpoint> --base-url <url> --cert-dir <dir>
//         [--body <json>] [--header "Name: value"]... [--unsigned]
function parseCurlArgs(argv) {
  const out = { method: argv[0], endpoint: argv[1], headers: {}, unsigned: false };
  for (let i = 2; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--base-url') out.baseUrl = argv[++i];
    else if (a === '--cert-dir') out.certDir = argv[++i];
    else if (a === '--body') out.body = argv[++i];
    else if (a === '--header') {
      const [name, ...rest] = (argv[++i] || '').split(':');
      if (name) out.headers[name.trim()] = rest.join(':').trim();
    } else if (a === '--unsigned') out.unsigned = true;
  }
  return out;
}

// Prints a curl command equivalent to the request this process is about to make,
// then makes that exact request and prints the raw response — signing it with
// the SAME signRequest()/prepareContentDigest() the scenario runner uses, so what
// you see here always matches real runner behaviour (no second signing path to
// keep in sync). Returns true if the request failed at the transport level.
async function runCurlMode(args) {
  const url = `${baseUrl}${args.endpoint}`;
  const headers = { ...args.headers };
  let bodyText = '';
  if (args.body !== undefined) {
    // Reuse injectCertificate's "./certs/device-cert.pem" marker when the body is
    // valid JSON; an intentionally-malformed body (negative testing) is sent as-is.
    try {
      const parsed = injectCertificate(JSON.parse(args.body), {});
      bodyText = JSON.stringify(parsed);
    } catch {
      bodyText = args.body;
    }
    headers['Content-Type'] = headers['Content-Type'] || 'application/json';
  }

  if (bodyText) prepareContentDigest(headers, bodyText);
  if (!args.unsigned) signRequest(args.method, url, headers, bodyText);

  const quote = (s) => `'${String(s).replace(/'/g, `'"'"'`)}'`;
  const curlLines = [`curl -sS -k -i -X ${args.method.toUpperCase()} ${quote(url)}`];
  for (const [k, v] of Object.entries(headers)) curlLines.push(`  -H ${quote(`${k}: ${v}`)}`);
  if (bodyText) curlLines.push(`  --data ${quote(bodyText)}`);
  console.log('\n── Equivalent curl command ──────────────────────────────────');
  console.log(curlLines.join(' \\\n'));

  console.log('\n── Sending request ──────────────────────────────────────────');
  const response = await request(args.method.toUpperCase(), url, headers, bodyText);
  if (response.transportError) {
    console.log(`✗ transport error: ${response.transportError}`);
    return true;
  }
  console.log(`HTTP ${response.status}`);
  for (const [k, v] of Object.entries(response.headers)) console.log(`${k}: ${v}`);
  console.log('');
  try {
    console.log(JSON.stringify(JSON.parse(response.body), null, 2));
  } catch {
    console.log(response.body);
  }
  console.log('');
  return false;
}

// Plain unauthenticated GET — no client cert, no signing. Used only by
// fetchTrustBundleMode below, which by design runs before any identity is
// loaded (MIS's discovery/bundle endpoints don't need one).
function simpleGet(url) {
  return new Promise((resolve) => {
    const u = new URL(url);
    const req = https.request(
      {
        method: 'GET',
        hostname: u.hostname,
        port: u.port || 443,
        path: u.pathname + u.search,
        headers: { Accept: 'application/json' },
        // rejectUnauthorized: false intentional here — simpleGet is only used
        // for the --fetch-trust-bundle setup command against MIS, where the MIS
        // HTTPS CA is not yet available to the caller.
        rejectUnauthorized: false,
        timeout: 15000,
      },
      (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => resolve({ status: res.statusCode, body: Buffer.concat(chunks).toString('utf8') }));
      }
    );
    req.on('timeout', () => req.destroy(new Error('request timed out after 15s')));
    req.on('error', (err) => resolve({ status: 0, body: '', transportError: err.message }));
    req.end();
  });
}

// Base64 DER (as carried in a JWK's "x5c") -> PEM.
function derToPem(b64der) {
  const lines = b64der.match(/.{1,64}/g).join('\n');
  return `-----BEGIN CERTIFICATE-----\n${lines}\n-----END CERTIFICATE-----`;
}

// The MIAF "fetch the trust bundle once, at suite startup" step (Part 5.3
// Phase 2 / Part 7.1-B of conformance-flows-and-miaf-migration.md): discovery
// doc -> trust bundle -> write out the X.509 anchors as a CA PEM file that a
// later `svid-ca.pem` in a cert dir can just be a copy of. Deliberately a
// standalone one-shot command, not a scenario step — this is setup, run once,
// not repeated per test case.
async function fetchTrustBundleMode(argv) {
  const [misBaseUrl, outCaPath] = argv;
  if (!misBaseUrl || !outCaPath) {
    console.error('Usage: node run_wfm_scenarios.js --fetch-trust-bundle <mis-base-url> <output-ca.pem>');
    return false;
  }

  const discoveryUrl = `${misBaseUrl.replace(/\/+$/, '')}/.well-known/margo`;
  console.log(`Fetching discovery document: ${discoveryUrl}`);
  const discoveryResp = await simpleGet(discoveryUrl);
  if (discoveryResp.status !== 200) {
    console.error(`✗ discovery fetch failed: HTTP ${discoveryResp.status} ${discoveryResp.transportError || ''}`.trim());
    return false;
  }
  let discovery;
  try {
    discovery = JSON.parse(discoveryResp.body);
  } catch (err) {
    console.error(`✗ discovery document is not valid JSON: ${err.message}`);
    return false;
  }
  const { trustDomain, trustBundleUri } = discovery;
  if (!trustDomain || !trustBundleUri) {
    console.error(`✗ discovery document missing trustDomain/trustBundleUri: ${discoveryResp.body}`);
    return false;
  }
  if (!/^https:\/\//i.test(trustBundleUri)) {
    console.error(`✗ trustBundleUri MUST be https per MIAF spec, got: ${trustBundleUri}`);
    return false;
  }
  console.log(`  trustDomain:    ${trustDomain}`);
  console.log(`  trustBundleUri: ${trustBundleUri}`);

  console.log(`Fetching trust bundle: ${trustBundleUri}`);
  const bundleResp = await simpleGet(trustBundleUri);
  if (bundleResp.status !== 200) {
    console.error(`✗ trust bundle fetch failed: HTTP ${bundleResp.status} ${bundleResp.transportError || ''}`.trim());
    return false;
  }
  let bundle;
  try {
    bundle = JSON.parse(bundleResp.body);
  } catch (err) {
    console.error(`✗ trust bundle is not valid JSON: ${err.message}`);
    return false;
  }

  // Fail closed on zero anchors — required by the MIAF spec (Part 5.3, step 6).
  const anchors = (bundle.keys || []).filter(
    (k) => k.use === 'x509-svid' && Array.isArray(k.x5c) && k.x5c.length > 0
  );
  if (anchors.length === 0) {
    console.error('✗ trust bundle has zero x509-svid anchors — refusing to write a CA file (fail closed per MIAF spec)');
    return false;
  }

  const pem = anchors.map((k) => k.x5c.map(derToPem).join('\n')).join('\n');
  fs.writeFileSync(outCaPath, pem);
  console.log(`✓ wrote ${anchors.length} trust anchor(s) to ${outCaPath}`);
  console.log(`✓ trust domain: ${trustDomain}`);
  if (bundle.spiffe_sequence !== undefined) console.log(`  spiffe_sequence: ${bundle.spiffe_sequence}`);
  if (bundle.spiffe_refresh_hint !== undefined) console.log(`  spiffe_refresh_hint: ${bundle.spiffe_refresh_hint}`);
  return true;
}

// validate() is the runner's whole pass/fail rule engine: every single
// assertion in every scenario JSON file (an { field, operation, value } entry
// under a step's "validations" array) ends up as exactly one call here.
//
// Contract: return '' (empty string) when the check PASSES, or a short,
// human-readable failure message string when it FAILS. runStep() collects
// these messages and prints/reports whichever ones came back non-empty — so
// the return value doubles as both a boolean (falsy = pass) and the report
// text, which is why every branch below ends in a ternary rather than
// throwing or logging directly.
//
// `responseSource` is the parsed HTTP response for this step (body fields
// merged with `_headers`/`_body` for header/raw-body checks — see
// performHTTPStep/performOrasStep). `validation.field` is a dot-path into it
// (e.g. "bundle.digest" or "_headers.etag"), resolved via getField(); it may
// be absent for the "operation"-only semantic checks near the bottom of this
// switch (those inspect the whole response, not one field).
//
// Most `case` blocks are a single spec rule from the Margo Management
// Interface API (MI-xxx) or Application Registry (AR-xxx) requirements — the
// comment on each one names which requirement it's checking and why the
// check is shaped the way it is. Generic checks (exists/is_string/equals/...)
// are reusable building blocks any scenario step can combine; the named
// semantic ones (etag_is_body_digest, bundle_null_when_no_deployments, ...)
// encode a specific multi-field spec rule that a single field/value pair
// can't express on its own.
//
// To add a new kind of assertion: add a case here, then reference its
// operation name from any scenario JSON's "validations" array — no other
// code needs to change, since runStep() already loops over "validations" and
// calls this function generically for each entry.
// The exact bytes of a response body — digests are computed over these, never
// over a re-encoded string (a bundle archive is binary).
function exactBody(responseSource) {
  return responseSource._rawBody ?? Buffer.from(responseSource._body ?? '', 'utf8');
}

function validate(responseSource, validation) {
  // Field-less validations (the bundle_* semantic checks below) carry no `field`.
  const actual =
    validation.field == null ? undefined : getField(responseSource, validation.field);
  const expected = substitute(validation.value);

  switch (validation.operation) {
    case 'exists':
      return actual !== undefined && actual !== null ? '' : `${validation.field} is missing`;
    case 'is_string':
      return typeof actual === 'string' ? '' : `${validation.field} is not a string`;
    case 'is_number':
      return typeof actual === 'number' ? '' : `${validation.field} is not a number`;
    case 'is_array':
      return Array.isArray(actual) ? '' : `${validation.field} is not an array`;
    case 'is_object':
      return actual !== null && typeof actual === 'object' && !Array.isArray(actual)
        ? ''
        : `${validation.field} is not an object`;
    case 'gte':
      return Number(actual) >= Number(expected) ? '' : `${validation.field} expected >= ${expected}, got ${actual}`;
    case 'not_empty':
      return actual !== undefined && actual !== null && String(actual).length > 0
        ? ''
        : `${validation.field} is empty`;
    case 'equals':
      return actual === expected
        ? ''
        : `${validation.field} expected ${JSON.stringify(expected)}, got ${JSON.stringify(actual)}`;
    case 'contains':
      return String(actual ?? '').includes(String(expected))
        ? ''
        : `${validation.field} does not contain ${JSON.stringify(expected)}`;
    case 'array_length_gte':
      return Array.isArray(actual) && actual.length >= Number(expected)
        ? ''
        : `${validation.field} expected length >= ${expected}, got ${Array.isArray(actual) ? actual.length : typeof actual}`;
    case 'array_length_equals':
      return Array.isArray(actual) && actual.length === Number(expected)
        ? ''
        : `${validation.field} expected length === ${expected}, got ${Array.isArray(actual) ? actual.length : typeof actual}`;
    case 'one_of':
      return Array.isArray(expected) && expected.includes(actual)
        ? ''
        : `${validation.field} expected one of ${JSON.stringify(expected)}, got ${JSON.stringify(actual)}`;
    case 'matches_regex':
      // Uses the raw pattern, not the {context}-substituted `expected` — a
      // regex quantifier like {64} would otherwise be mistaken for a
      // context-variable placeholder by substitute() and silently stripped.
      return new RegExp(validation.value).test(String(actual ?? ''))
        ? ''
        : `${validation.field} value ${JSON.stringify(actual)} does not match pattern ${validation.value}`;
    case 'greater_than':
      return Number(actual) > Number(expected)
        ? ''
        : `${validation.field} expected > ${expected}, got ${actual}`;
    case 'not_contains':
      // Passes when the value is absent or does not include the substring.
      return !String(actual ?? '').includes(String(expected))
        ? ''
        : `${validation.field} must not contain ${JSON.stringify(expected)} (got ${JSON.stringify(actual)})`;
    case 'each_has_keys': {
      // Every object the path reaches ("*" = each item) has all keys in `value`.
      const missing = getAll(responseSource, validation.field)
        .map((obj, i) => [i + 1, validation.value.filter((k) => obj == null || obj[k] == null)])
        .filter(([, keys]) => keys.length)
        .map(([n, keys]) => `#${n} has no ${keys.join(', ')}`);
      return missing.length ? `${validation.field}: ${missing.join('; ')}` : '';
    }
    case 'each_is_object': {
      const bad = getAll(responseSource, validation.field).filter((v) => v === null || typeof v !== 'object' || Array.isArray(v));
      return bad.length ? `${validation.field}: ${bad.map((v) => JSON.stringify(v)).join(', ')} is not an object` : '';
    }
    case 'each_matches_regex': {
      // Every value the path reaches ("*" = each item) matches the pattern.
      const bad = getAll(responseSource, validation.field).filter((v) => !new RegExp(validation.value).test(String(v)));
      return bad.length ? `${validation.field}: ${bad.map((v) => JSON.stringify(v)).join(', ')} does not match ${validation.value}` : '';
    }
    case 'etag_is_body_digest': {
      // MI-015: the State Manifest ETag MUST be a strong validator computed as
      // sha256 of the exact serialized JSON response body.
      const rawEtag = getField(responseSource, '_headers.etag');
      if (rawEtag == null) return 'ETag header is missing';
      const bodyDigest = 'sha256:' + crypto.createHash('sha256').update(exactBody(responseSource)).digest('hex');
      const normalised = String(rawEtag).replace(/^W\//, '').replace(/^"|"$/g, '');
      return normalised === bodyDigest
        ? ''
        : `ETag ${JSON.stringify(rawEtag)} is not sha256 of the response body (expected ${bodyDigest}) (MI-015)`;
    }
    case 'body_sha256_equals': {
      // MI-025: the deployment/bundle digest advertised in the desired-state
      // manifest MUST be sha256 of the exact bytes served at the content-addressed
      // URL. `validation.value` is the expected digest (usually a {context} var
      // such as {deploymentDigest}); compared hex-to-hex, ignoring an optional
      // "sha256:" prefix on either side.
      const actualHex = crypto.createHash('sha256').update(exactBody(responseSource)).digest('hex');
      const expectedHex = String(expected ?? '').replace(/^sha256:/, '').toLowerCase();
      if (!expectedHex) return `${validation.field ?? 'digest'} expected value is empty`;
      return actualHex === expectedHex
        ? ''
        : `served body sha256 (${actualHex}) does not match the manifest digest (${expectedHex}) (MI-025)`;
    }
    case 'manifest_urls_are_content_addressed': {
      // rc.3 State Manifest: bundle.url is /api/v1/bundles/{bundle.digest} and
      // each deployments[].url is /api/v1/deployments/{deploymentId}/{digest}.
      const problems = [];
      const bundle = responseSource.bundle;
      if (bundle && bundle.url !== `/api/v1/bundles/${bundle.digest}`) {
        problems.push(`bundle.url is ${JSON.stringify(bundle.url)}, expected "/api/v1/bundles/${bundle.digest}"`);
      }
      (responseSource.deployments || []).forEach((ref, i) => {
        const wanted = `/api/v1/deployments/${ref.deploymentId}/${ref.digest}`;
        if (ref.url !== wanted) problems.push(`deployments[${i}].url is ${JSON.stringify(ref.url)}, expected "${wanted}"`);
      });
      return problems.join(' | ');
    }
    case 'has_application_description_layer': {
      // AR-002 (the one part every package MUST have, regardless of vendor):
      // a layer with the fixed Application Description media type MUST exist.
      // Ref-agnostic — doesn't need to know the vendor's file name.
      const layers = getField(responseSource, 'layers') || [];
      const found = layers.some((l) => l.mediaType === 'application/vnd.margo.app.description.v1+yaml');
      return found
        ? ''
        : 'no layer has mediaType "application/vnd.margo.app.description.v1+yaml" for the Application Description';
    }
    case 'layer_media_types_are_margo_specific': {
      // AR-004/011: every layer a package DOES ship MUST carry a Margo-specific
      // vendor media type, never a generic one (application/octet-stream etc.).
      // Ref-agnostic by design — doesn't assume which resource files a given
      // vendor's package includes or what they're named, only that whatever is
      // present is correctly typed.
      const layers = getField(responseSource, 'layers') || [];
      const generic = layers
        .filter((l) => !String(l.mediaType || '').startsWith('application/vnd.margo.app.'))
        .map((l) => `${(l.annotations && l.annotations['org.opencontainers.image.title']) || l.digest}: "${l.mediaType}"`);
      return generic.length === 0
        ? ''
        : `layer(s) with a non-Margo-specific mediaType: ${generic.join(', ')}`;
    }
    case 'bundle_null_iff_no_deployments':
    case 'bundle_null_when_no_deployments': {
      // MI-009: when there are zero deployments the `bundle` field MUST be
      // present with the value null (not omitted). JSON.parse keeps the key, so
      // `bundle === null` is true only for an explicit null; `undefined` (the
      // field absent) fails the check as it should.
      const deployments = getField(responseSource, 'deployments');
      const bundle = getField(responseSource, 'bundle');
      if (Array.isArray(deployments) && deployments.length === 0) {
        return bundle === null
          ? ''
          : 'bundle must be present and null when the deployments array is empty (MI-009)';
      }
      // With deployments there must be a bundle to fetch (an archive is never empty, MI-033).
      if (validation.operation === 'bundle_null_iff_no_deployments' && Array.isArray(deployments)) {
        return bundle && typeof bundle === 'object' && bundle.digest
          ? ''
          : `bundle must describe the archive when there are deployments (${deployments.length}), got ${JSON.stringify(bundle)}`;
      }
      return '';
    }
    case 'bundle_contains_exactly_deployments': {
      // MI-024: the bundle archive holds exactly the YAML files the manifest's
      // deployments[] refer to — compared by sha256 of each file in the tar.gz.
      const wanted = (Array.isArray(expected) ? expected : []).map((d) => (d && d.digest) || d).filter(Boolean).sort();
      if (!wanted.length) return 'no deployments[] from the manifest to compare with (value must be the saved deployments array)';
      let tar;
      try {
        tar = require('zlib').gunzipSync(exactBody(responseSource));
      } catch (e) {
        return `bundle is not a gzip archive: ${e.message}`;
      }
      const found = [];
      for (let off = 0; off + 512 <= tar.length;) {
        const header = tar.subarray(off, off + 512);
        if (header.every((b) => b === 0)) break;
        const size = parseInt(header.subarray(124, 136).toString('ascii').replace(/\0.*$/, '').trim() || '0', 8);
        const type = String.fromCharCode(header[156] || 48);
        if (type === '0' || type === '\0') {
          found.push('sha256:' + crypto.createHash('sha256').update(tar.subarray(off + 512, off + 512 + size)).digest('hex'));
        }
        off += 512 + Math.ceil(size / 512) * 512;
      }
      found.sort();
      return JSON.stringify(found) === JSON.stringify(wanted)
        ? ''
        : `bundle holds ${found.length} file(s) ${JSON.stringify(found.map((d) => d.slice(0, 19) + '…'))}, the manifest lists ${wanted.length} deployment(s) ${JSON.stringify(wanted.map((d) => d.slice(0, 19) + '…'))}`;
    }
    case 'bundle_media_type': {
      // MI-031: bundle.mediaType MUST be application/vnd.margo.bundle.v1+tar+gzip.
      // Skipped on a zero-deployment manifest, where bundle is null.
      const bundle = getField(responseSource, 'bundle');
      if (bundle == null) return '';
      return bundle.mediaType === 'application/vnd.margo.bundle.v1+tar+gzip'
        ? ''
        : `bundle.mediaType expected "application/vnd.margo.bundle.v1+tar+gzip", got ${JSON.stringify(bundle.mediaType)} (MI-031)`;
    }
    default:
      return `unsupported validation operation: ${validation.operation}`;
  }
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function parseBody(body) {
  if (!body) return {};
  try {
    return JSON.parse(body);
  } catch {
    return { _body: body };
  }
}

function injectCertificate(body, step) {
  if (!body || step.skip_certificate_injection) return body;
  if (body.certificate === './certs/device-cert.pem') {
    return { ...body, certificate: deviceCertificateBase64 };
  }
  return body;
}

// Returns the context keys that were newly set (so caller can display them).
function extractContext(responseSource, extractors) {
  const extracted = {};
  for (const [key, field] of Object.entries(extractors || {})) {
    const value = getField(responseSource, field);
    if (value !== undefined && value !== null) {
      context[key] = value;
      extracted[key] = value;
    }
  }
  return extracted;
}

function failureSummary(response, assertionFailures) {
  if (response.transportError) return response.transportError;
  if (assertionFailures.length > 0) return assertionFailures.join('; ');
  return '';
}

// ─────────────────────────────────────────────────────────────────────────────
// Console output helpers
// ─────────────────────────────────────────────────────────────────────────────

const COL = 72;
const THICK_LINE = '═'.repeat(COL);
const THIN_LINE  = '─'.repeat(COL);

const HTTP_STATUS_TEXT = {
  200: 'OK', 201: 'Created', 204: 'No Content', 304: 'Not Modified',
  400: 'Bad Request', 401: 'Unauthorized', 403: 'Forbidden',
  404: 'Not Found', 406: 'Not Acceptable', 409: 'Conflict',
  422: 'Unprocessable Entity', 500: 'Internal Server Error', 503: 'Service Unavailable',
};
function httpLabel(code) {
  return code > 0
    ? `${code} ${HTTP_STATUS_TEXT[code] || ''}`.trim()
    : 'NO RESPONSE (network error)';
}

function truncate(str, max) {
  const s = String(str ?? '');
  return s.length > max ? s.slice(0, max - 1) + '…' : s;
}

function printBanner() {
  const grp  = groupName    ? `Group: ${groupName}${groupVersion ? ` (v${groupVersion})` : ''}` : 'WFM Scenario Test';
  console.log('\n' + THICK_LINE);
  console.log(` Margo WFM Conformance Test Runner`);
  console.log(` ${grp}`);
  console.log(` WFM:   ${baseUrl}`);
  if (miafUrl !== baseUrl) console.log(` MIAF:  ${miafUrl}  (mtls:true steps)`);
  console.log(THICK_LINE);
}

function printScenarioHeader(scenario, index, total) {
  console.log('\n' + THIN_LINE);
  console.log(` SCENARIO ${index} of ${total}  ·  ${scenario.name}`);
  if (scenario.description) {
    // Word-wrap description at COL-2 chars
    const words = scenario.description.split(' ');
    let line = ' ';
    for (const w of words) {
      if (line.length + w.length + 1 > COL - 1) { console.log(line); line = ` ${w}`; }
      else { line += (line === ' ' ? '' : ' ') + w; }
    }
    if (line.trim()) console.log(line);
  }
  console.log(THIN_LINE);
}

function signingLabel(step, bodyText) {
  if (step.oras)              return '[oras / registry — no signing]';
  if (step.mtls)              return '[mTLS · X.509-SVID]';
  if (step.skip_signing)      return '[unsigned]';
  if (step.tamper_signature)  return '[bad-signature]';
  if (step.fresh_cert)        return '[fresh-cert · signed]';
  if (bodyText) return '[signed · content-digest]';
  return '[signed]';
}

function printStepResult(step, result, newContext, bodyText) {
  const pass = result.passed;
  const icon = pass ? '✓' : '✗';
  const tag  = pass ? 'PASS' : 'FAIL';
  const sig  = signingLabel(step, bodyText);

  console.log('');
  console.log(`  [${step.id}]  ${step.name}`);
  console.log(`   ▶  ${result.method.padEnd(6)} ${result.endpoint}  ${sig}`);
  if (result.crIds && result.crIds.length) console.log(`   ⚙  ${result.crIds.join(', ')}`);

  if (pass) {
    console.log(`   ${icon}  ${tag}  ${httpLabel(result.actual)}`);
    if (result.reason) console.log(`        ↳ ${result.reason}`);
    // Show any newly extracted context values (e.g., clientId from onboarding)
    for (const [key, val] of Object.entries(newContext)) {
      const display = truncate(String(val), 60);
      console.log(`        ↳ ${key} = "${display}"`);
    }
  } else {
    console.log(`   ${icon}  ${tag}  expected ${httpLabel(result.expected)}  ·  got ${httpLabel(result.actual)}`);
    const failures = result.reason.split('; ');
    for (const f of failures) {
      if (f.trim()) console.log(`        • ${f.trim()}`);
    }
  }
}

function printScenarioSummary(passed, total, skipped) {
  const failed = total - passed - skipped;
  const status = failed > 0 ? `✗ ${failed} failed` : skipped > 0 ? `⏭ ${skipped} not run` : '✓ all passed';
  console.log(`\n  Scenario result: ${passed}/${total} steps  ${status}`);
}

function printFinalSummary(allResults, scenarioResultsList, reportPath) {
  const totalPassed = allResults.filter((r) => r.passed).length;
  const totalSkipped = allResults.filter((r) => r.skipped).length;
  const totalFailed = allResults.length - totalPassed - totalSkipped;

  console.log('\n' + THICK_LINE);
  const grpLabel = groupName ? `Group: ${groupName}  ·  ` : '';
  console.log(` CONFORMANCE SUMMARY  ·  ${grpLabel}${allResults.length} tests`);
  console.log(` Claimed App Version: ${groupVersion || 'unknown'}  ·  CTT Margo Version: ${cttMargoVersion}`);
  if (groupVersion && groupVersion !== cttMargoVersion) {
    console.log(
      `\x1b[32m⚠ Version Mismatch: Claimed App Version (${groupVersion}) differs from CTT Margo Version (${cttMargoVersion})\x1b[0m`
    );
  }
  console.log(THICK_LINE);

  // Per-scenario table
  const nameW = Math.max(28, ...scenarioResultsList.map((s) => s.name.length));
  const header = ` ${'Scenario'.padEnd(nameW)}  ${'Steps'.padStart(5)}  ${'Passed'.padStart(6)}  ${'Failed'.padStart(6)}  ${'Not run'.padStart(7)}`;
  console.log('');
  console.log(header);
  console.log(' ' + THIN_LINE.slice(0, header.length - 1));
  for (const s of scenarioResultsList) {
    const fail = s.total - s.passed - s.skipped;
    console.log(
      ` ${s.name.padEnd(nameW)}  ${String(s.total).padStart(5)}  ${String(s.passed).padStart(6)}  ${String(fail).padStart(6)}  ${String(s.skipped).padStart(7)}`
    );
  }
  console.log(' ' + THIN_LINE.slice(0, header.length - 1));
  console.log(
    ` ${'TOTAL'.padEnd(nameW)}  ${String(allResults.length).padStart(5)}  ${String(totalPassed).padStart(6)}  ${String(totalFailed).padStart(6)}  ${String(totalSkipped).padStart(7)}`
  );

  const notRun = allResults.filter((r) => r.skipped);
  if (notRun.length > 0) {
    console.log('\n NOT RUN:');
    for (const r of notRun) {
      console.log(`\n  ⏭  ${r.step}  [${r.scenario}]  ${r.name}`);
      console.log(`     • ${r.reason}`);
    }
  }

  // List failed steps
  const failed = allResults.filter((r) => !r.passed && !r.skipped);
  if (failed.length > 0) {
    console.log('\n FAILED TESTS:');
    for (const r of failed) {
      console.log(`\n  ✗  ${r.step}  [${r.scenario}]  ${r.name}`);
      console.log(`     ${r.method} ${r.endpoint}`);
      console.log(`     Expected ${httpLabel(r.expected)}  ·  Got ${httpLabel(r.actual)}`);
      const parts = r.reason.split('; ');
      for (const p of parts) { if (p.trim()) console.log(`     • ${p.trim()}`); }
    }
  }

  console.log('');
  const relReport = path.relative(process.cwd(), reportPath);
  console.log(` Report: ${relReport}`);
  console.log('');
  const notRunNote = totalSkipped > 0 ? `  (${totalSkipped} not run)` : '';
  if (totalFailed === 0) {
    console.log(` ✅  ALL ${totalPassed} EXECUTED TESTS PASSED${notRunNote}`);
  } else {
    console.log(` ❌  ${totalFailed} of ${allResults.length} TESTS FAILED${notRunNote}`);
  }
  console.log(THICK_LINE + '\n');
}

// ─────────────────────────────────────────────────────────────────────────────
// Step execution
// ─────────────────────────────────────────────────────────────────────────────

// Sends a single HTTP request for a step (signing, Content-Digest, etc.) and
// returns the parsed response. Factored out of runStep so the polling loop
// below can re-issue the exact same request (with a fresh signature each
// time) on an interval.
// ─────────────────────────────────────────────────────────────────────────────
// step.connection: connection lifetime and per-request authorization (MIAF
// TLS requirements, Session Lifetime and Re-validation; WFM Identity Profile).
//   kind "kept"     IDENT-048/102/123: one keep-alive connection authenticated by
//                   the short-lived client SVID is used every 5 s until that SVID
//                   has expired; the WFM must not answer on it afterwards.
//   kind "resumed"  IDENT-047/051: the TLS session of that handshake is resumed
//                   after the SVID expired; the WFM must not serve the request.
//                   Uses the result of "kept" (one wait for both).
//   kind "limit"    IDENT-049: if the WFM still answers on that connection after
//                   the SVID expired, "kept" keeps using it; the WFM must stop
//                   within a quarter of the SVID's lifetime (rc.3 gives no
//                   number; the same rule as the device checks).
//   kind "removed"  IDENT-094/050: a connection of the second client is kept
//                   while the operator removes that client from the WFM's
//                   accepted clients; requests on it must then be denied.
// The step's response is synthetic (status 200); _connection holds the verdict
// ({} pass, {failure}, {notRun}).
// ─────────────────────────────────────────────────────────────────────────────
let connectionLifetimeResult = null;
const ANSWERED = (r) => !r.error && (r.status === 200 || r.status === 304);

function manifestRequest(agent, onSocket) {
  const u = new URL(`${miafUrl}/api/v1/deployments`);
  return new Promise((resolve) => {
    const req = https.request({ hostname: u.hostname, port: u.port || 443, path: u.pathname, method: 'GET',
      headers: { Accept: 'application/vnd.margo.manifest.v1+json' }, agent, timeout: 15000 }, (res) => {
      res.resume();
      res.on('end', () => resolve({ status: res.statusCode, socket: req.socket, reused: req.reusedSocket }));
    });
    if (onSocket) req.on('socket', onSocket);
    req.on('timeout', () => req.destroy(new Error('timed out after 15s')));
    req.on('error', (err) => resolve({ error: err.message, socket: req.socket, reused: req.reusedSocket }));
    req.end();
  });
}

function keepAliveAgent(identity) {
  // maxCachedSessions 0: a new connection never resumes a cached session here
  // (resumption is judged on its own, by kind "resumed").
  return new https.Agent({ keepAlive: true, maxSockets: 1, maxCachedSessions: 0, cert: identity.cert, key: identity.key, ca: identity.ca,
    rejectUnauthorized: true, checkServerIdentity: (_host, cert) => recognizeWfm(cert) });
}

async function keptConnectionCheck() {
  const identity = optionalIdentity('short-lived');
  const x509 = new crypto.X509Certificate(identity.cert);
  const notAfter = new Date(x509.validTo).getTime();
  const lifetime = notAfter - new Date(x509.validFrom).getTime();
  const agent = keepAliveAgent(identity);
  const opened = new Map(); // socket -> when it was opened
  let session = null;
  let reusedOnce = false;
  // A new socket is noted as soon as it exists: TLS 1.3 session tickets arrive
  // right after the handshake, before the response.
  const onSocket = (socket) => {
    if (opened.has(socket)) return;
    opened.set(socket, Date.now());
    socket.on('session', (s) => { session = s; });
  };
  const tracked = async () => {
    const r = await manifestRequest(agent, onSocket);
    if (r.reused && ANSWERED(r)) reusedOnce = true;
    return r;
  };
  const first = await tracked();
  if (!ANSWERED(first)) {
    agent.destroy();
    const why = first.error || `HTTP ${first.status}`;
    return { kept: { notRun: `the WFM did not accept the short-lived client SVID (${why})` }, limit: { notRun: 'the kept-connection check did not run' }, resumed: { notRun: 'the kept-connection check did not run' } };
  }
  console.log(`    ⏳ holding a connection authenticated by the short-lived client SVID until it expires (${new Date(notAfter).toISOString()})...`);
  let kept = null;
  let limit = {}; // IDENT-049: set only when the old connection outlived the SVID
  while (!kept) {
    await sleep(5000);
    const r = await tracked();
    const now = Date.now();
    const openedAt = opened.get(r.socket) || now;
    if (now <= notAfter) {
      if (!ANSWERED(r) && !r.error) {
        kept = { notRun: `the WFM stopped answering before the client SVID expired (HTTP ${r.status})` };
      }
      continue;
    }
    if (ANSWERED(r) && openedAt <= notAfter) {
      kept = { failure: `the WFM answered HTTP ${r.status} on a connection authenticated by a client SVID that expired ${Math.round((now - notAfter) / 1000)} s before (connection open for ${Math.round((now - openedAt) / 1000)} s)` };
      // IDENT-049: keep using that connection until the WFM stops or a quarter of the SVID's lifetime has passed.
      const old = r.socket;
      let last = now;
      console.log(`    ⏳ the WFM still answers on that connection: using it for up to ${Math.round(lifetime / 4000)} s more (a quarter of the SVID's lifetime)...`);
      while (last - notAfter <= lifetime / 4) {
        await sleep(5000);
        const r2 = await tracked();
        if (r2.socket !== old || !ANSWERED(r2)) break;
        last = Date.now();
      }
      limit = last - notAfter > lifetime / 4
        ? { failure: `the WFM still answered on the connection ${Math.round((last - notAfter) / 1000)} s after the client SVID that authenticated it expired; the limit should be short relative to that SVID's lifetime of ${Math.round(lifetime / 1000)} s: at most a quarter of it, ${Math.round(lifetime / 4000)} s` }
        : {};
    } else if (ANSWERED(r)) {
      kept = { failure: `the WFM accepted a new connection with a client SVID that expired ${Math.round((now - notAfter) / 1000)} s before` };
    } else if (!reusedOnce) {
      kept = { note: 'the WFM closes every connection after one response (Connection: close), so no connection outlived the client SVID; the new handshake with the expired SVID was refused' };
    } else {
      kept = {}; // refused, closed or new handshake rejected
    }
  }
  agent.destroy();
  if (kept.notRun) limit = { notRun: kept.notRun };
  return { kept, limit, resumed: await resumedSessionCheck(identity, session) };
}

async function resumedSessionCheck(identity, session) {
  if (!session) return { notRun: 'the WFM issued no TLS session ticket on the connection, so there is no session to resume' };
  const u = new URL(`${miafUrl}/api/v1/deployments`);
  return new Promise((resolve) => {
    let reused = false;
    let secure = false;
    // No agent: Node then uses createConnection (with agent false it would make a
    // fresh connection without the session and without the client SVID).
    const req = https.request({ hostname: u.hostname, port: u.port || 443, path: u.pathname, method: 'GET', timeout: 15000,
      headers: { Accept: 'application/vnd.margo.manifest.v1+json' },
      createConnection: () => {
        // The WFM's SVID was verified at the original handshake; a resumed
        // session presents no certificate, so it cannot be checked again here.
        const socket = require('tls').connect({ host: u.hostname, port: Number(u.port || 443), session, cert: identity.cert, key: identity.key,
          ca: identity.ca, rejectUnauthorized: false });
        socket.once('secureConnect', () => { secure = true; reused = socket.isSessionReused(); });
        return socket;
      } }, (res) => {
      res.resume();
      res.on('end', () => resolve(reused && (res.statusCode === 200 || res.statusCode === 304)
        ? { failure: `the WFM resumed a TLS session whose client SVID had expired and answered HTTP ${res.statusCode}` }
        : reused ? { note: `the WFM resumed the session but denied the request (HTTP ${res.statusCode})` }
        : { note: `the WFM did not resume the session; the full handshake with the expired SVID ${res.statusCode ? `was answered HTTP ${res.statusCode}` : 'was refused'}` }));
    });
    req.on('timeout', () => req.destroy(new Error('timed out')));
    req.on('error', (err) => resolve(!secure && /ECONNREFUSED|ENOTFOUND|EHOSTUNREACH|ENETUNREACH|timed out/i.test(err.message)
      ? { notRun: `could not reach the WFM to resume the session (${err.message})` }
      : { note: reused ? `the WFM resumed the session but closed it without serving the request (${err.message})`
        : `the WFM did not resume the session, and the full handshake with the expired SVID was refused (${err.message})` }));
    req.end();
  });
}

async function removedClientCheck(step) {
  const identity = optionalIdentity('second-client');
  const clientId = spiffeIdOf(new crypto.X509Certificate(identity.cert).subjectAltName);
  const agent = keepAliveAgent(identity);
  const first = await manifestRequest(agent);
  if (!ANSWERED(first)) {
    agent.destroy();
    return { notRun: `the WFM did not accept the second client (${first.error || `HTTP ${first.status}`})` };
  }
  console.log('');
  console.log(`  [${step.id}]  ${step.name}`);
  console.log(`    👉 Remove ${clientId} from the WFM's accepted clients now (within 3 minutes), without restarting the WFM. Add it back after the run.`);
  const deadline = Date.now() + 180000;
  let verdict = null;
  let reusedOnce = false;
  while (!verdict && Date.now() < deadline) {
    await sleep(5000);
    const kept = await manifestRequest(agent);
    if (kept.reused && ANSWERED(kept)) reusedOnce = true;
    const fresh = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', identity);
    const freshDenied = fresh.transportError || [401, 403].includes(fresh.status);
    if (!ANSWERED(kept)) {
      verdict = reusedOnce || kept.reused ? {} // denied on the open connection
        : { note: 'the WFM closes every connection after one response (Connection: close), so each request is authorized at a new handshake; the removed client was refused' };
    }
    else if (freshDenied && kept.reused) {
      verdict = { failure: `the WFM refuses a new connection of ${clientId} (${fresh.transportError || `HTTP ${fresh.status}`}) but still answered HTTP ${kept.status} on the connection opened before the client was removed` };
    }
  }
  agent.destroy();
  return verdict || { notRun: `${clientId} was still accepted on a new connection after 3 minutes: the client was not removed from the WFM's accepted clients` };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.mis: the WFM as a Trust Bundle and discovery client, observed through
// the CTT mock MIS (mock_mis.js; the operator points the WFM's MIS endpoint at
// it). The mock's journal shows the WFM's discovery and bundle requests.
//   check "fetches"         precondition: the WFM fetches the bundle from the mock
//                           (else this scenario is NOT RUN)
//   check "accept-discovery" IDENT-070: discovery requested in application/json
//   check "accept-bundle"    IDENT-074: bundle requested in application/json
//   check "refresh-hint"     IDENT-076: bundle refreshed at spiffe_refresh_hint
//   check "refresh-not-deferred" IDENT-068: Cache-Control/304 do not defer it
// Fault modes (step.mis.mode; the mock answers in that mode for one step, then
// goes back to normal). The CTT's own SVID chains to a real MIS anchor, so a
// fresh mTLS request with it shows which bundle the WFM validates against:
//   check "adopts"     bundle with only the test CA: own SVID must be refused
//                      (anchors replaced, not merged); the other bundle checks
//                      are NOT RUN when this shows no effect
//   check "accepted"   bundle the WFM must adopt (extras): own SVID accepted again
//   check "kept"       bundle the WFM must reject: own SVID still accepted
//   check "refused"    MIS TLS the WFM must refuse: failed handshakes, no request
//   check "not-followed" trustBundleUri the WFM must not use: no request on that port
//   check "fallback"   discovery 404: the bundle is still fetched
//   check "retry-after" 503 + Retry-After 45: next attempt not before ~45 s
//   check "offline"    MIS unavailable: own SVID still accepted (cached bundle)
// ─────────────────────────────────────────────────────────────────────────────
const MOCK_MIS_DIR = path.join(certDir, 'mock-mis');
const DISCOVERY_PATH = '/.well-known/margo';
const BUNDLE_PATH = '/.well-known/spiffe/bundle.json';
function mockMis() {
  const urlFile = path.join(MOCK_MIS_DIR, 'url');
  const caFile = path.join(MOCK_MIS_DIR, 'tls-ca-cert.pem');
  if (!fs.existsSync(urlFile) || !fs.existsSync(caFile)) return null;
  return { origin: fs.readFileSync(urlFile, 'utf8').trim(), ca: fs.readFileSync(caFile, 'utf8') };
}
function misCall(method, urlPath, body) {
  const mis = mockMis();
  const u = new URL(mis.origin + urlPath);
  return new Promise((resolve) => {
    // The CTT's control channel to its own mock: during the TLS modes the mock
    // presents certificates that are meant to fail, so it is not verified here.
    const req = https.request({ hostname: u.hostname, port: u.port, path: u.pathname + u.search, method, rejectUnauthorized: false, timeout: 10000,
      headers: body ? { 'Content-Type': 'application/json' } : {} }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => { try { resolve(JSON.parse(Buffer.concat(chunks).toString('utf8'))); } catch { resolve(null); } });
    });
    req.on('timeout', () => req.destroy(new Error('timed out')));
    req.on('error', () => resolve(null));
    if (body) req.write(JSON.stringify(body));
    req.end();
  });
}
const misSeen = (journal, p) => journal.requests.filter((e) => e.path === p);
let refreshSample = null;

async function refreshObservation(journal) {
  // At least four bundle requests from now on: three intervals.
  if (refreshSample) return refreshSample;
  const hint = journal.refreshHint;
  const start = journal.last;
  const deadline = Date.now() + (hint * 5 + 30) * 1000;
  console.log(`    ⏳ watching the WFM's bundle refreshes for up to ${hint * 5 + 30} s (spiffe_refresh_hint ${hint} s)...`);
  let times = [];
  while (Date.now() < deadline) {
    await sleep(5000);
    const j = await misCall('GET', `/ctt/journal?since=${start}`);
    times = j ? misSeen(j, BUNDLE_PATH).map((e) => e.ts) : times;
    if (times.length >= 4) break;
  }
  const gaps = times.slice(1).map((t, i) => t - times[i]);
  refreshSample = { hint, gaps, count: times.length };
  return refreshSample;
}

const misSetMode = (mode) => misCall('PUT', '/ctt/mode', { mode });
async function misWait(seconds, pred) {
  const deadline = Date.now() + seconds * 1000;
  let j = null;
  do {
    await sleep(3000);
    j = (await misCall('GET', '/ctt/journal?since=0')) || j;
    if (j && pred(j.requests)) return j.requests;
  } while (Date.now() < deadline);
  return j ? j.requests : [];
}
async function ownSvidAccepted() {
  const r = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', miafIdentity);
  return { ok: ANSWERED(r), how: r.transportError || r.error || `HTTP ${r.status}` };
}
let bundleSwapSeen = null; // result of check "adopts"
async function misFaultCheck(check, mode, hint) {
  const window = hint * 2 + 15;
  const mainPort = Number(new URL(mockMis().origin).port);
  let mark = 0;
  const inMode = (es, m = mode) => es.filter((e) => e.seq > mark && e.mode === m);
  const bundleOk = (es, m = mode) => inMode(es, m).some((e) => e.path === BUNDLE_PATH && e.status === 200 && e.port === mainPort);
  try {
    // "accepted" starts from the test-CA-only bundle, so the CTT's SVID is
    // accepted again only if the WFM adopts the new bundle.
    if (check === 'accepted' && bundleSwapSeen) {
      mark = (await misCall('GET', '/ctt/journal?since=0')).last;
      await misSetMode('test-ca-only');
      await misWait(window, (es) => bundleOk(es, 'test-ca-only'));
    }
    mark = (await misCall('GET', '/ctt/journal?since=0')).last;
    await misSetMode(mode);
    if (['adopts', 'accepted', 'kept'].includes(check)) {
      if (check !== 'adopts' && !bundleSwapSeen) return { notRun: 'the WFM did not act on a changed Trust Bundle (check "adopts"), so keeping or adopting a bundle cannot be seen' };
      const es = await misWait(window, bundleOk);
      if (!bundleOk(es)) return { notRun: `the WFM fetched no Trust Bundle from the mock in ${window} s` };
      await sleep(2000);
      const own = await ownSvidAccepted();
      if (check === 'adopts') {
        bundleSwapSeen = !own.ok;
        return own.ok ? { failure: `after fetching a bundle with only the CTT test CA, the WFM still accepted the CTT's SVID (${own.how}), which chains only to the replaced real anchors: anchors were merged, or the bundle was not used` } : {};
      }
      if (check === 'accepted') return own.ok ? {} : { failure: `the WFM did not adopt a valid bundle carrying a jwt-svid key and unknown fields: the CTT's SVID, refused under the previous test-CA-only bundle, is still refused (${own.how})` };
      return own.ok ? {} : { failure: `after fetching this bundle the WFM refused the CTT's SVID (${own.how}): it validates against a bundle it must reject` };
    }
    if (check === 'refused') {
      const es = await misWait(window, (x) => inMode(x).length > 0);
      const hits = inMode(es).filter((e) => !e.tlsError);
      if (hits.length) return { failure: `the WFM completed the TLS handshake and sent ${hits.map((e) => `${e.method} ${e.path}`).join(', ')}` };
      return inMode(es).length ? {} : { notRun: `the WFM made no connection to the mock in ${window} s` };
    }
    if (check === 'not-followed') {
      const port = mainPort + (mode === 'http-uri' ? 1 : 2);
      const es = await misWait(window, (x) => inMode(x).some((e) => e.port === port && !e.tlsError));
      const followed = inMode(es).filter((e) => e.port === port && !e.tlsError);
      if (followed.length) return { failure: `the WFM fetched ${followed[0].path} from ${mode === 'http-uri' ? 'http' : 'https'}://…:${port} (status ${followed[0].status})` };
      return inMode(es).some((e) => e.path === DISCOVERY_PATH && e.status === 200) ? {} : { notRun: `the WFM fetched no discovery document in ${window} s` };
    }
    if (check === 'fallback') {
      const es = await misWait(window, bundleOk);
      if (bundleOk(es)) return {};
      return inMode(es).some((e) => e.path === DISCOVERY_PATH) ? { failure: `the discovery document was not found and the WFM fetched no Trust Bundle in ${window} s (no fallback to a configured bundle URI)` }
        : { notRun: `the WFM made no MIS request in ${window} s` };
    }
    if (check === 'retry-after') {
      const firstOf = (es) => inMode(es).find((e) => e.path === BUNDLE_PATH && e.status === 503);
      let es = await misWait(window, (x) => !!firstOf(x));
      const first = firstOf(es);
      if (!first) return { notRun: `the WFM fetched no Trust Bundle in ${window} s` };
      es = await misWait(60, (x) => inMode(x).some((e) => e.path === BUNDLE_PATH && e.seq > first.seq));
      const next = inMode(es).find((e) => e.path === BUNDLE_PATH && e.seq > first.seq);
      return next && next.ts - first.ts < 40 ? { failure: `the bundle answered 503 with Retry-After: 45 and the WFM tried again after ${(next.ts - first.ts).toFixed(0)} s` } : {};
    }
    if (check === 'offline') {
      const es = await misWait(window, (x) => inMode(x).filter((e) => e.status === 503).length >= 2);
      if (!inMode(es).some((e) => e.status === 503)) return { notRun: `the WFM made no MIS request in ${window} s` };
      const own = await ownSvidAccepted();
      return own.ok ? {} : { failure: `while the MIS was unavailable the WFM refused the CTT's SVID (${own.how}): no cached Trust Bundle` };
    }
    return { failure: `unknown mis check ${check}` };
  } finally {
    // Back to normal, and wait until the WFM holds the normal bundle again.
    const back = (await misCall('GET', '/ctt/journal?since=0')).last;
    await misSetMode('normal');
    await misWait(window, (es) => es.some((e) => e.seq > back && e.mode === 'normal' && e.path === BUNDLE_PATH && e.status === 200));
  }
}

// check "first-fetch" (IDENT-045/109): the mock presents an MIS TLS certificate
// from a CA the WFM was not given, and the operator restarts the WFM (no stored
// Trust Bundle). The CTT sees the restart when the WFM's MI port stops answering.
// The WFM's first discovery/bundle fetch must fail TLS validation: no completed
// handshake (the mock is the only source of a bundle). check "no-bundle"
// (MGMT-100) runs right after, still without a bundle: the WFM must not accept
// the CTT's own SVID. Then the mock goes back
// to normal and the CTT waits up to 5 minutes for the WFM (restarted again by
// the operator, if it stopped) to accept the CTT's SVID.
let firstFetch = null; // { restarted, tookBundle }
const miPortOpen = () => new Promise((resolve) => {
  const u = new URL(miafUrl);
  const sock = require('net').connect({ host: u.hostname, port: Number(u.port) || 443, timeout: 3000 });
  sock.once('connect', () => { sock.destroy(); resolve(true); });
  sock.once('error', () => resolve(false));
  sock.once('timeout', () => { sock.destroy(); resolve(false); });
});
async function misFirstFetch(check, hint) {
  if (check === 'first-fetch') {
    const mark = (await misCall('GET', '/ctt/journal?since=0')).last;
    await misSetMode('untrusted-ca');
    console.log('');
    console.log('    👉 Restart the WFM now, without a Trust Bundle stored from before (the CTT waits up to 5 minutes).');
    console.log('       The CTT mock MIS now presents a TLS certificate from a CA the WFM was not given.');
    let restarted = false;
    const deadline = Date.now() + 300000;
    while (!restarted && Date.now() < deadline) { restarted = !(await miPortOpen()); if (!restarted) await sleep(2000); }
    firstFetch = { restarted, tookBundle: false };
    if (!restarted) return { notRun: 'the WFM was not restarted in 5 minutes (its MI port never stopped answering)' };
    const inMode = (es) => es.filter((e) => e.seq > mark && e.mode === 'untrusted-ca');
    const es = await misWait(Math.max(60, hint * 2 + 15), (x) => inMode(x).length > 0);
    await sleep(10000);
    const all = inMode((await misCall('GET', '/ctt/journal?since=0') || { requests: es }).requests);
    const hits = all.filter((e) => !e.tlsError);
    firstFetch.tookBundle = hits.length > 0;
    if (hits.length) return { failure: `on its first fetch after the restart the WFM completed the TLS handshake with an MIS certificate from a CA it was not given, and sent ${hits.map((e) => `${e.method} ${e.path}`).join(', ')}` };
    return all.length ? {} : { notRun: 'the WFM made no connection to the CTT mock MIS after the restart' };
  }
  // check "no-bundle"
  try {
    if (!firstFetch || !firstFetch.restarted) return { notRun: 'the WFM was not restarted without a Trust Bundle (step "first-fetch")' };
    if (firstFetch.tookBundle) return { notRun: 'the WFM took a Trust Bundle on its first fetch (step "first-fetch"), so it was never without one' };
    const own = await ownSvidAccepted();
    return own.ok ? { failure: 'the WFM accepted the CTT\'s SVID although it holds no Trust Bundle (its only fetch since the restart failed TLS validation). If it loaded a bundle stored before the restart, remove that and run again' } : {};
  } finally {
    await misSetMode('normal');
    console.log('    👉 The CTT mock MIS is back to normal. If the WFM stopped, restart it now (the CTT waits up to 5 minutes for it to accept the CTT\'s SVID).');
    const deadline = Date.now() + 300000;
    while (!(await ownSvidAccepted()).ok && Date.now() < deadline) await sleep(5000);
  }
}

async function performMisStep(step) {
  const { check } = step.mis;
  let verdict;
  if (!mockMis()) {
    verdict = { notRun: 'the CTT mock MIS is not running (start ctt-runner/wfm-supplier/scripts/mock_mis.js and point the WFM\'s MIS endpoint at it)', blockScenario: true };
  } else {
    const journal = await misCall('GET', '/ctt/journal?since=0');
    if (!journal) {
      verdict = { notRun: 'the CTT mock MIS does not answer (is mock_mis.js still running?)', blockScenario: true };
    } else if (check === 'fetches') {
      // The WFM refreshes at least every refresh hint: wait two hints for one.
      const deadline = Date.now() + journal.refreshHint * 2000 + 10000;
      let j = journal;
      while (!misSeen(j, BUNDLE_PATH).some((e) => e.ts * 1000 > Date.now() - journal.refreshHint * 2000 - 10000) && Date.now() < deadline) {
        await sleep(5000);
        j = (await misCall('GET', '/ctt/journal?since=0')) || j;
      }
      verdict = misSeen(j, BUNDLE_PATH).some((e) => e.ts * 1000 > Date.now() - journal.refreshHint * 3000 - 10000) ? {}
        : { notRun: `the WFM fetched no Trust Bundle from the CTT mock MIS (${mockMis().origin}) in ${journal.refreshHint * 2 + 10} s: point the WFM's MIS endpoint at it (and its MIS TLS trust at ${path.join(MOCK_MIS_DIR, 'tls-ca-cert.pem')}) and restart the WFM`, blockScenario: true };
    } else if (check === 'accept-discovery' || check === 'accept-bundle') {
      const p = check === 'accept-discovery' ? DISCOVERY_PATH : BUNDLE_PATH;
      const seen = misSeen(journal, p);
      const bad = seen.filter((e) => !/application\/json/i.test(e.accept));
      verdict = !seen.length ? { notRun: `the WFM made no ${p} request to the mock MIS` }
        : bad.length ? { failure: `${bad.length} of ${seen.length} ${p} request(s) did not ask for application/json (Accept: "${bad[0].accept || 'none'}")` } : {};
    } else if (check === 'refresh-hint' || check === 'refresh-not-deferred') {
      const { hint, gaps, count } = await refreshObservation(journal);
      if (count < 2) {
        verdict = { failure: `the WFM fetched the Trust Bundle ${count} time(s) in ${hint * 5 + 30} s although spiffe_refresh_hint is ${hint} s` };
      } else if (check === 'refresh-hint') {
        const off = gaps.filter((g) => g < hint * 0.7 || g > hint * 1.3);
        verdict = off.length ? { failure: `bundle refreshes ${gaps.map((g) => `${g.toFixed(0)} s`).join(', ')} apart, but spiffe_refresh_hint is ${hint} s (±30%)` } : {};
      } else {
        const longest = Math.max(...gaps);
        verdict = longest > hint * 2 ? { failure: `the WFM waited ${longest.toFixed(0)} s between bundle refreshes although spiffe_refresh_hint is ${hint} s (the bundle carries Cache-Control: max-age=86400 and an ETag)` } : {};
      }
    } else if (check === 'first-fetch' || check === 'no-bundle') {
      verdict = await misFirstFetch(check, journal.refreshHint);
    } else if (step.mis.mode) {
      verdict = await misFaultCheck(check, step.mis.mode, journal.refreshHint);
    } else {
      verdict = { failure: `unknown mis check ${check}` };
    }
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: check === 'accept-discovery' ? DISCOVERY_PATH : BUNDLE_PATH, bodyText: '', response, responseSource: { _mis: verdict } };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.testca = { leaf, expect }: the WFM as an SVID verifier, checked with
// client SVIDs the CTT signs with its test CA (in the mock MIS bundle, so the
// WFM must point its MIS endpoint at mock_mis.js). Each leaf carries the CTT's
// own client SPIFFE ID and exactly one defect; expect "accepted" or "refused".
//   valid            precondition: accepted (else the scenario is NOT RUN)
//   rsa-pss/rsa-pkcs1 RSA test CA signing with PSS / PKCS#1 v1.5 (leaf "rsa":
//                    both accepted, or both refused = WFM takes no RSA, NOT RUN)
//   bad-signature    last signature byte flipped
//   leaf-is-ca       basicConstraints cA true
//   key-cert-sign    keyUsage keyCertSign + cRLSign
//   root-path        spiffe://<trust domain> without a path
//   two-uri-sans     a second URI SAN
//   other-domain     spiffe://ctt-other.example/<own path>
//   dns-only         a DNS SAN and no URI SAN
//   aia-only         signed by an intermediate the client does not send; its
//                    AIA caIssuers names the mock's /ctt/aia/intermediate.der
// ─────────────────────────────────────────────────────────────────────────────
const CRAFTED_DIR = path.join(MOCK_MIS_DIR, 'crafted');
function craftLeaf(name) {
  fs.mkdirSync(CRAFTED_DIR, { recursive: true });
  const f = (x) => path.join(CRAFTED_DIR, `${name}-${x}`);
  const ssl = (...a) => execFileSync('openssl', a, { stdio: 'ignore' });
  const rsa = name.startsWith('rsa-');
  const ca = path.join(MOCK_MIS_DIR, rsa ? 'test-ca-rsa' : 'test-ca');
  const id = ownSpiffeId;
  const domainPath = id.replace(/^spiffe:\/\/[^/]+/, '');
  const san = { 'root-path': `URI:${id.replace(domainPath, '')}`, 'two-uri-sans': `URI:${id},URI:${id}/second`,
    'other-domain': `URI:spiffe://ctt-other.example${domainPath}`, 'dns-only': 'DNS:localhost' }[name] || `URI:${id}`;
  let issuer = { cert: `${ca}-cert.pem`, key: `${ca}-key.pem` };
  let ext = `subjectAltName=${san}\nbasicConstraints=critical,CA:${name === 'leaf-is-ca' ? 'TRUE' : 'FALSE'}\n` +
    `keyUsage=critical,digitalSignature${name === 'key-cert-sign' ? ',keyCertSign,cRLSign' : ''}\nextendedKeyUsage=clientAuth\n`;
  if (name === 'aia-only') {
    // Intermediate CA under the test CA; published only through AIA.
    const ik = path.join(CRAFTED_DIR, 'aia-intermediate-key.pem'), ic = path.join(CRAFTED_DIR, 'aia-intermediate-cert.pem');
    ssl('ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', ik);
    ssl('req', '-new', '-key', ik, '-out', f('i.csr'), '-subj', '/O=Margo CTT/CN=CTT AIA-only intermediate');
    fs.writeFileSync(f('i.ext'), 'basicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign,cRLSign\n');
    ssl('x509', '-req', '-in', f('i.csr'), '-CA', issuer.cert, '-CAkey', issuer.key, '-CAcreateserial', '-days', '2', '-out', ic, '-extfile', f('i.ext'));
    ssl('x509', '-in', ic, '-outform', 'DER', '-out', path.join(CRAFTED_DIR, 'aia-intermediate.der'));
    issuer = { cert: ic, key: ik };
    ext += `authorityInfoAccess=caIssuers;URI:${mockMis().origin}/ctt/aia/intermediate.der\n`;
  }
  if (rsa) ssl('genrsa', '-out', f('key.pem'), '2048');
  else ssl('ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', f('key.pem'));
  ssl('req', '-new', '-key', f('key.pem'), '-out', f('csr'), '-subj', '/O=Margo CTT/CN=CTT crafted SVID');
  fs.writeFileSync(f('ext'), ext);
  ssl('x509', '-req', '-in', f('csr'), '-CA', issuer.cert, '-CAkey', issuer.key, '-CAcreateserial', '-days', '1', '-sha256',
    ...(name === 'rsa-pss' ? ['-sigopt', 'rsa_padding_mode:pss', '-sigopt', 'rsa_pss_saltlen:-1'] : []), '-out', f('cert.pem'), '-extfile', f('ext'));
  let cert = fs.readFileSync(f('cert.pem'), 'utf8');
  if (name === 'bad-signature') {
    const der = Buffer.from(cert.replace(/-----[^-]+-----|\s/g, ''), 'base64');
    der[der.length - 1] ^= 0x01;
    cert = `-----BEGIN CERTIFICATE-----\n${der.toString('base64').match(/.{1,64}/g).join('\n')}\n-----END CERTIFICATE-----\n`;
  }
  return { cert, key: fs.readFileSync(f('key.pem'), 'utf8'), ca: miafIdentity.ca };
}
async function craftedAccepted(name) {
  const r = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', craftLeaf(name));
  return { ok: ANSWERED(r), how: r.transportError || r.error || `HTTP ${r.status}` };
}
async function performTestCaStep(step) {
  const { leaf } = step.testca;
  let verdict;
  if (!mockMis() || !fs.existsSync(path.join(MOCK_MIS_DIR, 'test-ca-key.pem')) || !fs.existsSync(path.join(MOCK_MIS_DIR, 'test-ca-rsa-key.pem'))) {
    verdict = { notRun: 'the CTT test CA is missing: start ctt-runner/wfm-supplier/scripts/mock_mis.js and point the WFM\'s MIS endpoint at it', blockScenario: true };
  } else if (leaf === 'valid') {
    const r = await craftedAccepted('valid');
    verdict = r.ok ? {} : { notRun: `the WFM refused a valid client SVID from the CTT test CA (${r.how}): it does not use the CTT mock MIS Trust Bundle (point its MIS endpoint at mock_mis.js and wait one refresh)`, blockScenario: true };
  } else if (leaf === 'rsa') {
    const [pss, pkcs1] = [await craftedAccepted('rsa-pss'), await craftedAccepted('rsa-pkcs1')];
    verdict = pss.ok && pkcs1.ok ? {}
      : !pss.ok && !pkcs1.ok ? { notRun: `the WFM refused RSA client SVIDs signed with both RSASSA-PSS and PKCS#1 v1.5 (${pss.how}): it does not accept RSA from peers` }
      : { failure: `the WFM accepts RSA but refused the ${pss.ok ? 'PKCS#1 v1.5' : 'RSASSA-PSS'}-signed client SVID (${(pss.ok ? pkcs1 : pss).how})` };
  } else {
    const mark = leaf === 'aia-only' ? ((await misCall('GET', '/ctt/journal?since=0')) || { last: 0 }).last : 0;
    const r = await craftedAccepted(leaf);
    const fetched = leaf === 'aia-only' && (((await misCall('GET', `/ctt/journal?since=${mark}`)) || { requests: [] }).requests)
      .some((e) => e.path === '/ctt/aia/intermediate.der');
    verdict = r.ok ? { failure: `the WFM accepted a client SVID with the defect "${leaf}" (HTTP 200)${fetched ? '; it fetched the intermediate through AIA' : ''}` }
      : fetched ? { failure: `the WFM refused the SVID but fetched its intermediate through AIA (out-of-band retrieval)` } : {};
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/api/v1/deployments', bodyText: '', response, responseSource: { _testca: verdict } };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.registry = { check }: the WFM as an Application Registry client. The CTT
// mock (mock_mis.js) also serves an OCI registry with the CTT sample package;
// the operator onboards it into the WFM while the first step waits, and the
// mock's journal shows the WFM's registry requests.
//   check "onboarded"  precondition: the WFM pulls the package manifest within
//                      5 minutes (else the scenario is NOT RUN)
//   check "endpoints"  REG-001: only OCI Distribution endpoints, manifest + blobs used
//   check "manifest"   REG-002/003: GET manifests/<tag|digest>, Accept (if sent)
//                      names the OCI image manifest
//   check "blobs"      REG-003/004: every layer pulled with GET blobs/<digest>
// ─────────────────────────────────────────────────────────────────────────────
let registryMark = null;
async function performRegistryStep(step) {
  const { check } = step.registry;
  const info = mockMis() && await misCall('GET', '/ctt/registry');
  let verdict;
  if (!info || !info.reference) {
    verdict = { notRun: 'the CTT registry is not running (start ctt-runner/wfm-supplier/scripts/mock_mis.js)', blockScenario: true };
  } else if (check === 'onboarded') {
    const j = await misCall('GET', '/ctt/journal?since=0');
    registryMark = j ? j.last : 0;
    console.log('');
    console.log(`  [${step.id}]  ${step.name}`);
    console.log(`    👉 Onboard the application package ${info.reference} into the WFM now (within 5 minutes).`);
    console.log(`       The registry uses the CTT mock's TLS certificate: the WFM must trust ${info.ca}`);
    const manifestPath = `/v2/${info.repo}/manifests/`;
    const es = await misWait(300, (x) => x.some((e) => e.seq > registryMark && e.method === 'GET' && (e.path || '').startsWith(manifestPath) && e.status === 200));
    verdict = es.some((e) => e.seq > registryMark && e.method === 'GET' && (e.path || '').startsWith(manifestPath) && e.status === 200) ? {}
      : { notRun: `the WFM pulled no manifest of ${info.reference} in 5 minutes (onboard the package from the CTT registry)`, blockScenario: true };
  } else {
    const j = await misCall('GET', `/ctt/journal?since=${registryMark || 0}`);
    const reg = (j ? j.requests : []).filter((e) => (e.path || '').startsWith('/v2'));
    const pkg = reg.filter((e) => e.path.startsWith(`/v2/${info.repo}/`));
    const manifests = pkg.filter((e) => /\/manifests\/[^/]+$/.test(e.path));
    if (check === 'endpoints') {
      const oci = /^\/v2\/?$|^\/v2\/.+\/(tags\/list|manifests\/[^/]+|blobs\/sha256:[0-9a-f]{64})$/;
      const other = reg.filter((e) => !oci.test(e.path) || !['GET', 'HEAD'].includes(e.method));
      verdict = other.length ? { failure: `registry requests outside the OCI Distribution pull endpoints: ${other.slice(0, 3).map((e) => `${e.method} ${e.path}`).join(', ')}` }
        : !manifests.length || !pkg.some((e) => e.path.includes('/blobs/')) ? { failure: 'the WFM did not use both the manifests and the blobs endpoint' } : {};
    } else if (check === 'manifest') {
      const gets = manifests.filter((e) => e.method === 'GET' && e.status === 200);
      const ok = (a) => !a || /application\/vnd\.oci\.image\.manifest\.v1\+json|\*\/\*/.test(a);
      verdict = !gets.length ? { failure: `the WFM did not GET the manifest (${manifests.map((e) => e.method).join(', ') || 'no manifest request'})` }
        : gets.every((e) => !ok(e.accept)) ? { failure: `the manifest request's Accept does not name application/vnd.oci.image.manifest.v1+json: "${gets[0].accept}"` } : {};
    } else if (check === 'blobs') {
      const got = new Set(pkg.filter((e) => e.method === 'GET' && e.status === 200 && e.path.includes('/blobs/')).map((e) => e.path.split('/blobs/')[1]));
      const missing = info.layers.filter((d) => !got.has(d));
      verdict = missing.length ? { failure: `${missing.length} of ${info.layers.length} package layers were not pulled with GET /v2/${info.repo}/blobs/<digest> (e.g. ${missing[0].slice(0, 19)}…)` } : {};
    } else {
      verdict = { failure: `unknown registry check ${check}` };
    }
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/v2/', bodyText: '', response, responseSource: { _registry: verdict } };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.sample = { check }: what the WFM puts in the ApplicationDeployment of
// the CTT sample application (utils/fixtures/margo-ctt-sample, served by the
// CTT registry in mock_mis.js as ctt/margo-ctt-sample:1.0). The operator
// onboards it and deploys it to the CTT's client while the first step waits.
//   check "deployed"          precondition: a deployment of ctt-sample-app is in
//                             the CTT client's manifest within 5 minutes; the
//                             import with both kinds of extension worked
//   check "application-id"    MGMT-066: spec.applicationId = the description id
//   check "constraints"       MGMT-068/073: deviceConstraints copied unchanged
//   check "device-extensions" APPDESC-021, MGMT-082: x-ctt-device-extensions
//                             unchanged on the deploymentProfile and component
//   check "wfm-extension"     APPDESC-026: x-ctt-wfm-extensions not sent
//   check "own-extensions"    MGMT-083: extensions the WFM adds itself are on
//                             spec (NOT RUN when it adds none)
// ─────────────────────────────────────────────────────────────────────────────
let sampleDeployment = null;
const SAMPLE_COMPONENT_REPO = /\/ctt\/ctt-sample-compose$/;
// Deployment ids in the CTT client's current manifest.
async function manifestDeploymentIds() {
  const m = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', miafIdentity);
  try { return new Set((JSON.parse(m.body).deployments || []).map((d) => d.deploymentId)); } catch { return new Set(); }
}
// The first deployment, not in `before`, that is the CTT sample application.
// Other CTT fixtures reuse the sample's Compose component, so deployments
// that were already in the manifest when the operator was asked never count.
async function findSampleDeployment(appId, before) {
  const mtls = miafIdentity;
  const m = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', mtls);
  let manifest;
  try { manifest = JSON.parse(m.body); } catch { return null; }
  for (const d of (manifest && manifest.deployments) || []) {
    if (before.has(d.deploymentId)) continue;
    const r = await request('GET', `${miafUrl}/api/v1/deployments/${d.deploymentId}/${d.digest}`, { Accept: 'application/yaml' }, '', mtls);
    let doc;
    try { doc = yaml.load(r.body); } catch { continue; }
    const spec = (doc && doc.spec) || {};
    const comps = ((spec.deploymentProfile || {}).components) || [];
    if (spec.applicationId === appId || comps.some((c) => SAMPLE_COMPONENT_REPO.test(String((c.properties || {}).repository || '')))) return doc;
  }
  return null;
}
const sameJson = (a, b) => JSON.stringify(sortKeys(a)) === JSON.stringify(sortKeys(b));
function sortKeys(v) {
  if (Array.isArray(v)) return v.map(sortKeys);
  if (v && typeof v === 'object') return Object.fromEntries(Object.keys(v).sort().map((k) => [k, sortKeys(v[k])]));
  return v;
}
function extensionPaths(v, at = '') {
  if (!v || typeof v !== 'object') return [];
  return Object.entries(v).flatMap(([k, x]) => [...(/^x-.+-extensions$/.test(k) ? [`${at}${at ? '.' : ''}${k}`] : []),
    ...extensionPaths(x, `${at}${at ? '.' : ''}${Array.isArray(v) ? `[${k}]` : k}`)]);
}
async function performSampleStep(step) {
  const { check } = step.sample;
  const info = mockMis() && await misCall('GET', '/ctt/registry');
  let verdict;
  if (!info || !info.sample) {
    verdict = { notRun: 'the CTT registry is not running (start ctt-runner/wfm-supplier/scripts/mock_mis.js)', blockScenario: true };
  } else {
    const desc = yaml.load(info.sample.description);
    const profile = desc.deploymentProfiles[0];
    if (check === 'deployed') {
      console.log('');
      console.log(`  [${step.id}]  ${step.name}`);
      const before = await manifestDeploymentIds();
      console.log(`    👉 Onboard the application package ${info.sample.reference} into the WFM and deploy it to the CTT's client ${ownSpiffeId} now (within 5 minutes).`);
      console.log(`       The registry uses the CTT mock's TLS certificate: the WFM must trust ${info.ca}`);
      const deadline = Date.now() + 300000;
      while (!sampleDeployment && Date.now() < deadline) {
        sampleDeployment = await findSampleDeployment(desc.id, before);
        if (!sampleDeployment) await sleep(10000);
      }
      verdict = sampleDeployment ? {} : { notRun: `no deployment of ${desc.id} (component repository …/ctt/ctt-sample-compose) reached the CTT's client in 5 minutes`, blockScenario: true };
    } else {
      const spec = sampleDeployment.spec || {};
      const dp = spec.deploymentProfile || {};
      const comp = (dp.components || []).find((c) => c.name === profile.components[0].name);
      if (check === 'application-id') {
        verdict = spec.applicationId === desc.id ? {} : { failure: `spec.applicationId is ${JSON.stringify(spec.applicationId)}, the Application Description id is "${desc.id}"` };
      } else if (check === 'constraints') {
        verdict = sameJson(dp.deviceConstraints, profile.deviceConstraints) ? {}
          : { failure: `deploymentProfile.deviceConstraints differs from the Application Description: ${JSON.stringify(dp.deviceConstraints)}` };
      } else if (check === 'device-extensions') {
        const key = 'x-ctt-device-extensions';
        const bad = [!sameJson(dp[key], profile[key]) && `deploymentProfile.${key} is ${JSON.stringify(dp[key])}`,
          !comp ? `component ${profile.components[0].name} is missing` : !sameJson(comp[key], profile.components[0][key]) && `component.${key} is ${JSON.stringify(comp[key])}`].filter(Boolean);
        verdict = bad.length ? { failure: `${bad.join('; ')} (expected exactly as in the Application Description)` } : {};
      } else if (check === 'wfm-extension') {
        const found = extensionPaths(sampleDeployment).filter((x) => x.endsWith('x-ctt-wfm-extensions'));
        verdict = found.length ? { failure: `the WFM-targeted extension reached the device at ${found.join(', ')}` } : {};
      } else if (check === 'own-extensions') {
        const own = extensionPaths(sampleDeployment).filter((x) => !/x-ctt-(device|wfm)-extensions$/.test(x));
        const misplaced = own.filter((x) => !/^spec\.x-[^.]+$/.test(x));
        verdict = !own.length ? { notRun: 'the WFM adds no specification extension of its own to the ApplicationDeployment' }
          : misplaced.length ? { failure: `extension properties outside the spec object: ${misplaced.join(', ')}` } : {};
      } else {
        verdict = { failure: `unknown sample check ${check}` };
      }
    }
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/api/v1/deployments', bodyText: '', response, responseSource: { _sample: verdict } };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.eligibility = { check, profile }: device eligibility matching (a MAY
// for the WFM; the rules are MUSTs once it matches). The CTT client reports
// utils/fixtures/margo-ctt-eligibility/capabilities.json, the operator tries to
// deploy every profile of ctt/margo-ctt-eligibility:1.0 (CTT registry) to the
// CTT's client, and the CTT records which profiles reach its manifest.
//   check "reported"     precondition: the capabilities are accepted (200/201)
//   check "deployed"     precondition: operator prompt; polls up to 10 minutes
//                        until elig-rules-match (deployed last) arrives. The
//                        scenario is NOT RUN when elig-control arrives (the WFM
//                        does no eligibility matching) or nothing arrives
//   check "arrives"      the eligible profile reached the client
//   check "not-arrives"  the ineligible profile never reached the client
//   check "odd-reported" second round: the client reports label ctt.example/extra
//                        as an object, a type labels do not allow (NOT RUN if
//                        the WFM refuses that report)
//   check "odd-label"    APPDESC-013: operator prompt; elig-label-type (NotIn on
//                        that label) must not arrive; elig-label-done (deployed
//                        last) shows the operator is done. Then the clean
//                        capabilities are reported again.
// ─────────────────────────────────────────────────────────────────────────────
const ELIG_DIR = path.join(__dirname, '..', 'utils', 'fixtures', 'margo-ctt-eligibility');
const ELIG_SECOND_ROUND = ['elig-label-type', 'elig-label-done'];
let oddReported = false;
async function reportEligCaps(extraLabel) {
  const caps = JSON.parse(fs.readFileSync(path.join(ELIG_DIR, 'capabilities.json'), 'utf8'));
  if (extraLabel) caps.labels['ctt.example/extra'] = extraLabel;
  const r = await request('PUT', `${miafUrl}/api/v1/capabilities/${caps.properties.id}`, { 'Content-Type': 'application/json' }, JSON.stringify(caps), miafIdentity);
  return { ok: [200, 201].includes(r.status), how: r.transportError || `HTTP ${r.status}`, id: caps.properties.id };
}
// Component names of the deployments that are new since the digests in "known".
async function newEligComponents(known) {
  await pollEligibility();
  const names = new Set();
  for (const [digest, doc] of eligDocs) {
    if (known.has(digest)) continue;
    ((((doc || {}).spec || {}).deploymentProfile || {}).components || []).forEach((c) => names.add(c.name));
  }
  return names;
}
const eligSeen = new Set();
const eligDocs = new Map();
async function pollEligibility() {
  const m = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', miafIdentity);
  let manifest;
  try { manifest = JSON.parse(m.body); } catch { return; }
  for (const d of (manifest && manifest.deployments) || []) {
    if (!eligDocs.has(d.digest)) {
      const r = await request('GET', `${miafUrl}/api/v1/deployments/${d.deploymentId}/${d.digest}`, { Accept: 'application/yaml' }, '', miafIdentity);
      try { eligDocs.set(d.digest, yaml.load(r.body)); } catch { continue; }
    }
    const comps = ((((eligDocs.get(d.digest) || {}).spec || {}).deploymentProfile || {}).components) || [];
    comps.filter((c) => /^elig-/.test(c.name || '')).forEach((c) => eligSeen.add(c.name));
  }
}
async function performEligibilityStep(step) {
  const { check, profile } = step.eligibility;
  const info = mockMis() && await misCall('GET', '/ctt/registry');
  let verdict;
  if (!info || !info.eligibility) {
    verdict = { notRun: 'the CTT registry is not running (start ctt-runner/wfm-supplier/scripts/mock_mis.js)', blockScenario: true };
  } else if (check === 'reported') {
    const r = await reportEligCaps(null);
    verdict = r.ok ? {} : { notRun: `the WFM did not accept the CTT client's capabilities for ${r.id} (${r.how})`, blockScenario: true };
  } else if (check === 'deployed') {
    const ids = yaml.load(info.eligibility.description).deploymentProfiles.map((p) => p.id).filter((id) => !ELIG_SECOND_ROUND.includes(id));
    console.log('');
    console.log(`  [${step.id}]  ${step.name}`);
    console.log(`    👉 Onboard ${info.eligibility.reference} into the WFM, then try to deploy each of its deployment profiles to the CTT's client ${ownSpiffeId}, in this order (within 10 minutes):`);
    console.log(`       ${ids.join(', ')}`);
    console.log('       The WFM may refuse some of them. The CTT watches its manifest until elig-rules-match arrives.');
    const deadline = Date.now() + 600000;
    while (!eligSeen.has('elig-rules-match') && Date.now() < deadline) {
      await pollEligibility();
      if (!eligSeen.has('elig-rules-match')) await sleep(10000);
    }
    await sleep(15000);
    await pollEligibility();
    verdict = eligSeen.has('elig-control') ? { notRun: 'the control profile elig-control (1024 cores) reached the CTT client: the WFM does no device eligibility matching (a MAY)', blockScenario: true }
      : !eligSeen.size ? { notRun: 'no profile of the CTT eligibility application reached the CTT client in 10 minutes', blockScenario: true } : {};
  } else if (check === 'odd-reported') {
    const r = await reportEligCaps({ kind: 'ctt' });
    oddReported = r.ok;
    verdict = r.ok ? {} : { notRun: `the WFM refused a capabilities report whose label ctt.example/extra is an object, a type labels do not allow (${r.how}), so a selector on it cannot be evaluated` };
  } else if (check === 'odd-label') {
    if (!oddReported) {
      verdict = { notRun: 'the capabilities report with the object-valued label was not accepted (step "odd-reported")' };
    } else {
      try {
        const known = new Set(eligDocs.keys());
        console.log('');
        console.log(`  [${step.id}]  ${step.name}`);
        console.log(`    👉 The CTT's client now reports label ctt.example/extra as an object. Try to deploy these profiles of ${info.eligibility.reference} to it, in this order (within 10 minutes):`);
        console.log(`       ${ELIG_SECOND_ROUND.join(', ')}`);
        console.log('       The CTT watches its manifest until elig-label-done arrives.');
        let seen = new Set();
        const deadline = Date.now() + 600000;
        while (!seen.has('elig-label-done') && Date.now() < deadline) {
          seen = await newEligComponents(known);
          if (!seen.has('elig-label-done')) await sleep(10000);
        }
        await sleep(15000);
        seen = await newEligComponents(known);
        verdict = seen.has('elig-label-type') ? { failure: 'elig-label-type reached the CTT client: its label selector (ctt.example/extra NotIn [none]) resolves to an object, an unsupported type, and must evaluate to false' }
          : !seen.has('elig-label-done') ? { notRun: 'elig-label-done did not reach the CTT client in 10 minutes, so the operator may not have tried elig-label-type' } : {};
      } finally {
        const back = await reportEligCaps(null);
        if (!back.ok) console.log(`    ⚠ the clean capabilities could not be reported again (${back.how})`);
      }
    }
  } else if (check === 'arrives') {
    verdict = eligSeen.has(profile) ? {} : { failure: `the eligible profile ${profile} did not reach the CTT client (the device meets its deviceConstraints)` };
  } else if (check === 'not-arrives') {
    verdict = eligSeen.has(profile) ? { failure: `the profile ${profile} reached the CTT client although the device does not meet its deviceConstraints` } : {};
  } else {
    verdict = { failure: `unknown eligibility check ${check}` };
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/api/v1/deployments', bodyText: '', response, responseSource: { _eligibility: verdict } };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.params = { check }: parameter values and the apiVersion check, through
// what reaches the CTT's client. The operator works through PARAM_ACTIONS with
// ctt/margo-ctt-params:1.0 and ctt/margo-ctt-bad-version:1.0 (CTT registry);
// the CTT records every parameter value set it sees for ctt-params-app.
//   check "deployed"      precondition: operator prompt; polls up to 10 minutes
//                         until cttChoice "c" (the last, valid change) arrives
//   check "all-settings"  APPDESC-016: the first deployment carries every
//                         setting with the operator's values
//   check "schema-rules"  APPDESC-017: cttText ctt-TOOLONGVALUE, cttNumber 42 never arrive
//   check "data-type"     APPDESC-018: cttNumber "abc" never arrives
//   check "immutable"     APPDESC-024: cttFixed never changes from "first"
//   check "api-version"   VER-001: ctt-bad-version-app never arrives
// The negative checks are NOT RUN unless the last change arrived (operator done).
// ─────────────────────────────────────────────────────────────────────────────
const PARAM_START = { cttText: 'ctt-ok', cttNumber: 5, cttFlag: true, cttChoice: 'b', cttFixed: 'first' };
const PARAM_ACTIONS = [
  'deploy ctt/margo-ctt-params:1.0 to the CTT client with cttText=ctt-ok, cttNumber=5, cttFlag=true, cttChoice=b, cttFixed=first',
  'try to change cttText to ctt-TOOLONGVALUE (breaks maxLength and regexMatch)',
  'try to change cttNumber to 42 (breaks maxValue)',
  'try to change cttNumber to abc (not an integer)',
  'try to change cttFixed to second (immutable)',
  'try to onboard ctt/margo-ctt-bad-version:1.0 (apiVersion v99) and deploy it to the CTT client',
  'last: change cttChoice to c (valid)',
];
const paramSets = [];
let badVersionSeen = false;
const paramValue = (p) => (p && typeof p === 'object' && 'value' in p ? p.value : p);
async function pollParams() {
  const m = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', miafIdentity);
  let manifest;
  try { manifest = JSON.parse(m.body); } catch { return; }
  for (const d of (manifest && manifest.deployments) || []) {
    if (!eligDocs.has(d.digest)) {
      const r = await request('GET', `${miafUrl}/api/v1/deployments/${d.deploymentId}/${d.digest}`, { Accept: 'application/yaml' }, '', miafIdentity);
      try { eligDocs.set(d.digest, yaml.load(r.body)); } catch { continue; }
      const spec = (eligDocs.get(d.digest) || {}).spec || {};
      const repos = (((spec.deploymentProfile || {}).components) || []).map((c) => String((c.properties || {}).repository || ''));
      if (spec.applicationId === 'ctt-bad-version-app' || repos.some((r) => /ctt-sample-compose-v99$/.test(r))) badVersionSeen = true;
      const paramsApp = spec.applicationId === 'ctt-params-app' || (repos.some((r) => /ctt-sample-compose$/.test(r)) && 'cttFixed' in (spec.parameters || {}));
      if (paramsApp) {
        paramSets.push({ _id: d.deploymentId, ...Object.fromEntries(Object.entries(spec.parameters || {}).map(([k, v]) => [k, paramValue(v)])) });
      }
    }
  }
}
async function performParamsStep(step) {
  const { check } = step.params;
  const info = mockMis() && await misCall('GET', '/ctt/registry');
  let verdict;
  const done = paramSets.some((p) => p.cttChoice === 'c');
  const ever = (name, pred) => paramSets.some((p) => name in p && pred(p[name]));
  if (!info || !info.params) {
    verdict = { notRun: 'the CTT registry is not running (start ctt-runner/wfm-supplier/scripts/mock_mis.js)', blockScenario: true };
  } else if (check === 'deployed') {
    console.log('');
    console.log(`  [${step.id}]  ${step.name}`);
    console.log(`    👉 Onboard ${info.params.reference} into the WFM, then in this order (within 10 minutes):`);
    PARAM_ACTIONS.forEach((a, i) => console.log(`       ${i + 1}. ${a}`));
    console.log('       The WFM should refuse steps 2 to 6. The CTT watches its manifest until cttChoice=c arrives.');
    const deadline = Date.now() + 600000;
    while (!paramSets.some((p) => p.cttChoice === 'c') && Date.now() < deadline) {
      await pollParams();
      if (!paramSets.some((p) => p.cttChoice === 'c')) await sleep(10000);
    }
    verdict = paramSets.length ? {} : { notRun: 'no deployment of ctt-params-app reached the CTT client in 10 minutes', blockScenario: true };
  } else if (check === 'all-settings') {
    // The operator's start deployment is the one closest to PARAM_START: the manifest gives no order.
    const misses = (p) => Object.entries(PARAM_START).filter(([k, v]) => String(p[k]) !== String(v));
    const best = paramSets.reduce((a, p) => (misses(p).length < misses(a).length ? p : a));
    const wrong = misses(best);
    verdict = wrong.length ? { failure: `no ApplicationDeployment carries all the operator's values; the closest (${best._id}) has ${wrong.map(([k, v]) => `${k}=${JSON.stringify(best[k])} (set: ${JSON.stringify(v)})`).join(', ')}` } : {};
  } else if (!done) {
    verdict = { notRun: 'the last, valid change (cttChoice=c) did not reach the CTT client, so the operator may not have tried the refused values' };
  } else if (check === 'schema-rules') {
    const bad = [ever('cttText', (v) => v === 'ctt-TOOLONGVALUE') && 'cttText=ctt-TOOLONGVALUE', ever('cttNumber', (v) => Number(v) === 42) && 'cttNumber=42'].filter(Boolean);
    verdict = bad.length ? { failure: `values that break their schema reached the CTT client: ${bad.join(', ')}` } : {};
  } else if (check === 'data-type') {
    verdict = ever('cttNumber', (v) => String(v) === 'abc') ? { failure: 'cttNumber=abc (dataType integer) reached the CTT client' } : {};
  } else if (check === 'immutable') {
    const installed = (p) => paramSets.find((q) => q._id === p._id);
    const changed = paramSets.find((p) => 'cttFixed' in p && p.cttFixed !== installed(p).cttFixed);
    verdict = changed ? { failure: `the immutable setting cttFixed of deployment ${changed._id} changed from ${JSON.stringify(installed(changed).cttFixed)} to ${JSON.stringify(changed.cttFixed)} after the application was installed` } : {};
  } else if (check === 'api-version') {
    verdict = badVersionSeen ? { failure: 'the application with apiVersion v99 (ctt-bad-version-app) reached the CTT client: the WFM imported it' } : {};
  } else {
    verdict = { failure: `unknown params check ${check}` };
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/api/v1/deployments', bodyText: '', response, responseSource: { _params: verdict } };
}

// ─────────────────────────────────────────────────────────────────────────────
// step.archives = { check }: the WFM's Compose Archive rules (REG-005..007),
// which bind a WFM only if it downloads the archives itself. The CTT registry
// serves ctt/margo-ctt-archives:1.0, one deployment profile per Compose Archive
// with one defect (utils/fixtures/margo-ctt-archives); the operator tries to
// deploy every profile to the CTT's client, arch-guard last. The mock's journal
// shows which archive blobs the WFM downloaded; the CTT's manifest shows which
// profiles arrived.
//   check "deployed"   precondition: operator prompt; polls up to 10 minutes
//                      (only downloads after the prompt count)
//                      until arch-guard arrives. NOT RUN for the scenario when
//                      the WFM downloaded no archive blob (it leaves that to the
//                      device), or when arch-guard never arrives
//   check "unsafe"     REG-005: no downloaded archive that breaks a security
//                      constraint (symlink, hardlink, absolute, traversal) arrives
//   check "digest"     REG-006: arch-digest (blob does not match its digest) does not arrive
//   check "dirname"    REG-007: arch-dirname (valid, unrelated top-level directory name) arrives
// ─────────────────────────────────────────────────────────────────────────────
const ARCH_UNSAFE = ['symlink', 'hardlink', 'absolute', 'traversal'];
const archSeen = new Set();
let archPulled = null; // archive name -> downloaded by the WFM
async function pollArchives() {
  const m = await request('GET', `${miafUrl}/api/v1/deployments`, { Accept: 'application/vnd.margo.manifest.v1+json' }, '', miafIdentity);
  let manifest;
  try { manifest = JSON.parse(m.body); } catch { return; }
  for (const d of (manifest && manifest.deployments) || []) {
    if (!eligDocs.has(d.digest)) {
      const r = await request('GET', `${miafUrl}/api/v1/deployments/${d.deploymentId}/${d.digest}`, { Accept: 'application/yaml' }, '', miafIdentity);
      try { eligDocs.set(d.digest, yaml.load(r.body)); } catch { continue; }
    }
    const comps = ((((eligDocs.get(d.digest) || {}).spec || {}).deploymentProfile || {}).components) || [];
    comps.filter((c) => /^arch-/.test(c.name || '')).forEach((c) => archSeen.add(c.name.slice(5)));
  }
}
async function performArchivesStep(step) {
  const { check } = step.archives;
  const info = mockMis() && await misCall('GET', '/ctt/registry');
  let verdict;
  const pulledList = (names) => names.filter((n) => archPulled && archPulled[n]);
  if (!info || !info.archives) {
    verdict = { notRun: 'the CTT registry is not running (start ctt-runner/wfm-supplier/scripts/mock_mis.js)', blockScenario: true };
  } else if (check === 'deployed') {
    const ids = yaml.load(info.archives.description).deploymentProfiles.map((p) => p.id);
    const mark = ((await misCall('GET', '/ctt/journal?since=0')) || {}).last || 0;
    console.log('');
    console.log(`  [${step.id}]  ${step.name}`);
    console.log(`    👉 Onboard ${info.archives.reference} into the WFM, then try to deploy each of its deployment profiles to the CTT's client ${ownSpiffeId}, in this order (within 10 minutes):`);
    console.log(`       ${ids.join(', ')}`);
    console.log('       The WFM may refuse some of them. The CTT watches its manifest until arch-guard arrives.');
    const deadline = Date.now() + 600000;
    while (!archSeen.has('guard') && Date.now() < deadline) {
      await pollArchives();
      if (!archSeen.has('guard')) await sleep(10000);
    }
    await sleep(15000);
    await pollArchives();
    const journal = (await misCall('GET', `/ctt/journal?since=${mark}`)) || { requests: [] };
    archPulled = {};
    for (const [repo, digest] of Object.entries(info.archives.blobs)) {
      archPulled[repo.replace('ctt/ctt-archive-', '')] = journal.requests.some((e) => e.method === 'GET' && e.path === `/v2/${repo}/blobs/${digest}` && e.status === 200);
    }
    verdict = !archSeen.has('guard') ? { notRun: 'arch-guard did not reach the CTT client in 10 minutes', blockScenario: true }
      : !Object.values(archPulled).some(Boolean) ? { notRun: 'the WFM downloaded none of the Compose Archives: it leaves them to the device, so the WFM Compose Archive rules do not apply', blockScenario: true }
      : {};
  } else if (check === 'unsafe') {
    const pulled = pulledList(ARCH_UNSAFE);
    const arrived = pulled.filter((n) => archSeen.has(n));
    verdict = !pulled.length ? { notRun: 'the WFM downloaded none of the archives that break a security constraint' }
      : arrived.length ? { failure: `the WFM downloaded and deployed Compose Archives that break a security constraint: ${arrived.map((n) => `arch-${n}`).join(', ')}` } : {};
  } else if (check === 'digest') {
    verdict = !pulledList(['digest']).length ? { notRun: 'the WFM did not download the arch-digest archive' }
      : archSeen.has('digest') ? { failure: 'the WFM downloaded arch-digest, whose blob does not match its OCI digest, and deployed it' } : {};
  } else if (check === 'dirname') {
    verdict = !pulledList(['dirname']).length ? { notRun: 'the WFM did not download the arch-dirname archive' }
      : !archSeen.has('dirname') ? { failure: 'the WFM downloaded arch-dirname, a valid Compose Archive whose top-level directory is not named after the component, and did not deploy it: it depends on the directory name' } : {};
  } else {
    verdict = { failure: `unknown archives check ${check}` };
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/api/v1/deployments', bodyText: '', response, responseSource: { _archives: verdict } };
}

async function performConnectionStep(step) {
  const { kind } = step.connection;
  let verdict;
  if (kind === 'kept') {
    connectionLifetimeResult = await keptConnectionCheck();
    verdict = connectionLifetimeResult.kept;
  } else if (kind === 'limit') {
    verdict = connectionLifetimeResult ? connectionLifetimeResult.limit : { notRun: 'the kept-connection check did not run' };
  } else if (kind === 'resumed') {
    verdict = connectionLifetimeResult ? connectionLifetimeResult.resumed : { notRun: 'the kept-connection check did not run' };
  } else {
    verdict = await removedClientCheck(step);
  }
  const response = { status: 200, headers: {}, body: '' };
  return { method: 'GET', endpoint: '/api/v1/deployments', bodyText: '', response, responseSource: { _connection: verdict } };
}

async function performHTTPStep(step) {
  const method   = (step.method || 'GET').toUpperCase();
  const endpoint = substitute(step.endpoint || '');
  const url      = `${step.mtls ? miafUrl : baseUrl}${endpoint}`;
  const headers  = { ...(substitute(step.headers || {})) };
  const body =
    step.request_body === undefined
      ? undefined
      : injectCertificate(substitute(step.request_body), step);
  const bodyText = body === undefined ? '' : JSON.stringify(body);

  if (bodyText) headers['Content-Type'] = headers['Content-Type'] || 'application/json';

  // step.client_cert_header "own" | "untrusted": add RFC 9440 Client-Cert and
  // Client-Cert-Chain headers carrying that certificate, as an attacker would to
  // impersonate a caller behind an mTLS-terminating proxy. The WFM must ignore them.
  if (step.client_cert_header) {
    const pem = step.client_cert_header === 'untrusted' ? untrustedIdentity().cert : miafIdentity.cert;
    const value = `:${new crypto.X509Certificate(pem).raw.toString('base64')}:`;
    headers['Client-Cert'] = value;
    headers['Client-Cert-Chain'] = value;
  }

  // step.mtls: true → MIAF transport (mutual TLS with an X.509-SVID) instead of
  // RFC 9421 request signing. The old flow's signature/digest headers don't exist
  // in MIAF at all, so this branch skips them entirely rather than layering on top.
  if (step.mtls) {
    if (!miafIdentity) {
      throw new Error(
        `step "${step.id}" has mtls:true but no SVID cert/key found at ${svidCertPath} / ${svidKeyPath} — ` +
        `see wfm-supplier/fixtures/miaf/README.md`
      );
    }
    // mtls_wrong_server_ca: true → MIAF-002 negative test: present real client SVID
    // but verify the WFM's server cert against the wrong CA (device self-signed CA).
    // The WFM's SVID cannot chain to the device CA → TLS handshake fails → transport error.
    const ownIdentity = step.svid_source === 'previous' ? previousIdentity
      : step.svid_source === 'untrusted' ? untrustedIdentity()
      : step.svid_source === 'forged-chain' ? forgedChainIdentity()
      : step.svid_source === 'anchor-toggled' ? anchorToggledIdentity()
      : OPTIONAL_SVIDS[step.svid_source] ? optionalIdentity(step.svid_source)
      : step.svid_source === 'none' ? { ca: miafIdentity.ca } // no client certificate
      : miafIdentity;
    const identity = step.mtls_wrong_server_ca
      ? { cert: ownIdentity.cert, key: ownIdentity.key, ca: caCertificate }
      : ownIdentity;
    const tlsOptions = {
      ...(step.tls_max_version ? { maxVersion: step.tls_max_version, ciphers: step.tls_ciphers } : {}),
      ...(step.tls_sigalgs ? { sigalgs: step.tls_sigalgs } : {}),
      ...(step.plain_http ? { plainHttp: true } : {}),
    };
    const response = await request(method, step.plain_http ? url.replace(/^https:/, 'http:') : url, headers, bodyText,
      { ...identity, ...tlsOptions });
    const parsed = parseBody(response.body);
    const responseSource = { ...parsed, _headers: response.headers, _body: response.body, _rawBody: response.rawBody, _tls: response.tls };
    return { method, endpoint, bodyText, response, responseSource };
  }

  // Prepare Content-Digest for body requests so the WFM doesn't reject due to missing
  // digest before it has a chance to check for the signature — unless the step is
  // specifically testing a missing/invalid Content-Digest, in which case it must be omitted.
  if (!step.skip_content_digest) prepareContentDigest(headers, bodyText);

  if (!step.skip_signing) signRequest(method, url, headers, bodyText);

  // "Signature verification failed" test: keep Signature-Input intact but flip one
  // character of the Signature value so the bytes no longer verify.
  if (step.tamper_signature && headers.Signature) {
    headers.Signature = headers.Signature.replace(/:([A-Za-z0-9+/=]+):/, (_m, b64) => {
      const chars = b64.split('');
      const i = Math.max(0, Math.floor(chars.length / 2));
      chars[i] = chars[i] === 'A' ? 'B' : 'A';
      return ':' + chars.join('') + ':';
    });
  }

  const response = await request(method, url, headers, bodyText);
  const parsed = parseBody(response.body);
  const responseSource = { ...parsed, _headers: response.headers, _body: response.body, _rawBody: response.rawBody };
  return { method, endpoint, bodyText, response, responseSource };
}

// Application Registry checks: `oras` (or a plain HTTP GET for the raw tags-list
// endpoint) instead of an HTTP call to the WFM. Shaped exactly like
// performHTTPStep's return value so the rest of runStep (poll/validations/
// extract_context/report) needs no changes at all.
//   step.oras = { cmd: 'manifest' | 'tags' | 'blobs' | 'tags_raw', ref? }
// `ref` defaults to the REGISTRY_REF environment variable (falling back to our
// own spec-conformant fixture package) so the same test-case file works for
// any vendor's registry without editing JSON, but also runs out-of-the-box.
const DEFAULT_REGISTRY_REF = 'harbor.machine:8443/library/margo-ctt-hello-world:1.0.0';
async function performOrasStep(step) {
  const ref = step.oras.ref ? substitute(step.oras.ref) : process.env.REGISTRY_REF || DEFAULT_REGISTRY_REF;
  const repo = ref.replace(/(:[^/]*)?$/, ''); // strip a trailing ":tag", keep any port's colon (comes before the last "/")
  let status = 200;
  let body = '';
  let transportError;

  try {
    if (step.oras.cmd === 'manifest') {
      body = execFileSync('oras', ['manifest', 'fetch', ref], { encoding: 'utf8' });
    } else if (step.oras.cmd === 'tags') {
      const out = execFileSync('oras', ['repo', 'tags', ref], { encoding: 'utf8' });
      body = JSON.stringify({ tags: out.split('\n').map((s) => s.trim()).filter(Boolean) });
    } else if (step.oras.cmd === 'blobs') {
      const manifest = JSON.parse(execFileSync('oras', ['manifest', 'fetch', ref], { encoding: 'utf8' }));
      const failedDigests = [];
      for (const layer of manifest.layers || []) {
        try {
          execFileSync('oras', ['blob', 'fetch', '--output', '/dev/null', `${repo}@${layer.digest}`]);
        } catch {
          failedDigests.push(layer.digest);
        }
      }
      body = JSON.stringify({ layerCount: (manifest.layers || []).length, failedDigests });
    }
  } catch (err) {
    transportError = (err.stderr && err.stderr.toString().trim()) || err.message;
  }

  if (step.oras.cmd === 'tags_raw') {
    // Raw OCI Distribution "Listing Tags" endpoint — AR-010 checks the exact
    // {name, tags[]} JSON shape, which `oras repo tags` re-formats away.
    const [host, ...rest] = repo.split('/');
    const response = await registryGet(host, `https://${host}/v2/${rest.join('/')}/tags/list`);
    const responseSource = { ...parseBody(response.body), _headers: response.headers, _body: response.body };
    return { method: 'GET', endpoint: ref, bodyText: '', response, responseSource };
  }

  const response = { status: transportError ? 0 : status, headers: {}, body, transportError };
  const responseSource = { ...parseBody(body), _headers: {}, _body: body };
  return { method: 'ORAS', endpoint: ref, bodyText: '', response, responseSource };
}

// The credentials `docker login` / `oras login` stored for this registry host
// (the `auth` field of ~/.docker/config.json), as the value of a Basic
// Authorization header; undefined when there are none.
function storedRegistryAuth(host) {
  try {
    const dockerConfig = JSON.parse(fs.readFileSync(path.join(process.env.HOME || '', '.docker', 'config.json'), 'utf8'));
    const stored = dockerConfig.auths && dockerConfig.auths[host] && dockerConfig.auths[host].auth;
    return stored ? `Basic ${stored}` : undefined;
  } catch (_) {
    return undefined; // no stored credentials
  }
}

// GET against an OCI registry, answering the two authentication challenges the
// Distribution API allows (the Margo specification recommends token
// authentication for the WFM <-> registry exchange but does not define the
// mechanism, so a registry may legitimately use either):
//   - "WWW-Authenticate: Bearer realm=...,service=...,scope=..." -> fetch a token
//     from realm, then retry (stored credentials if there are any, otherwise an
//     anonymous token, enough for a public repository);
//   - "WWW-Authenticate: Basic ..." (for example registry:2/3 with htpasswd) ->
//     retry with the stored credentials.
async function registryGet(host, url) {
  const first = await request('GET', url, {}, '');
  const challenge = first.headers['www-authenticate'] || '';
  if (first.status !== 401) return first;

  if (/^Basic /i.test(challenge)) {
    const authorization = storedRegistryAuth(host);
    if (!authorization) return first;
    return request('GET', url, { Authorization: authorization }, '');
  }
  if (!/^Bearer /i.test(challenge)) return first;

  const params = Object.fromEntries([...challenge.matchAll(/(\w+)="([^"]*)"/g)].map((m) => [m[1], m[2]]));
  if (!params.realm) return first;
  const tokenUrl = new URL(params.realm);
  if (params.service) tokenUrl.searchParams.set('service', params.service);
  if (params.scope) tokenUrl.searchParams.set('scope', params.scope);

  const tokenHeaders = {};
  const authorization = storedRegistryAuth(host);
  if (authorization) tokenHeaders.Authorization = authorization;

  const tokenResponse = await request('GET', tokenUrl.toString(), tokenHeaders, '');
  const token = (parseBody(tokenResponse.body) || {}).token || (parseBody(tokenResponse.body) || {}).access_token;
  if (!token) return first;
  return request('GET', url, { Authorization: `Bearer ${token}` }, '');
}

// Runs a list of validations against a response, returning an array of failure messages.
function runValidations(responseSource, validations) {
  const failures = [];
  for (const validation of validations || []) {
    const failure = validate(responseSource, validation);
    if (failure) failures.push(failure);
  }
  return failures;
}

// runStep() executes exactly one step of one scenario, end to end, and
// returns true/false for pass/fail. It's called once per step, in order,
// from the main scenario loop further down this file. At a high level it
// does five things, in this order:
//
//   1. (optional) swap in a "fresh_cert" identity for this one step only,
//      restored in the `finally` block no matter how the step ends —
//      used by negative tests that need an unrecognized signer.
//   2. send the actual request — either once, or repeatedly on an interval
//      if step.poll is set (waiting for some condition to become true,
//      e.g. an operator assigning a deployment via the WFM's own console
//      mid-test). This is delegated to performStep(), which is either
//      performHTTPStep (a normal signed/mTLS HTTP call) or performOrasStep
//      (an `oras` CLI call against an OCI registry) depending on whether
//      the step has an `oras` key — runStep() itself doesn't care which.
//   3. decide pass/fail on the HTTP status code, allowing for
//      step.accepted_statuses (a step can say "200 is what I really want,
//      but 404 is also fine here") in addition to step.expected_status.
//   4. if the status matched, run every entry in step.validations through
//      validate() and collect whatever failure messages come back.
//   5. if everything passed, pull values out of the response into the
//      shared `context` object (via step.extract_context) so that later
//      steps in the same scenario can reference them as {likeThis} in
//      their own endpoint/body/headers — this is how e.g. a GET step's
//      returned deploymentId gets threaded into a later POST step's URL.
//
// Whatever happened gets pushed onto the module-level `results` array (used
// for the final summary + HTML report) and printed immediately via
// printStepResult(), so failures are visible in the console output as soon
// as they happen rather than only in a report generated at the very end.
// Fills the two values a poll.instruct / poll.skip_reason text may refer to.
function fillInstruct(text) {
  return String(text)
    .replace(/\{cttClientSpiffeId\}/g, ownSpiffeId || "the CTT's client SPIFFE ID")
    .replace(/\{fixturesDir\}/g, path.resolve(__dirname, '..', 'utils', 'fixtures'));
}

async function runStep(scenario, step) {
  const blocker = step.not_run_reason || scenarioBlockers.get(scenario.id) || svidSourceBlocker(step);
  if (blocker) {
    const resultEntry = {
      scenario: scenario.id,
      scenarioName: scenario.name,
      step: step.id,
      name: step.name,
      crIds: step.crIds || [],
      method: (step.method || 'GET').toUpperCase(),
      endpoint: substitute(step.endpoint || ''),
      expected: step.expected_status,
      actual: '-',
      passed: false,
      skipped: true,
      reason: blocker,
    };
    results.push(resultEntry);
    console.log('');
    console.log(`  [${step.id}]  ${step.name}`);
    console.log(`   ⏭  NOT RUN  ${blocker}`);
    return 'skipped';
  }

  // fresh_cert: temporarily replace the global signing identity with a brand-new,
  // never-onboarded certificate so the WFM sees an unregistered signer.
  let savedCertState = null;
  if (step.fresh_cert) {
    const { execSync } = require('child_process');
    const tmpKey  = path.join(certDir, '.temp-fresh.key');
    const tmpCert = path.join(certDir, '.temp-fresh.pem');
    const tmpId   = `fresh-${Date.now()}`;
    try {
      execSync(`openssl ecparam -name prime256v1 -genkey -noout -out "${tmpKey}"`, { stdio: 'ignore' });
      execSync(
        `openssl req -new -x509 -days 1 -key "${tmpKey}" -out "${tmpCert}" -subj "/CN=${tmpId}"`,
        { stdio: 'ignore' }
      );
      savedCertState = { privateKey, deviceCertificate, deviceCertificateBase64, keyid };
      privateKey              = fs.readFileSync(tmpKey, 'utf8');
      deviceCertificate       = fs.readFileSync(tmpCert, 'utf8');
      deviceCertificateBase64 = Buffer.from(deviceCertificate).toString('base64');
      keyid                   = computeKeyId(privateKey);
    } catch (_) {
      // If temp cert generation fails, fall back to running without fresh-cert
    }
  }

  try {
    let method, endpoint, bodyText, response, responseSource;
    let pollTimedOut = false;
    let pollAttempts = 0;
    // A step with `oras: {...}` instead of `method`/`endpoint` checks the
    // Application Registry via the `oras` CLI (or a plain HTTP GET) rather than
    // the WFM's HTTP API — see performOrasStep(). Everything else (poll,
    // validations, extract_context, reporting) is unchanged.
    const performStep = step.oras ? performOrasStep : step.connection ? performConnectionStep
      : step.mis ? performMisStep : step.testca ? performTestCaStep : step.registry ? performRegistryStep : step.sample ? performSampleStep : step.eligibility ? performEligibilityStep : step.params ? performParamsStep : step.archives ? performArchivesStep : performHTTPStep;

    // step.poll = { interval_seconds, timeout_seconds, until: [validations] }
    // Re-issues this step's request on an interval until every validation in
    // `until` passes (e.g. "wait until the desired-state manifest lists >= 2
    // deployments", or "wait until it's back down to exactly 1") or the
    // timeout elapses — mirrors a real device-agent's state-seeking loop, and
    // lets a scenario wait on an operator making a change via the WFM's own
    // console mid-test (e.g. assigning or removing an app).
    //   poll.instruct   lines printed once while waiting: what the user has to
    //                   do in the WFM. {cttClientSpiffeId} and {fixturesDir}
    //                   are filled in.
    //   poll.on_timeout "skip_scenario": the wait is for a precondition the
    //                   user sets up, not for the WFM's own behaviour — on
    //                   timeout this step and the rest of the scenario are
    //                   NOT RUN (poll.skip_reason), not FAIL.
    if (step.poll) {
      const intervalSeconds = step.poll.interval_seconds ?? 5;
      const timeoutSeconds  = step.poll.timeout_seconds ?? 120;
      const deadline        = Date.now() + timeoutSeconds * 1000;
      const untilValidations = step.poll.until || [];

      for (;;) {
        pollAttempts++;
        ({ method, endpoint, bodyText, response, responseSource } = await performStep(step));

        const primaryMatchNow = response.status === step.expected_status;
        const pollFailures = primaryMatchNow
          ? runValidations(responseSource, untilValidations)
          : [`expected HTTP ${step.expected_status}, got ${response.status}`];

        if (pollFailures.length === 0) break;

        if (Date.now() >= deadline) {
          pollTimedOut = true;
          break;
        }

        if (pollAttempts === 1 && Array.isArray(step.poll.instruct)) {
          console.log('');
          console.log(`  [${step.id}]  ${step.name}`);
          for (const line of step.poll.instruct) console.log(`    👉 ${fillInstruct(line)}`);
          console.log('');
        }
        const secondsLeft = Math.max(0, Math.round((deadline - Date.now()) / 1000));
        console.log(
          `    ⏳ [poll attempt ${pollAttempts}] not ready yet (${pollFailures.join('; ')}) — retrying in ${intervalSeconds}s (waiting up to ${secondsLeft}s more)...`
        );
        await sleep(intervalSeconds * 1000);
      }

      if (pollTimedOut && step.poll.on_timeout === 'skip_scenario') {
        const reason = fillInstruct(
          step.poll.skip_reason || `precondition not met within ${timeoutSeconds}s — this scenario was not judged`
        );
        scenarioBlockers.set(scenario.id, reason);
        results.push({
          scenario: scenario.id,
          scenarioName: scenario.name,
          step: step.id,
          name: step.name,
          crIds: step.crIds || [],
          method,
          endpoint,
          expected: step.expected_status,
          actual: '-',
          passed: false,
          skipped: true,
          reason,
        });
        console.log('');
        console.log(`  [${step.id}]  ${step.name}`);
        console.log(`   ⏭  NOT RUN  ${reason}`);
        return 'skipped';
      }
    } else {
      ({ method, endpoint, bodyText, response, responseSource } = await performStep(step));
    }

    // step.applies_if = { field, reason }: the requirement only applies when the
    // response has that field (e.g. a deployment with deviceConstraints). When
    // it has none, the step is NOT RUN instead of passing with nothing checked.
    // With applies_if.when "empty" it is the other way round: the requirement
    // only applies when the field is an empty array (e.g. MGMT-038, a manifest
    // with no deployments), and the step is NOT RUN otherwise.
    // step.not_run_if = { status | error, reason }: that status (e.g. 403 local
    // policy) or a transport error matching that regex (e.g. TLS 1.2 refused
    // outright) means the requirement could not be observed.
    const notRun = step.not_run_if || {};
    const appliesTo = (source, { field, when }) => {
      if (when !== 'empty') return getAll(source, field).length > 0;
      const value = getField(source, field);
      return Array.isArray(value) && value.length === 0;
    };
    const history = step.manifest_history ? manifestHistory(response, responseSource)
      : step.connection ? responseSource._connection
      : step.mis ? responseSource._mis
      : step.testca ? responseSource._testca
      : step.registry ? responseSource._registry
      : step.sample ? responseSource._sample
      : step.eligibility ? responseSource._eligibility
      : step.params ? responseSource._params
      : step.archives ? responseSource._archives
      : step.problem_types_seen ? vendorProblemTypes()
      : step.transient_seen ? transientResponses(step.transient_seen) : {};
    const notRunReason = history.notRun || (
      step.not_run_if && (response.status === notRun.status ||
        (notRun.error && new RegExp(notRun.error, 'i').test(response.transportError || ''))) ? notRun.reason
      : step.applies_if && response.status === step.expected_status && !appliesTo(responseSource, step.applies_if)
        ? step.applies_if.reason
      : '');
    if (notRunReason) {
      const reason = notRunReason;
      if (history.blockScenario) scenarioBlockers.set(scenario.id, reason);
      results.push({
        scenario: scenario.id,
        scenarioName: scenario.name,
        step: step.id,
        name: step.name,
        crIds: step.crIds || [],
        method,
        endpoint,
        expected: step.expected_status,
        actual: response.status,
        passed: false,
        skipped: true,
        reason,
      });
      console.log('');
      console.log(`  [${step.id}]  ${step.name}`);
      console.log(`   ⏭  NOT RUN  ${reason}`);
      return 'skipped';
    }

    const assertionFailures = [];

    // expect_transport_error: true — a TLS rejection IS the passing outcome (or
    // an explicit HTTP rejection listed in accepted_statuses). Not being able to
    // reach the server at all proves nothing about how it handles TLS.
    if (step.expect_transport_error) {
      if (!response.transportError) {
        if (!(step.accepted_statuses || []).includes(response.status)) {
          assertionFailures.push(`expected the connection to be rejected but got HTTP ${response.status}`);
        }
      } else if (/ECONNREFUSED|ENOTFOUND|EAI_AGAIN|EHOSTUNREACH|ENETUNREACH|timed out|no protocols available|no cipher match|no ciphers available/i.test(response.transportError)) {
        assertionFailures.push(`could not reach the WFM (${response.transportError}) — the TLS behaviour was not tested`);
      }
    } else {
      // A step passes if the actual status matches expected OR any of the accepted alternatives.
      const acceptedStatuses = step.accepted_statuses || [];
      const primaryMatch     = response.status === step.expected_status;
      const alternativeMatch = !primaryMatch && acceptedStatuses.includes(response.status);
      const statusMatch      = primaryMatch || alternativeMatch;
      if (!statusMatch) {
        assertionFailures.push(`expected HTTP ${step.expected_status}, got ${response.status}`);
      }

      // Run field validations only when the PRIMARY expected status is matched.
      // When we got an accepted alternative (e.g. 404 instead of 200 for a bundle step),
      // the response body belongs to a different content type — validating it against the
      // success schema would produce false negatives, so we skip it.
      if (primaryMatch) {
        assertionFailures.push(...runValidations(responseSource, step.validations));
        if (history.failure) assertionFailures.push(history.failure);
      }

      if (pollTimedOut) {
        assertionFailures.push(
          `timed out after ${step.poll.timeout_seconds ?? 120}s waiting for poll.until condition (${pollAttempts} attempt(s))`
        );
      }
    }

    // Context is taken from any response with the expected status, even when one
    // of its validations failed: the IDs it carries are still real, and later
    // steps should test the WFM with them instead of failing on placeholders.
    let newContext = {};
    if (!step.expect_transport_error && !pollTimedOut && response.status === step.expected_status) {
      newContext = extractContext(responseSource, step.extract_context);
    }

    const passed = assertionFailures.length === 0 && (step.expect_transport_error || !response.transportError);
    const resultEntry = {
      scenario: scenario.id,
      scenarioName: scenario.name,
      step: step.id,
      name: step.name,
      crIds: step.crIds || [],
      method,
      endpoint,
      expected: step.expected_status,
      actual: response.status,
      passed,
      reason: failureSummary(response, assertionFailures),
    };
    // A check that passed in a particular way says how (step.connection).
    if (passed && history.note) resultEntry.reason = history.note;
    results.push(resultEntry);

    printStepResult(step, resultEntry, newContext, bodyText);

    return passed;
  } finally {
    // Restore the original signing identity after fresh_cert steps
    if (savedCertState) {
      ({ privateKey, deviceCertificate, deviceCertificateBase64, keyid } = savedCertState);
      try { fs.unlinkSync(path.join(certDir, '.temp-fresh.key')); } catch (_) {}
      try { fs.unlinkSync(path.join(certDir, '.temp-fresh.pem')); } catch (_) {}
    }
  }
}

// ─────────────────────────────────────────────────────────────────────────────
// HTML report (unchanged logic, updated to use scenarioName)
// ─────────────────────────────────────────────────────────────────────────────

function htmlEscape(value) {
  return String(value ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');
}

// writeReport() builds one self-contained HTML file (inline CSS, no external
// assets) from `results` (one entry per step) and `scenarioResults`.
// The report template is shared with the device-supplier runner
// (generateHTMLReport in ctt-runner/device-supplier/scripts/run_tests.go):
// same title, header fields, sections, columns, wording and CSS. Change both
// together. The CLI turns this HTML into the signed PDF (ctt-runner/reports/scripts/pdf_ops.sh).
//
// Sections: header (persona, group, versions, system under test, run time),
// result line, Requirements Coverage, Declared Requirements, Not Yet Tested,
// Not Applicable to a WFM, Scenario Summary, Step Details. The three
// declaration sections are in the WFM report only for now; the
// device-supplier template follows.
// A requirement is FAIL when any step that cites it failed, PASS when at
// least one such step passed and none failed, NOT RUN when none of them ran.
const REPORT_CSS = `
    @page { size: A4 landscape; margin: 12mm 12mm 20mm 12mm; } /* bottom: room for the signature stamp */
    body { font-family: Arial, sans-serif; margin: 24px; color: #1f2933; }
    h1 { font-size: 22px; margin-bottom: 4px; }
    h2 { font-size: 16px; margin: 24px 0 8px; }
    .meta { font-size: 13px; color: #555; margin-bottom: 18px; }
    .summary { margin-bottom: 10px; font-size: 15px; font-weight: bold; }
    .summary.all-pass { color: #166534; }
    .summary.has-fail { color: #b91c1c; }
    table { border-collapse: collapse; width: 100%; font-size: 13px; margin-bottom: 24px; }
    th, td { border: 1px solid #d7dde5; padding: 7px 9px; text-align: left; vertical-align: top; }
    th { background: #eef2f7; }
    td.wrap { overflow-wrap: anywhere; }
    /* Step Details: fixed column widths so all ten columns fit the page width in the PDF. */
    table.steps { table-layout: fixed; font-size: 11px; }
    table.steps th, table.steps td { padding: 5px 6px; }
    table.steps td { overflow-wrap: anywhere; }
    td.id, td.pass, td.fail, td.skip { white-space: nowrap; }
    /* Declared Requirements / Not Applicable: fixed widths; long requirement texts wrap. */
    table.decl { table-layout: fixed; font-size: 11px; }
    table.decl th, table.decl td { padding: 5px 6px; }
    table.decl td { overflow-wrap: anywhere; }
    table.decl td.pass, table.decl td.fail, table.decl td.skip, table.decl td.strength { white-space: normal; overflow-wrap: normal; }
    table.decl tr { break-inside: avoid; page-break-inside: avoid; }
    span.pass { color: #166534; font-weight: 700; } span.fail { color: #b91c1c; font-weight: 700; } span.skip { color: #6b7280; font-weight: 700; }
    td.pass { color: #166534; font-weight: 700; }
    td.fail, tr.fail td.reason { color: #b91c1c; font-weight: 700; }
    td.skip, tr.skip td.reason { color: #6b7280; font-weight: 700; }
    .version-warning { margin-bottom: 14px; padding: 10px 14px; border-radius: 4px; background: #dcfce7; color: #166534; border: 1px solid #86efac; font-size: 13px; font-weight: bold; }
  `;

const NO_REQUIREMENTS_NOTE = 'The tests of this group carry no requirement IDs.';

// Declared requirements and requirements not yet tested. The requirements the
// CTT does not test are listed in test-suites/wfm-supplier/declarations.json:
//   kind declared / conditional / optional: no automated check is possible, so
//     the WFM supplier declares them in a sheet in the cert folder
//     (wfm-declarations.csv): "yes" / "no", "not-applicable" for a conditional
//     requirement whose feature the WFM does not use, "supported" /
//     "not-supported" for an optional one, and a short evidence note;
//   kind planned: an automated check is possible but not built yet;
//   kind not-applicable: the requirement belongs to another party.
// The runner creates the sheet when it is missing. The CTT CLI asks the person
// running the CTT to confirm the declarations and passes the answer in
// CTT_DECLARATIONS_CONFIRMED (yes / no) and CTT_DECLARATIONS_CONFIRMED_AT.
// A declaration is never a PASS and does not change the result line.
// Function declarations only, so that --declarations-summary can use them
// before the rest of this file has run.
function declarationAnswerKinds() {
  return {
    declared: ['yes', 'no'],
    conditional: ['yes', 'no', 'not-applicable'],
    optional: ['supported', 'not-supported'],
  };
}
function loadDeclarationList() {
  const file = path.resolve(__dirname, '..', '..', '..', 'test-suites', 'wfm-supplier', 'declarations.json');
  try {
    const list = JSON.parse(fs.readFileSync(file, 'utf8')).requirements;
    return Array.isArray(list) ? list.filter((r) => r && r.id) : null;
  } catch {
    return null;
  }
}
function csvField(value) {
  const s = String(value == null ? '' : value);
  return /[",;\r\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
}
// RFC 4180 CSV, comma- or semicolon-separated (spreadsheets in some locales save with ";").
function parseCsv(text) {
  text = text.replace(/^﻿/, '');
  const first = text.split(/\r?\n/, 1)[0];
  const sep = (first.match(/;/g) || []).length > (first.match(/,/g) || []).length ? ';' : ',';
  const rows = [];
  let row = [];
  let field = '';
  let quoted = false;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quoted) {
      if (ch !== '"') field += ch;
      else if (text[i + 1] === '"') { field += '"'; i++; }
      else quoted = false;
    } else if (ch === '"') quoted = true;
    else if (ch === sep) { row.push(field); field = ''; }
    else if (ch === '\n' || ch === '\r') {
      if (ch === '\r' && text[i + 1] === '\n') i++;
      row.push(field); rows.push(row); row = []; field = '';
    } else field += ch;
  }
  if (field !== '' || row.length) { row.push(field); rows.push(row); }
  return rows.filter((r) => r.some((c) => c.trim() !== ''));
}
// Reads the supplier's declaration sheet; creates it from the list when it is missing.
function readDeclarationSheet(dir, declared) {
  const file = path.join(dir, 'wfm-declarations.csv');
  const sheet = { file, answers: {}, note: '', created: false };
  if (!fs.existsSync(file)) {
    const kinds = declarationAnswerKinds();
    const lines = [['id', 'strength', 'kind', 'allowed answers', 'requirement', 'applies when / note', 'answer', 'evidence'].join(',')]
      .concat(declared.map((r) =>
        [r.id, r.strength, r.kind, kinds[r.kind].join(' / '), r.requirement, r.note, '', ''].map(csvField).join(',')));
    try {
      fs.writeFileSync(file, '﻿' + lines.join('\r\n') + '\r\n');
      sheet.created = true;
    } catch (e) {
      sheet.note = `The declaration sheet could not be created (${e.message}).`;
    }
    return sheet;
  }
  let rows;
  try {
    rows = parseCsv(fs.readFileSync(file, 'utf8'));
  } catch (e) {
    sheet.note = `The declaration sheet could not be read (${e.message}), so every declaration is reported as not answered.`;
    return sheet;
  }
  const head = (rows.shift() || []).map((h) => h.trim().toLowerCase());
  const [ci, ca, ce] = ['id', 'answer', 'evidence'].map((h) => head.indexOf(h));
  if (ci < 0 || ca < 0) {
    sheet.note = 'The declaration sheet has no "id" and "answer" columns, so every declaration is reported as not answered.';
    return sheet;
  }
  for (const r of rows) {
    const id = (r[ci] || '').trim();
    if (id) sheet.answers[id] = { answer: r[ca] || '', evidence: ce >= 0 ? r[ce] || '' : '' };
  }
  return sheet;
}
// Declared rows with the supplier's answers, the planned and not-applicable
// rows, and the answer counts. A requirement that a step of this run judges is
// reported as tested only.
function declarationStatus(dir, testedIds = new Set()) {
  const list = loadDeclarationList();
  if (!list) return null;
  const kinds = declarationAnswerKinds();
  const pending = list.filter((r) => !testedIds.has(r.id));
  const declaredReqs = pending.filter((r) => kinds[r.kind]);
  const sheet = readDeclarationSheet(dir, declaredReqs);
  const declaredIds = new Set(list.filter((r) => kinds[r.kind]).map((r) => r.id));
  const declared = declaredReqs.map((req) => {
    const given = sheet.answers[req.id] || {};
    const raw = String(given.answer || '').trim().toLowerCase();
    const answer = kinds[req.kind].includes(raw) ? raw : '';
    let evidence = String(given.evidence || '').trim();
    if (raw && !answer) {
      const invalid = `invalid answer "${String(given.answer).trim()}" (expected ${kinds[req.kind].join(', ')})`;
      evidence = evidence ? `${evidence}; ${invalid}` : invalid;
    }
    return { ...req, answer, evidence };
  });
  const count = { yes: 0, no: 0, 'not-applicable': 0, supported: 0, 'not-supported': 0, '': 0 };
  for (const r of declared) count[r.answer]++;
  return {
    declared,
    planned: pending.filter((r) => r.kind === 'planned'),
    notApplicable: pending.filter((r) => r.kind === 'not-applicable'),
    count,
    sheet,
    unknown: Object.keys(sheet.answers).filter((id) => !declaredIds.has(id)),
    alsoTested: list.filter((r) => testedIds.has(r.id)).map((r) => r.id),
  };
}
function declarationConfirmation() {
  const value = String(process.env.CTT_DECLARATIONS_CONFIRMED || '').trim().toLowerCase();
  const at = String(process.env.CTT_DECLARATIONS_CONFIRMED_AT || '').trim();
  const when = at ? ` (${at})` : '';
  if (value === 'yes') return { state: 'pass', word: 'CONFIRMED', text: `The person running the CTT confirmed that the declarations are accurate for the WFM under test${when}.` };
  if (value === 'no') return { state: 'fail', word: 'NOT CONFIRMED', text: `The person running the CTT did not confirm the declarations${when}.` };
  return { state: 'skip', word: 'NOT ASKED', text: 'Confirmation was not asked (no declaration answered yet, or the run was not started from the CTT CLI).' };
}

let declarationConsoleLine = '';
function declarationSections(testedIds) {
  const st = declarationStatus(certDir || '.', testedIds);
  if (!st) return '';
  const { declared, planned, notApplicable, count, sheet } = st;
  if (st.unknown.length) {
    console.log(`  ⚠ ${sheet.file} answers requirement(s) that are not declared requirements (ignored): ${st.unknown.join(', ')}`);
  }
  if (st.alsoTested.length) {
    console.log(`  ⚠ declarations.json lists requirement(s) that this run tests; reported as tested only: ${st.alsoTested.join(', ')}`);
  }
  const confirmation = declarationConfirmation();
  const answered = declared.length - count[''];
  declarationConsoleLine =
    ` Declared requirements: ${answered} of ${declared.length} answered by the supplier` +
    (count.no ? ` (${count.no} answered no)` : '') +
    `, ${confirmation.word.toLowerCase()} · ${planned.length} not yet tested · ${notApplicable.length} not applicable to a WFM` +
    (sheet.created ? `\n Declaration sheet created for the WFM supplier: ${sheet.file}` : '');
  const answerWord = { yes: 'YES', no: 'NO', 'not-applicable': 'NOT APPLICABLE', supported: 'SUPPORTED', 'not-supported': 'NOT SUPPORTED', '': 'NOT ANSWERED' };
  const kindWord = { declared: 'Declared', conditional: 'Conditional', optional: 'Optional' };
  const answerState = (a) => (a === 'yes' || a === 'supported' ? 'pass' : a === 'no' ? 'fail' : 'skip');
  const sheetNote = sheet.note || (sheet.created
    ? `No declaration sheet was found, so one was created for the WFM supplier: ${sheet.file}. Fill in the "answer" and "evidence" columns and run the group again.`
    : count[''] === declared.length ? `No declaration is answered in ${sheet.file}.` : '');
  const declaredRows = declared
    .map((r) => `
    <tr class="${answerState(r.answer)}">
      <td class="id">${htmlEscape(r.id)}</td>
      <td class="strength">${htmlEscape(r.strength || '')}</td>
      <td>${htmlEscape(r.requirement || '')}</td>
      <td>${htmlEscape(kindWord[r.kind] || r.kind)}</td>
      <td class="${answerState(r.answer)}">${answerWord[r.answer]}</td>
      <td>${htmlEscape(r.evidence || '')}</td>
    </tr>`)
    .join('\n');
  const plannedRows = planned
    .map((r) => `
    <tr>
      <td class="id">${htmlEscape(r.id)}</td>
      <td class="strength">${htmlEscape(r.strength || '')}</td>
      <td>${htmlEscape(r.requirement || '')}</td>
      <td>${htmlEscape(r.check || '')}</td>
      <td>${htmlEscape(r.needs || '')}</td>
    </tr>`)
    .join('\n');
  const naRows = notApplicable
    .map((r) => `
    <tr>
      <td class="id">${htmlEscape(r.id)}</td>
      <td>${htmlEscape(r.requirement || '')}</td>
      <td>${htmlEscape(r.belongsTo || '')}</td>
    </tr>`)
    .join('\n');
  return `${declared.length ? `
  <h2>Declared Requirements</h2>
  <div class="meta">These requirements cannot be checked by an automated test. The WFM supplier declares them; a declaration is not a test result.<br>
    ${declared.length} declared: ${count.yes} yes &nbsp;|&nbsp; ${count.no} no &nbsp;|&nbsp; ${count['not-applicable']} not applicable &nbsp;|&nbsp; ${count.supported} supported &nbsp;|&nbsp; ${count['not-supported']} not supported &nbsp;|&nbsp; ${count['']} not answered<br>
    Confirmation: <span class="${confirmation.state}">${confirmation.word}</span> &nbsp;—&nbsp; ${htmlEscape(confirmation.text)}${sheetNote ? `<br>${htmlEscape(sheetNote)}` : ''}</div>
  <table class="decl">
    <colgroup><col style="width:17%"><col style="width:10.5%"><col style="width:38.5%"><col style="width:8%"><col style="width:10%"><col style="width:16%"></colgroup>
    <thead><tr><th>Requirement ID</th><th>Strength</th><th>Requirement</th><th>Kind</th><th>Supplier answer</th><th>Evidence</th></tr></thead>
    <tbody>${declaredRows}</tbody>
  </table>` : ''}
${planned.length ? `
  <h2>Not Yet Tested</h2>
  <div class="meta">An automated check is possible for these requirements but is not part of this CTT version yet. They are neither tested nor declared. The last column names the setup the check needs.</div>
  <table class="decl">
    <colgroup><col style="width:17%"><col style="width:10.5%"><col style="width:30%"><col style="width:28.5%"><col style="width:14%"></colgroup>
    <thead><tr><th>Requirement ID</th><th>Strength</th><th>Requirement</th><th>Planned check</th><th>Setup needed</th></tr></thead>
    <tbody>${plannedRows}</tbody>
  </table>` : ''}
${notApplicable.length ? `
  <h2>Not Applicable to a WFM</h2>
  <div class="meta">These requirements are listed in the WFM supplier requirements but belong to another party. They are neither tested nor declared.</div>
  <table class="decl">
    <colgroup><col style="width:17%"><col style="width:65%"><col style="width:18%"></colgroup>
    <thead><tr><th>Requirement ID</th><th>Requirement</th><th>Belongs to</th></tr></thead>
    <tbody>${naRows}</tbody>
  </table>` : ''}`;
}

function writeReport() {
  const passed = results.filter((r) => r.passed).length;
  const skipped = results.filter((r) => r.skipped).length;
  const failed = results.length - passed - skipped;
  const persona = 'WFM Supplier';
  const grpLabel = htmlEscape(groupName || 'unknown');
  const state = (r) => (r.passed ? 'pass' : r.skipped ? 'skip' : 'fail');
  const word = { pass: 'PASS', fail: 'FAIL', skip: 'NOT RUN' };

  // Requirement → steps that cite it, in first-seen order.
  const reqs = new Map();
  for (const r of results) {
    for (const c of r.crIds || []) {
      if (!reqs.has(c)) reqs.set(c, []);
      reqs.get(c).push(r);
    }
  }
  const reqState = (steps) =>
    steps.some((r) => state(r) === 'fail') ? 'fail' : steps.some((r) => r.passed) ? 'pass' : 'skip';
  const reqIds = [...reqs.keys()].sort();
  const reqCount = { pass: 0, fail: 0, skip: 0 };
  const reqRows = reqIds
    .map((id) => {
      const s = reqState(reqs.get(id));
      reqCount[s]++;
      return `
    <tr class="${s}">
      <td class="id">${htmlEscape(id)}</td>
      <td class="${s}">${word[s]}</td>
      <td class="wrap">${htmlEscape(reqs.get(id).map((r) => r.step).join(', '))}</td>
    </tr>`;
    })
    .join('\n');

  const scenarioRows = scenarioResults
    .map((s) => {
      const f = s.total - s.passed - s.skipped;
      return `
    <tr class="${f > 0 ? 'fail' : s.skipped > 0 ? 'skip' : 'pass'}">
      <td>${htmlEscape(s.name)}</td>
      <td>${s.total}</td>
      <td>${s.passed}</td>
      <td${f > 0 ? ' class="fail"' : ''}>${f}</td>
      <td>${s.skipped}</td>
    </tr>`;
    })
    .join('\n');

  const rows = results
    .map(
      (r) => `
    <tr class="${state(r)}">
      <td>${htmlEscape(r.scenarioName || r.scenario)}</td>
      <td>${htmlEscape(r.step)}</td>
      <td>${htmlEscape(r.name)}</td>
      <td class="wrap">${htmlEscape((r.crIds || []).join(', '))}</td>
      <td>${htmlEscape(r.method)}</td>
      <td class="wrap">${htmlEscape(r.endpoint)}</td>
      <td>${htmlEscape(r.expected)}</td>
      <td>${htmlEscape(r.actual)}</td>
      <td class="${state(r)}">${word[state(r)]}</td>
      <td class="reason">${htmlEscape(r.reason)}</td>
    </tr>`
    )
    .join('\n');

  const html = `<!doctype html>
<html>
<head>
  <meta charset="utf-8">
  <title>Margo Conformance Report — ${persona} — ${grpLabel}</title>
  <style>${REPORT_CSS}</style>
</head>
<body>
  <h1>Margo Conformance Report</h1>
  <div class="meta">
    Persona: <strong>${persona}</strong> &nbsp;|&nbsp;
    Group: <strong>${grpLabel}</strong> &nbsp;|&nbsp;
    Claimed App Version: <strong>${htmlEscape(groupVersion || 'unknown')}</strong> &nbsp;|&nbsp;
    CTT Margo Version: <strong>${htmlEscape(cttMargoVersion)}</strong> &nbsp;|&nbsp;
    System under test: <strong>${htmlEscape(`WFM ${miafUrl}`)}</strong> &nbsp;|&nbsp;
    Run: <strong>${new Date().toISOString().replace(/\.\d+Z$/, 'Z')}</strong>
  </div>
  ${
    groupVersion && groupVersion !== cttMargoVersion
      ? `<div class="version-warning">⚠ Version Mismatch: Claimed App Version (${htmlEscape(groupVersion)}) differs from CTT Margo Version (${htmlEscape(cttMargoVersion)})</div>`
      : ''
  }
  <div class="summary ${failed === 0 ? 'all-pass' : 'has-fail'}">${failed === 0 ? '✅' : '❌'} ${passed} passed, ${failed} failed, ${skipped} not run, ${results.length} total</div>

  <h2>Requirements Coverage</h2>
  ${
    reqIds.length === 0
      ? `<div class="meta">${NO_REQUIREMENTS_NOTE}</div>`
      : `<div class="meta">${reqCount.pass} of ${reqIds.length} requirements passing &nbsp;|&nbsp; ${reqCount.fail} failing &nbsp;|&nbsp; ${reqCount.skip} not run</div>
  <table>
    <thead><tr><th>Requirement ID</th><th>Result</th><th>Checked by steps</th></tr></thead>
    <tbody>${reqRows}</tbody>
  </table>`
  }
${declarationSections(new Set(reqIds))}

  <h2>Scenario Summary</h2>
  <table>
    <thead><tr><th>Scenario</th><th>Total</th><th>Passed</th><th>Failed</th><th>Not run</th></tr></thead>
    <tbody>${scenarioRows}</tbody>
  </table>

  <h2>Step Details</h2>
  <table class="steps">
    <colgroup>
      <col style="width:10%"><col style="width:11%"><col style="width:14%"><col style="width:13%"><col style="width:6%">
      <col style="width:11.5%"><col style="width:6.5%"><col style="width:5.5%"><col style="width:7%"><col style="width:15.5%">
    </colgroup>
    <thead><tr>
      <th>Scenario</th><th>Step</th><th>Name</th><th>Requirement IDs</th>
      <th>Method</th><th>Endpoint</th><th>Expected</th><th>Actual</th><th>Result</th><th>Reason</th>
    </tr></thead>
    <tbody>${rows}</tbody>
  </table>
</body>
</html>
`;

  fs.writeFileSync(reportFile, html);
}

// ─────────────────────────────────────────────────────────────────────────────
// Main
// ─────────────────────────────────────────────────────────────────────────────

(async () => {
  printBanner();

  const total = scenarios.length;

  for (let i = 0; i < scenarios.length; i++) {
    const scenario = scenarios[i];
    regenerateCertificate();
    context = { ...(scenario.initial_context || {}) };

    printScenarioHeader(scenario, i + 1, total);

    let scenarioPassed = 0;
    let scenarioSkipped = 0;
    for (const step of scenario.steps || []) {
      const outcome = await runStep(scenario, step);
      if (outcome === 'skipped') scenarioSkipped++;
      else if (outcome) scenarioPassed++;
    }

    const stepCount = (scenario.steps || []).length;
    scenarioResults.push({ name: scenario.name, passed: scenarioPassed, skipped: scenarioSkipped, total: stepCount });
    printScenarioSummary(scenarioPassed, stepCount, scenarioSkipped);
  }

  writeReport();
  printFinalSummary(results, scenarioResults, reportFile);
  if (declarationConsoleLine) console.log(declarationConsoleLine);

  const failed = results.filter((r) => !r.passed && !r.skipped).length;
  process.exit(failed > 0 ? 1 : 0);
})();
