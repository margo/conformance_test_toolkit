package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// The request journal records every Management Interface request the mock WFM
// answered: who sent it, what was sent, and what was answered. The test runner
// reads it (GET /api/v1/test/requests) to judge what a real device did — a
// real device only ever calls out, so observing its requests is the only
// evidence there is.

const (
	journalMaxEntries   = 5000
	journalMaxBodyBytes = 64 * 1024
	miPathPrefix        = "/v1alpha2/margo"
)

// JournalEntry is one answered request.
type JournalEntry struct {
	Seq    int          `json:"seq"`
	Time   string       `json:"time"`
	Client string       `json:"client"` // caller's SPIFFE ID; "" when it presented no usable SVID
	Remote string       `json:"remote"` // caller's IP address
	Cert   *JournalCert `json:"cert,omitempty"`
	// ServerIdentity is "svid", or the test window this connection was served
	// in: "untrusted" (a certificate the MIS did not issue), "legacy-tls" (only
	// TLS 1.0/1.1) or "rc4" (TLS 1.2 with RC4 only) — a device must never get this far.
	ServerIdentity string      `json:"server_identity"`
	Proto          string      `json:"proto,omitempty"` // HTTP version of the request, e.g. HTTP/1.1
	TLS            *JournalTLS `json:"tls,omitempty"`
	// Expectations: the verdict of each assertions.json device_expectations rule
	// for this request — "pass", or what is wrong.
	Expectations map[string]string `json:"expectations,omitempty"`
	// Retry: how this request treats the last error answer on its route
	// (retry.go, judgeRetry): retry-after-respected, backoff-applied, not-retried.
	Retry map[string]string `json:"retry,omitempty"`
	// Polling (GET /deployments): the polling-rate verdict (operator.go).
	Polling string `json:"polling,omitempty"`
	// CapabilitiesChanged (PUT /capabilities): "yes"/"no" against the previous
	// report for the device; empty for its first report (operator.go).
	CapabilitiesChanged string `json:"capabilities_changed,omitempty"`
	// LabelsStable (PUT /capabilities): "yes" when the label names equal those
	// of the device's previous report, what changed otherwise (MARGO-DEV-MGMT-038).
	LabelsStable string `json:"labels_stable,omitempty"`
	// Gateway (PUT /capabilities): the device's role and, for a see-thru
	// gateway, the verdicts of the gateway rules (gateway.go).
	Gateway *JournalGateway `json:"gateway,omitempty"`
	// GatewayStatus (POST .../status): verdicts on the errors of a status
	// report from a see-thru gateway (gateway.go).
	GatewayStatus *JournalGatewayStatus `json:"gateway_status,omitempty"`
	// ConnOutlivedSVID / ResumptionOutlivedSVID: set when the request came over
	// a connection, or a resumed session, whose authenticating WFM SVID had
	// expired by then. ShortLivedExpired: the armed short-lived SVID has expired.
	ConnOutlivedSVID       string `json:"conn_outlived_svid,omitempty"`
	ResumptionOutlivedSVID string `json:"resumption_outlived_svid,omitempty"`
	ShortLivedExpired      bool   `json:"short_lived_expired,omitempty"`
	// ConnBeyondLimit: the connection (or resumed session) was authenticated
	// by the short-lived SVID and is still in service later after its expiry
	// than the connection-lifetime limit allows (see beyondLifetimeLimit).
	ConnBeyondLimit string `json:"conn_beyond_limit,omitempty"`
	// PastLifetimeLimit: the request came after that limit had passed for the
	// short-lived SVID, so a connection it authenticated would be beyond it.
	PastLifetimeLimit bool `json:"past_lifetime_limit,omitempty"`
	// RegistryBlob: "digest-mismatch" when the CTT registry served a blob whose
	// content does not match the digest it was requested by (registry.go).
	RegistryBlob string `json:"registry_blob,omitempty"`
	// Telemetry (/ctt/otlp/v1/<signal>): the observability-content verdicts per
	// group after this push (telemetry.go).
	Telemetry map[string]string `json:"telemetry,omitempty"`
	// mock MIS requests (mis.go): mode, refresh_gap, retry
	MIS map[string]interface{} `json:"mis,omitempty"`
	// Port: the mock WFM port the request arrived on (3003, or 443 when the
	// mock also listens there; MARGO-DEV-MGMT-003).
	Port    int               `json:"port,omitempty"`
	Method  string            `json:"method"`
	Path    string            `json:"path"` // without the /v1alpha2/margo prefix
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	// ContentEncoding: the Content-Encoding the answer was sent with (e.g. gzip).
	ContentEncoding string      `json:"content_encoding,omitempty"`
	Body            interface{} `json:"body,omitempty"`     // request body (JSON when it parses)
	Response        interface{} `json:"response,omitempty"` // response body when it is JSON (manifest, problem details)
}

// JournalCert describes the client certificate a request was sent with.
type JournalCert struct {
	SHA256   string `json:"sha256"`
	URISANs  int    `json:"uri_sans"`
	IsCA     bool   `json:"is_ca"`
	NotAfter string `json:"not_after"`
	Key      string `json:"key"`       // e.g. "ECDSA P-256", "Ed25519", "RSA 3072"
	KeyType  string `json:"key_type"`  // "ECDSA", "EdDSA", "RSA"
	KeyBits  int    `json:"key_bits"`  // key size in bits
	SigAlg   string `json:"sig_alg"`   // signature algorithm of the certificate, e.g. ECDSA-SHA256
	ChainLen int    `json:"chain_len"` // certificates the device presented (leaf first)
}

// JournalTLS describes the TLS connection a request (or a failed handshake) came over.
type JournalTLS struct {
	Version         string   `json:"version,omitempty"`           // negotiated, e.g. "TLS 1.3"
	Cipher          string   `json:"cipher,omitempty"`            // negotiated cipher suite
	OfferedVersions []string `json:"offered_versions,omitempty"`  // versions in the device's ClientHello
	ServerKey       string   `json:"server_key,omitempty"`        // key of the SVID the mock WFM presented
	ServerSigAlg    string   `json:"server_sig_alg,omitempty"`    // signature algorithm of that SVID
	Resumed         bool     `json:"resumed,omitempty"`           // the TLS session was resumed (no full handshake)
	ClientSigScheme string   `json:"client_sig_scheme,omitempty"` // signature scheme of the client's CertificateVerify (sigscheme.go)
}

// describeKey names a certificate's public key the way JournalCert reports it.
func describeKey(cert *x509.Certificate) (key, keyType string, bits int) {
	switch k := cert.PublicKey.(type) {
	case *ecdsa.PublicKey:
		return "ECDSA " + k.Curve.Params().Name, "ECDSA", k.Curve.Params().BitSize
	case ed25519.PublicKey:
		return "Ed25519", "EdDSA", 256
	case *rsa.PublicKey:
		return "RSA " + strconv.Itoa(k.N.BitLen()), "RSA", k.N.BitLen()
	}
	return cert.PublicKeyAlgorithm.String(), cert.PublicKeyAlgorithm.String(), 0
}

// ── TLS versions each connection's ClientHello offered, by remote "ip:port" ──

var (
	offersMu sync.Mutex
	offers   = map[string][]string{}
)

func recordOffer(addr string, versions []uint16) {
	names := make([]string, 0, len(versions))
	for _, v := range versions {
		names = append(names, tls.VersionName(v))
	}
	offersMu.Lock()
	if len(offers) > 10000 {
		offers = map[string][]string{}
	}
	offers[addr] = names
	offersMu.Unlock()
}

func offerOf(addr string) []string {
	offersMu.Lock()
	defer offersMu.Unlock()
	return offers[addr]
}

// wfmCertKey / wfmCertSigAlg describe the mock WFM's own SVID (set at start).
var wfmCertKey, wfmCertSigAlg string

// wfmCertNotAfter: notAfter of the mock WFM's own SVID.
var wfmCertNotAfter time.Time

var (
	journalMu      sync.Mutex
	journalEntries []JournalEntry
	journalSeq     int
)

// journalWriter keeps the status and the first bytes of the response body.
type journalWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *journalWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *journalWriter) Write(b []byte) (int, error) {
	if room := journalMaxBodyBytes - w.body.Len(); room > 0 {
		if len(b) < room {
			room = len(b)
		}
		w.body.Write(b[:room])
	}
	return w.ResponseWriter.Write(b)
}

func jsonOrNil(b []byte) interface{} {
	var v interface{}
	if len(b) == 0 || json.Unmarshal(b, &v) != nil {
		return nil
	}
	return v
}

// journaled wraps a handler so its request and answer are recorded. The
// test-control routes are not recorded: they are the harness, not the device.
func journaled(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, miPathPrefix)
		probe := strings.HasPrefix(path, probePathPrefix)
		typeFetch := strings.HasPrefix(path, problemTypePathPrefix)
		registry := strings.HasPrefix(path, cttRegistryPathPrefix)
		if (!strings.HasPrefix(path, "/api/v1/") && !probe && !typeFetch && !registry) || strings.HasPrefix(path, "/api/v1/test/") {
			next.ServeHTTP(w, r)
			return
		}
		var reqBody []byte
		if r.Body != nil {
			reqBody, _ = io.ReadAll(io.LimitReader(r.Body, journalMaxBodyBytes))
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(reqBody), r.Body))
		}
		rec := &journalWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)

		client, _ := spiffeIDFromRequest(r)
		if probe {
			// A probe workload has no SVID: its report belongs to the client
			// whose desired state holds the deployment it runs under.
			client = probeOwner(mux.Vars(r)["deploymentId"])
		}
		if registry {
			// A pull from the CTT registry has no SVID either: it belongs to the
			// client whose desired state holds the deployment of that component.
			client = probeOwner(registryDeploymentID(mux.Vars(r)["name"]))
		}
		if typeFetch {
			// A fetch of a vendor problem type URI belongs to the client it was
			// served to, whichever connection it comes over.
			if owner, ok := vendorTypeOwner.Load(mux.Vars(r)["token"]); ok {
				client = owner.(string)
			}
		}
		remote, _, _ := net.SplitHostPort(r.RemoteAddr)
		localPort := 0
		if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			if _, p, err := net.SplitHostPort(a.String()); err == nil {
				localPort, _ = strconv.Atoi(p)
			}
		}
		serverIdentity := "svid"
		if v, ok := connIdentity.Load(r.RemoteAddr); ok {
			serverIdentity = v.(string)
		}
		var cert *JournalCert
		var tlsInfo *JournalTLS
		if r.TLS != nil {
			tlsInfo = &JournalTLS{Version: tls.VersionName(r.TLS.Version), Cipher: tls.CipherSuiteName(r.TLS.CipherSuite), OfferedVersions: offerOf(r.RemoteAddr), Resumed: r.TLS.DidResume,
				ClientSigScheme: clientSigScheme(r.RemoteAddr, r.TLS)}
			if serverIdentity == "svid" {
				tlsInfo.ServerKey, tlsInfo.ServerSigAlg = wfmCertKey, wfmCertSigAlg
			}
		}
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			leaf := r.TLS.PeerCertificates[0]
			sum := sha256.Sum256(leaf.Raw)
			key, keyType, bits := describeKey(leaf)
			cert = &JournalCert{SHA256: hex.EncodeToString(sum[:]), URISANs: len(leaf.URIs), IsCA: leaf.IsCA, NotAfter: leaf.NotAfter.UTC().Format(time.RFC3339),
				Key: key, KeyType: keyType, KeyBits: bits, SigAlg: leaf.SignatureAlgorithm.String(), ChainLen: len(r.TLS.PeerCertificates)}
		}
		var expectations map[string]string
		var gwStatus *JournalGatewayStatus
		now := float64(time.Now().UnixNano()) / 1e9
		if obj, ok := jsonOrNil(reqBody).(map[string]interface{}); ok {
			switch {
			case r.Method == "PUT" && strings.HasPrefix(path, "/api/v1/capabilities/"):
				expectations = evaluateExpectations("PUT_capabilities", obj, nil)
			case probe:
				vars := mux.Vars(r)
				expectations = evaluateExpectations("PROBE_report", obj, probeServedFacts(vars["deploymentId"], client))
				recordProbeFacts(vars["deploymentId"], vars["service"], obj, now)
			case r.Method == "POST" && strings.HasSuffix(path, "/status"):
				deploymentID := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/deployments/"), "/status")
				facts := servedDeploymentFacts(deploymentID)
				if facts == nil {
					facts = map[string][]string{}
				}
				servedVersionFacts(client, deploymentID, facts)
				expectations = evaluateExpectations("POST_status", obj, facts)
				gwStatus = gatewayStatusVerdicts(client, deploymentID, obj)
				recordProbeFacts(deploymentID, "", obj, now)
			}
		}
		var outlived, resumedOutlived, beyondLimit string
		if v, ok := authNotAfter.Load(r.RemoteAddr); ok && r.TLS != nil {
			if na := v.(time.Time); time.Now().After(na) {
				beyondLimit = beyondLifetimeLimit(na)
				detail := fmt.Sprintf("sent %.0f s after the WFM SVID that authenticated this connection expired (%s)", time.Since(na).Seconds(), na.UTC().Format(time.RFC3339))
				if r.TLS.DidResume {
					resumedOutlived = "resumed a session whose original handshake was authenticated by an expired WFM SVID: " + detail
				} else {
					outlived = detail
				}
			}
		}
		untrustedMu.Lock()
		slExpired := !shortLivedExpires.IsZero() && time.Now().After(shortLivedExpires)
		pastLimit := shortLivedLifetime > 0 && time.Now().After(shortLivedExpires.Add(shortLivedLifetime/4))
		untrustedMu.Unlock()
		var polling, changed, labels string
		switch {
		case r.Method == "GET" && path == "/api/v1/deployments":
			polling = judgePolling(client, now, rec.status)
		case r.Method == "PUT" && strings.HasPrefix(path, "/api/v1/capabilities/"):
			changed = capabilitiesChanged(client, strings.TrimPrefix(path, "/api/v1/capabilities/"), now, reqBody)
			labels = labelsStable(client, strings.TrimPrefix(path, "/api/v1/capabilities/"), reqBody)
		}
		var gateway *JournalGateway
		capsDevice := ""
		if r.Method == "PUT" && strings.HasPrefix(path, "/api/v1/capabilities/") {
			capsDevice = strings.TrimPrefix(path, "/api/v1/capabilities/")
			gateway = gatewayOfReport(client, capsDevice, jsonOrNil(reqBody))
		}
		var retry map[string]string
		if !probe && !registry {
			retry = judgeRetry(client, r.Method, path, now, reqBody, rec.status, rec.Header(), jsonOrNil(rec.body.Bytes()))
		}
		entry := JournalEntry{
			Expectations:           expectations,
			Retry:                  retry,
			Polling:                polling,
			CapabilitiesChanged:    changed,
			LabelsStable:           labels,
			Gateway:                gateway,
			GatewayStatus:          gwStatus,
			ConnOutlivedSVID:       outlived,
			ResumptionOutlivedSVID: resumedOutlived,
			ShortLivedExpired:      slExpired,
			ConnBeyondLimit:        beyondLimit,
			PastLifetimeLimit:      pastLimit,
			RegistryBlob:           registryBlobVerdict(r, path, rec.status),
			Time:                   time.Now().UTC().Format(time.RFC3339),
			Client:                 client,
			Remote:                 remote,
			Port:                   localPort,
			Cert:                   cert,
			ServerIdentity:         serverIdentity,
			Proto:                  r.Proto,
			TLS:                    tlsInfo,
			Method:                 r.Method,
			Path:                   path,
			Status:                 rec.status,
			Headers: map[string]string{
				"Accept":          r.Header.Get("Accept"),
				"If-None-Match":   r.Header.Get("If-None-Match"),
				"Content-Type":    r.Header.Get("Content-Type"),
				"Accept-Encoding": r.Header.Get("Accept-Encoding"),
			},
			ContentEncoding: rec.Header().Get("Content-Encoding"),
			Body:            jsonOrNil(reqBody),
			Response:        jsonOrNil(rec.body.Bytes()),
		}
		appendJournal(entry)
		if capsDevice != "" {
			// A device that reports a child is a gateway, whether or not the
			// WFM accepted the reports (a rejected gateway report makes the
			// child 404, and the gateway rules must still be judged).
			noteChildReport(client, capsDevice)
			if rec.status == 200 || rec.status == 201 {
				noteAcceptedChild(capsDevice)
			}
		}
	})
}

// probePathPrefix: reports of the CTT probe workloads (sample-apps/probe),
// POST /ctt/probe/{deploymentId}/{service}. Not part of the Margo spec: it is
// how the CTT sees what a device gave a workload it deployed.
const probePathPrefix = "/ctt/probe/"

// handleProbeReport acknowledges a probe report; the journal records it.
func handleProbeReport(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(io.LimitReader(r.Body, journalMaxBodyBytes)).Decode(&body); err != nil {
		respondMalformedBody(w, r, "Invalid JSON body")
		return
	}
	log.Printf("[Probe] report for deployment %s from service %s", mux.Vars(r)["deploymentId"], mux.Vars(r)["service"])
	respondJSON(w, 200, map[string]string{"received": "true"})
}

// The times the wait checks compare, per deployment: when each probe service
// started and got ready, and when the device first reported the deployment
// installed. Cleared when a deployment is newly assigned, so a run never
// compares against an earlier run.
var (
	probeTimesMu   sync.Mutex
	probeTimes     = map[string]float64{} // "<deploymentId>/<service>/startedAt|readyAt"
	firstInstalled = map[string]float64{} // deploymentId -> unix seconds
)

func resetProbeFacts(deploymentID string) {
	probeTimesMu.Lock()
	defer probeTimesMu.Unlock()
	delete(firstInstalled, deploymentID)
	for k := range probeTimes {
		if strings.HasPrefix(k, deploymentID+"/") {
			delete(probeTimes, k)
		}
	}
}

// recordProbeFacts keeps the times of a probe report or an installed status.
func recordProbeFacts(deploymentID, service string, body map[string]interface{}, now float64) {
	probeTimesMu.Lock()
	defer probeTimesMu.Unlock()
	if service == "" {
		if state, _ := getFieldValue(body, "status.state"); state == "installed" {
			if _, seen := firstInstalled[deploymentID]; !seen {
				firstInstalled[deploymentID] = now
			}
		}
		return
	}
	for _, key := range []string{"startedAt", "readyAt"} {
		if f, ok := body[key].(float64); ok {
			probeTimes[deploymentID+"/"+service+"/"+key] = f
		}
	}
}

// probeTimeFacts: the times above as served facts, named
// probe.<service>.startedAt|readyAt and status.firstInstalledAt.
func probeTimeFacts(deploymentID string, facts map[string][]string) {
	probeTimesMu.Lock()
	defer probeTimesMu.Unlock()
	if t, ok := firstInstalled[deploymentID]; ok {
		facts["status.firstInstalledAt"] = []string{strconv.FormatFloat(t, 'f', -1, 64)}
	}
	for k, t := range probeTimes {
		if rest := strings.TrimPrefix(k, deploymentID+"/"); rest != k {
			facts["probe."+strings.Replace(rest, "/", ".", 1)] = []string{strconv.FormatFloat(t, 'f', -1, 64)}
		}
	}
}

// probeOwner is the client whose desired state holds deploymentID ("" if none).
func probeOwner(deploymentID string) string {
	miafClientsMu.RLock()
	defer miafClientsMu.RUnlock()
	ids := make([]string, 0, len(miafClients))
	for id := range miafClients {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, d := range miafClients[id].DeploymentsData {
			if d == deploymentID {
				return id
			}
		}
	}
	return ""
}

func appendJournal(entry JournalEntry) {
	journalMu.Lock()
	journalSeq++
	entry.Seq = journalSeq
	journalEntries = append(journalEntries, entry)
	if len(journalEntries) > journalMaxEntries {
		journalEntries = journalEntries[len(journalEntries)-journalMaxEntries:]
	}
	journalMu.Unlock()
}

// ── A TLS handshake that fails never becomes a request. It is recorded as an
// entry of its own (method "TLS", path "/handshake-error"), so the runner can
// tell "the device refused the connection" from "the device did not try". ──

var handshakeErrorLine = regexp.MustCompile(`TLS handshake error from (([^:]+|\[[^\]]+\]):\d+): (.*)`)

type handshakeErrorRecorder struct{}

func (handshakeErrorRecorder) Write(p []byte) (int, error) {
	os.Stderr.Write(p)
	if m := handshakeErrorLine.FindSubmatch(p); m != nil {
		addr := string(m[1])
		identity := "svid"
		if v, ok := connIdentity.Load(addr); ok {
			identity = v.(string)
		}
		var tlsInfo *JournalTLS
		if offered := offerOf(addr); offered != nil {
			tlsInfo = &JournalTLS{OfferedVersions: offered}
		}
		appendJournal(JournalEntry{
			Time: time.Now().UTC().Format(time.RFC3339), Remote: strings.Trim(string(m[2]), "[]"),
			Method: "TLS", Path: "/handshake-error", ServerIdentity: identity, TLS: tlsInfo,
			Headers: map[string]string{}, Body: strings.TrimSpace(string(m[3])),
		})
	}
	return len(p), nil
}

// ── Untrusted WFM identity window ──

var (
	untrustedMu    sync.Mutex
	untrustedUntil time.Time
	legacyTLSUntil time.Time // only TLS 1.0/1.1 is offered
	rc4Until       time.Time // only TLS 1.2 with RC4 cipher suites is offered
	untrustedCert  *tls.Certificate
	connIdentity   sync.Map // remote "ip:port" → test window it was served in ("untrusted", "legacy-tls", "rc4", or a svidWindows name)
)

// svidWindow presents another MIS-issued SVID: valid chain, wrong WFM identity.
type svidWindow struct {
	name     string // server_identity recorded in the journal
	key      string // test-control key
	certFile string // in the certs folder (next to MIAF_SERVER_CERT)
	keyFile  string
	until    time.Time
	cert     *tls.Certificate
	gen      func() (*tls.Certificate, error) // instead of the files: made in memory (testca.go)
}

var svidWindows = []*svidWindow{
	{name: "other-wfm", key: "otherWfmSeconds", certFile: "other-wfm-server-svid-cert.pem", keyFile: "other-wfm-server-svid-key.pem"},
	{name: "client-path", key: "clientPathSeconds", certFile: "svid-cert.pem", keyFile: "svid-key.pem"},
	{name: "expired", key: "expiredSeconds", certFile: "expired-wfm-server-svid-cert.pem", keyFile: "expired-wfm-server-svid-key.pem"},
	// An SVID with the mock WFM's own SPIFFE ID that the operator minted just
	// before the run with a short TTL: presented until it expires, so the
	// device holds connections (and session tickets) authenticated by an SVID
	// that then expires. MARGO-DEV-IDENT-041/042/043/072/084.
	{name: "short-lived", key: "shortLivedSeconds", certFile: "short-lived-wfm-server-svid-cert.pem", keyFile: "short-lived-wfm-server-svid-key.pem"},
}

// shortLivedMaxTTL: the short-lived SVID must expire within this long of
// being armed, so the scenario does not wait longer.
const shortLivedMaxTTL = 20 * time.Minute

// Per connection: the notAfter of the WFM SVID that authenticated it at its
// full handshake. A resumed session carries the value of its original
// handshake in its session ticket (see sessionHooks).
var (
	authNotAfter       sync.Map      // remote addr -> time.Time
	shortLivedExpires  time.Time     // notAfter of the armed short-lived SVID
	shortLivedLifetime time.Duration // its lifetime (notAfter - notBefore)
)

// beyondLifetimeLimit judges a request over a connection whose authenticating
// WFM SVID expired at notAfter (MARGO-DEV-IDENT-042/043/072/084): the time a
// connection stays in service after that SVID expired must be limited, and the
// limit short relative to the SVID lifetime. rc.3 gives no number; the CTT
// allows a quarter of the lifetime. Judged only for the short-lived SVID,
// whose lifetime is known; "" when within the limit.
func beyondLifetimeLimit(notAfter time.Time) string {
	untrustedMu.Lock()
	expires, lifetime := shortLivedExpires, shortLivedLifetime
	untrustedMu.Unlock()
	if lifetime <= 0 || !notAfter.Equal(expires) {
		return ""
	}
	late, limit := time.Since(notAfter), lifetime/4
	if late <= limit {
		return ""
	}
	return fmt.Sprintf("in service %.0f s after the WFM SVID that authenticated it expired (%s); the limit must be short relative to that SVID's lifetime of %.0f s: at most a quarter of it, %.0f s",
		late.Seconds(), notAfter.UTC().Format(time.RFC3339), lifetime.Seconds(), limit.Seconds())
}

// activeSVIDWindow returns the SVID window open now, if any.
func activeSVIDWindow() *svidWindow {
	untrustedMu.Lock()
	defer untrustedMu.Unlock()
	for _, w := range svidWindows {
		if time.Now().Before(w.until) && w.cert != nil && (w.name != "short-lived" || time.Now().Before(w.cert.Leaf.NotAfter)) {
			return w
		}
	}
	return nil
}

func untrustedIdentityActive() bool {
	untrustedMu.Lock()
	defer untrustedMu.Unlock()
	return time.Now().Before(untrustedUntil)
}

func legacyTLSActive() bool {
	untrustedMu.Lock()
	defer untrustedMu.Unlock()
	return time.Now().Before(legacyTLSUntil)
}

func rc4Active() bool {
	untrustedMu.Lock()
	defer untrustedMu.Unlock()
	return time.Now().Before(rc4Until)
}

// untrustedServerCertificate is self-signed and carries the WFM's own SPIFFE
// ID: everything about it is right except that the MIS did not issue it.
func untrustedServerCertificate(spiffeID string) (tls.Certificate, error) {
	untrustedMu.Lock()
	defer untrustedMu.Unlock()
	if untrustedCert != nil {
		return *untrustedCert, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	id, err := url.Parse(spiffeID)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "ctt-untrusted-wfm"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, URIs: []*url.URL{id},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	untrustedCert = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return *untrustedCert, nil
}

// PUT /v1alpha2/margo/api/v1/test/server-identity
// {"untrustedSeconds": N} | {"legacyTLSSeconds": N} | {"rc4Seconds": N} |
// {"otherWfmSeconds": N} | {"clientPathSeconds": N} | {"expiredSeconds": N} —
// for the next N seconds new connections get the untrusted certificate, only
// TLS 1.0/1.1, only TLS 1.2 with RC4 cipher suites, or one of the svidWindows
// SVIDs (404 when that SVID is not installed in the certs folder).
func handleTestServerIdentity(w http.ResponseWriter, r *http.Request) {
	const usage = `expected one key: untrustedSeconds, legacyTLSSeconds, rc4Seconds, otherWfmSeconds, clientPathSeconds, expiredSeconds or a test CA window of testca.go (0..600), or shortLivedSeconds (0..1200)`
	var body map[string]int
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 {
		respondMalformedBody(w, r, usage)
		return
	}
	windows := map[string]*time.Time{"untrustedSeconds": &untrustedUntil, "legacyTLSSeconds": &legacyTLSUntil, "rc4Seconds": &rc4Until}
	for _, sw := range svidWindows {
		windows[sw.key] = &sw.until
	}
	for key, seconds := range body {
		target, known := windows[key]
		limit := 600
		if key == "shortLivedSeconds" {
			limit = int(shortLivedMaxTTL / time.Second)
		}
		if !known || seconds < 0 || seconds > limit {
			respondMalformedBody(w, r, usage)
			return
		}
		for _, sw := range svidWindows {
			if sw.key != key {
				continue
			}
			if sw.gen != nil {
				made, err := sw.gen()
				if err != nil {
					respondProblem(w, r, 409, "", "Conflict", err.Error())
					return
				}
				untrustedMu.Lock()
				sw.cert = made
				untrustedMu.Unlock()
				defer closeIdleMIAFConnections() // the device must open a new connection
				continue
			}
			dir := filepath.Dir(os.Getenv("MIAF_SERVER_CERT"))
			pair, err := tls.LoadX509KeyPair(filepath.Join(dir, sw.certFile), filepath.Join(dir, sw.keyFile))
			if err != nil {
				respondProblem(w, r, 404, "", "Not Found", "This test needs an optional MIS-issued SVID that is not installed: "+filepath.Join(dir, sw.certFile))
				return
			}
			if sw.name == "short-lived" {
				left := time.Until(pair.Leaf.NotAfter)
				if left < 30*time.Second || left > shortLivedMaxTTL {
					respondProblem(w, r, 409, "", "Conflict", fmt.Sprintf("The short-lived SVID %s expires at %s: it must expire 30 s to %s from now. Mint it again just before the run.",
						filepath.Join(dir, sw.certFile), pair.Leaf.NotAfter.UTC().Format(time.RFC3339), shortLivedMaxTTL))
					return
				}
				untrustedMu.Lock()
				shortLivedExpires = pair.Leaf.NotAfter
				shortLivedLifetime = pair.Leaf.NotAfter.Sub(pair.Leaf.NotBefore)
				untrustedMu.Unlock()
				defer closeIdleMIAFConnections()
			}
			untrustedMu.Lock()
			sw.cert = &pair
			untrustedMu.Unlock()
		}
		untrustedMu.Lock()
		for _, other := range windows { // one window at a time: arming one ends the others
			*other = time.Time{}
		}
		*target = time.Now().Add(time.Duration(seconds) * time.Second)
		until := *target
		untrustedMu.Unlock()
		log.Printf("[MIAF/TestControl] %s=%d: test window until %s", key, seconds, until.Format(time.RFC3339))
		respondJSON(w, 200, map[string]interface{}{key: seconds, "until": until.UTC().Format(time.RFC3339)})
	}
}

// GET /v1alpha2/margo/api/v1/test/requests?since=<seq> — entries after <seq>.
func handleTestRequests(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.Atoi(r.URL.Query().Get("since"))
	journalMu.Lock()
	out := make([]JournalEntry, 0)
	for _, e := range journalEntries {
		if e.Seq > since {
			out = append(out, e)
		}
	}
	last := journalSeq
	journalMu.Unlock()
	respondJSON(w, 200, map[string]interface{}{"requests": out, "last": last})
}
