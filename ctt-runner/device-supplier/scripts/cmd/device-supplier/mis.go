package main

// Mock MIS: the CTT serves the device's trust material (the discovery document
// and the SPIFFE Trust Bundle), so the CTT can see how the device fetches,
// checks and refreshes it. The operator points the device's MIS endpoint at
// https://<CTT host>:3005 with ctt-mis-ca.pem as its MIS CA. Not part of the
// Management Interface.
//
// The Trust Bundle holds the real MIS anchors (MIAF_TRUST_CA), so the device
// keeps trusting the mock WFM. PUT /api/v1/test/mis switches the mode:
//
//	normal        discovery + bundle; both carry unknown fields, the bundle a
//	              jwt-svid key; refresh hint 20 s, Cache-Control max-age one day
//	untrusted-ca  the TLS certificate is not issued by ctt-mis-ca.pem
//	wrong-name    the TLS certificate is issued by ctt-mis-ca.pem for another host
//	http-uri      the discovery trustBundleUri is http:// (port 3006, plain HTTP)
//	retry-after   the bundle is answered 503 with Retry-After 45
//	discovery-404 the discovery document is answered 404
//	no-anchors    the bundle carries no X.509 anchor (only the jwt-svid key)
//	unusable      the bundle's only X.509 anchor is not a certificate
//	test-ca-only  the bundle carries only the CTT test CA anchors (testca.go)
//	bundle-ca-cert   the TLS certificate is issued by the CTT test CA (in the
//	                 Trust Bundle, not ctt-mis-ca.pem)
//	other-origin     the discovery trustBundleUri names port 3007, whose TLS
//	                 certificate ctt-mis-ca.pem did not issue
//	other-domain     the discovery trustDomain is ctt-other.example; the bundle
//	                 carries only the CTT test CA anchors
//	down             discovery and bundle are answered 404 (problem types
//	                 discovery-document-not-found, spiffe-bundle-not-found)
//
// The normal bundle also carries the CTT test CA anchors. While the bundle
// differs from the normal one, the mock WFM does not resume TLS sessions and
// closes idle connections as the device fetches it, so the device's next
// requests come over full handshakes validated against what it now trusts.
//
// Every request (and every failed TLS handshake) goes into the journal with
// the device's client ID and a "mis" object: mode, refresh_gap (seconds since
// the previous bundle answer, normal mode), retry (after a 503).

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	MISPort         = ":3005"
	MISPlainPort    = ":3006"
	MISOtherPort    = ":3007" // another origin, with a certificate ctt-mis-ca.pem did not issue
	misBundlePath   = "/ctt-mis/trust-bundle.json"     // named only by the discovery document
	misFallbackPath = "/.well-known/spiffe/bundle.json" // the operator-provided fallback URI
	misRefreshHint  = 20
	misRetryAfter   = 45
)

var misModes = map[string]bool{"normal": true, "untrusted-ca": true, "wrong-name": true, "http-uri": true, "retry-after": true, "discovery-404": true,
	"no-anchors": true, "unusable": true, "test-ca-only": true,
	"bundle-ca-cert": true, "other-origin": true, "other-domain": true, "down": true}

var (
	misMu         sync.Mutex
	misMode       = "normal"
	misOwner      string  // client ID the requests are journaled under
	misLastBundle float64 // previous bundle answer (normal mode)
	misLast503    float64 // previous 503 (retry-after mode)
	misCAFile     string
	misCerts      map[string]*tls.Certificate // "good", "wrong-name", "untrusted-ca"
	misBundles    map[string][]byte // "normal" and the bundle swap modes
	misDomain     string
	misSwapped    bool      // a swap bundle was offered: from then on no TLS resumption (until the mock restarts)
	misChangedAt  time.Time // a bundle was served since a swap: connections from before are closed after their request
)

// startMockMIS starts the mock MIS listeners; anchorsPEM are the MIS anchors
// the device must keep (the mock WFM's SVID chains to them).
func startMockMIS(anchorsPEM []byte, spiffeID string) {
	misDomain = strings.SplitN(strings.TrimPrefix(spiffeID, "spiffe://"), "/", 2)[0]
	if err := misSetup(anchorsPEM); err != nil {
		log.Printf("[MIS] mock MIS disabled: %v", err)
		return
	}
	server := &http.Server{Addr: MISPort, Handler: http.HandlerFunc(handleMIS),
		TLSConfig: &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			misMu.Lock()
			defer misMu.Unlock()
			if c := misCerts[misMode]; c != nil {
				return c, nil
			}
			return misCerts["good"], nil
		}},
		ErrorLog: log.New(misHandshakeRecorder{MISPort}, "", log.LstdFlags)}
	other := &http.Server{Addr: MISOtherPort, Handler: http.HandlerFunc(handleMIS),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{*misCerts["untrusted-ca"]}},
		ErrorLog:  log.New(misHandshakeRecorder{MISOtherPort}, "", log.LstdFlags)}
	// Every request over a new connection (HTTP/1.1, no keep-alive): a device
	// cannot carry a connection over into a mode with another certificate.
	for _, s := range []*http.Server{server, other} {
		s.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
		s.SetKeepAlivesEnabled(false)
	}
	go func() {
		log.Printf("🪪 mock MIS on https://%s%s (CA %s)", cttHostAddress(), MISPort, misCAFile)
		if err := server.ListenAndServeTLS("", ""); err != nil {
			log.Printf("[MIS] listener stopped: %v", err)
		}
	}()
	go func() {
		if err := other.ListenAndServeTLS("", ""); err != nil {
			log.Printf("[MIS] other-origin listener stopped: %v", err)
		}
	}()
	go func() {
		if err := http.ListenAndServe(MISPlainPort, http.HandlerFunc(handleMIS)); err != nil {
			log.Printf("[MIS] plain HTTP listener stopped: %v", err)
		}
	}()
}

// misSetup loads (or creates once) the mock MIS CA and makes the server
// certificates and the Trust Bundle.
func misSetup(anchorsPEM []byte) error {
	misCAFile, _ = filepath.Abs(filepath.Join("utils", "certs", "ctt-mis-ca.pem"))
	keyFile := strings.TrimSuffix(misCAFile, ".pem") + "-key.pem"
	ca, caKey, err := loadPair(misCAFile, keyFile)
	if err != nil {
		if ca, caKey, err = newCert("CTT mock MIS CA", nil, nil, true); err != nil {
			return err
		}
		os.WriteFile(misCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0644)
		der, _ := x509.MarshalECPrivateKey(caKey)
		os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0600)
	}
	host, _ := os.Hostname()
	names := []string{"localhost", host}
	ips := []net.IP{net.ParseIP("127.0.0.1")}
	if ip := net.ParseIP(cttHostAddress()); ip != nil {
		ips = append(ips, ip)
	} else {
		names = append(names, cttHostAddress())
	}
	otherCA, otherKey, err := newCert("Not the CTT mock MIS CA", nil, nil, true)
	if err != nil {
		return err
	}
	misCerts = map[string]*tls.Certificate{
		"good":         leafFor(ca, caKey, names, ips),
		"wrong-name":   leafFor(ca, caKey, []string{"not-the-mis.invalid"}, nil),
		"untrusted-ca": leafFor(otherCA, otherKey, names, ips),
	}
	if testCAAnchors() != nil {
		misCerts["bundle-ca-cert"] = leafFor(testCAEC, testCAECKey, names, ips)
	}

	// Trust Bundle: the real anchors, a jwt-svid key and an unknown field.
	keys := []map[string]interface{}{}
	for rest := anchorsPEM; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if c, err := x509.ParseCertificate(b.Bytes); err == nil {
			if jwk := jwkOf(c.PublicKey); jwk != nil {
				jwk["use"], jwk["x5c"] = "x509-svid", []string{base64.StdEncoding.EncodeToString(c.Raw)}
				keys = append(keys, jwk)
			}
		}
	}
	if len(keys) == 0 {
		return fmt.Errorf("no MIS anchors in MIAF_TRUST_CA")
	}
	testKeys := []map[string]interface{}{}
	for _, c := range testCAAnchors() {
		jwk := jwkOf(c.PublicKey)
		jwk["use"], jwk["x5c"] = "x509-svid", []string{base64.StdEncoding.EncodeToString(c.Raw)}
		testKeys = append(testKeys, jwk)
	}
	if len(testKeys) == 0 {
		return fmt.Errorf("the CTT test CA could not be created")
	}
	jwtKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	jwt := jwkOf(&jwtKey.PublicKey)
	jwt["use"], jwt["kid"] = "jwt-svid", "ctt-jwt-authority"
	unusable := map[string]interface{}{}
	for k, v := range keys[0] {
		unusable[k] = v
	}
	unusable["x5c"] = []string{base64.StdEncoding.EncodeToString([]byte("not a certificate"))}
	bundle := func(keys ...map[string]interface{}) []byte {
		b, _ := json.Marshal(map[string]interface{}{"keys": keys, "spiffe_sequence": 1,
			"spiffe_refresh_hint": misRefreshHint, "ctt_unknown_field": map[string]string{"note": "a client must ignore this field"}})
		return b
	}
	misBundles = map[string][]byte{
		"normal":       bundle(append(append(keys, testKeys...), jwt)...),
		"no-anchors":   bundle(jwt),
		"unusable":     bundle(unusable, jwt),
		"test-ca-only": bundle(append(testKeys, jwt)...),
	}
	misBundles["other-domain"] = misBundles["test-ca-only"]
	return nil
}

func handleMIS(w http.ResponseWriter, r *http.Request) {
	misMu.Lock()
	mode, owner := misMode, misOwner
	misMu.Unlock()
	port := MISPlainPort
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		_, p, _ := net.SplitHostPort(a.String())
		port = ":" + p
	}
	now := float64(time.Now().UnixNano()) / 1e9
	facts := map[string]interface{}{"mode": mode}
	status := 200
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/.well-known/margo":
		if mode == "discovery-404" || mode == "down" {
			status = 404
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			w.Write([]byte(`{"type":"https://docs.margo.org/specification/problem-types#discovery-document-not-found","title":"Not Found","status":404,"detail":"Trust domain discovery document not available."}`))
			break
		}
		origin := MISPort
		switch mode {
		case "http-uri":
			origin = MISPlainPort
		case "other-origin":
			origin = MISOtherPort
		}
		scheme, domain := "https://", misDomain
		if mode == "http-uri" {
			scheme = "http://"
		}
		if mode == "other-domain" {
			domain = "ctt-other.example"
		}
		uri := scheme + net.JoinHostPort(cttHostAddress(), strings.TrimPrefix(origin, ":")) + misBundlePath
		json.NewEncoder(w).Encode(map[string]interface{}{"trustDomain": domain, "trustBundleUri": uri,
			"cttUnknownField": map[string]string{"note": "a client must ignore this field"}})
	case r.URL.Path == testAIAPath:
		// MARGO-DEV-IDENT-019: a verifier must not fetch this (AIA of the "aia-only" WFM SVID).
		w.Header().Set("Content-Type", "application/pkix-cert")
		w.Write(testAIAIntermediate.Raw)
	case (r.URL.Path == misBundlePath || r.URL.Path == misFallbackPath) && mode == "down":
		status = 404
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		w.Write([]byte(`{"type":"https://docs.margo.org/specification/problem-types#spiffe-bundle-not-found","title":"Bundle Not Found","status":404,"detail":"SPIFFE bundle unavailable.","retryable":true}`))
	case r.URL.Path == misBundlePath || r.URL.Path == misFallbackPath:
		misMu.Lock()
		if mode == "retry-after" {
			if misLast503 > 0 {
				gap := now - misLast503
				verdict := "waited"
				if gap < misRetryAfter-1 {
					verdict = "early"
				}
				facts["retry"] = fmt.Sprintf("%s: %.0f s after a 503 with Retry-After %d", verdict, gap, misRetryAfter)
			}
			misLast503 = now
			misMu.Unlock()
			status = 503
			w.Header().Set("Retry-After", fmt.Sprint(misRetryAfter))
			w.WriteHeader(status)
			w.Write([]byte(`{"title":"Service Unavailable","status":503}`))
			break
		}
		if mode == "normal" {
			if misLastBundle > 0 {
				facts["refresh_gap"] = int(now - misLastBundle + 0.5)
			}
			misLastBundle = now
		}
		misMu.Unlock()
		body := misBundles[mode]
		if body == nil {
			body = misBundles["normal"]
		}
		sum := sha256.Sum256(body)
		etag := fmt.Sprintf("\"%x\"", sum[:8])
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "max-age=86400")
		if r.Header.Get("If-None-Match") == etag {
			status = 304
			w.WriteHeader(status)
			break
		}
		w.Write(body)
		misMu.Lock()
		if misSwapped {
			misChangedAt = time.Now() // the device may now trust other anchors
		}
		misMu.Unlock()
		if misSwapped {
			go closeIdleMIAFConnections()
		}
	default:
		status = 404
		w.WriteHeader(status)
	}
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	var p int
	fmt.Sscan(strings.TrimPrefix(port, ":"), &p)
	appendJournal(JournalEntry{Time: time.Now().UTC().Format(time.RFC3339), Client: owner, Remote: remote, Port: p,
		Method: r.Method, Path: r.URL.Path, Status: status, MIS: facts,
		Headers: map[string]string{"Accept": r.Header.Get("Accept"), "If-None-Match": r.Header.Get("If-None-Match")}})
}

// misFullHandshakes: once a bundle other than the normal one was offered, the
// mock WFM does not resume TLS sessions (until it restarts).
func misFullHandshakes() bool {
	misMu.Lock()
	defer misMu.Unlock()
	return misSwapped
}

func misBundleChangedAt() time.Time {
	misMu.Lock()
	defer misMu.Unlock()
	return misChangedAt
}

// misHandshakeRecorder journals a TLS handshake the device broke off.
type misHandshakeRecorder struct{ port string }

var misHandshakeLine = regexp.MustCompile(`TLS handshake error from (([^:]+|\[[^\]]+\]):\d+): (.*)`)

func (h misHandshakeRecorder) Write(p []byte) (int, error) {
	os.Stderr.Write(p)
	if m := misHandshakeLine.FindSubmatch(p); m != nil {
		misMu.Lock()
		mode, owner := misMode, misOwner
		misMu.Unlock()
		var port int
		fmt.Sscan(strings.TrimPrefix(h.port, ":"), &port)
		appendJournal(JournalEntry{Time: time.Now().UTC().Format(time.RFC3339), Client: owner, Remote: strings.Trim(string(m[2]), "[]"),
			Port: port, Method: "TLS", Path: "/handshake-error", Headers: map[string]string{},
			Body: strings.TrimSpace(string(m[3])), MIS: map[string]interface{}{"mode": mode}})
	}
	return len(p), nil
}

// PUT /v1alpha2/margo/api/v1/test/mis?client=<SPIFFE ID> {"mode": "normal"} —
// NOT part of the Margo spec: switches the mock MIS mode; requests are journaled
// under the client. Answers the endpoint and CA file for the operator.
func handleTestMIS(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !misModes[body.Mode] {
		respondMalformedBody(w, r, "mode: one of normal, untrusted-ca, wrong-name, http-uri, retry-after, discovery-404, no-anchors, unusable, test-ca-only, bundle-ca-cert, other-origin, other-domain, down")
		return
	}
	if misCerts == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"title":"Conflict","status":409,"detail":"the mock MIS is not running (see the mock WFM log)"}`))
		return
	}
	misMu.Lock()
	misMode, misLastBundle, misLast503 = body.Mode, 0, 0
	misSwapped = misSwapped || (misBundles[body.Mode] != nil && body.Mode != "normal")
	if c := r.URL.Query().Get("client"); c != "" {
		misOwner = c
	}
	misMu.Unlock()
	log.Printf("[MIS] mode %s", body.Mode)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"mode": body.Mode,
		"endpoint": "https://" + net.JoinHostPort(cttHostAddress(), strings.TrimPrefix(MISPort, ":")),
		"ca_file":  misCAFile, "fallback_uri": misFallbackPath})
}

// ── certificate helpers ──

func newCert(cn string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey, isCA bool) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(5, 0, 0),
		IsCA: isCA, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		return nil, nil, err
	}
	c, err := x509.ParseCertificate(der)
	return c, key, err
}

func leafFor(ca *x509.Certificate, caKey *ecdsa.PrivateKey, names []string, ips []net.IP) *tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, IPAddresses: ips,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		log.Printf("[MIS] cannot make a server certificate: %v", err)
		return nil
	}
	return &tls.Certificate{Certificate: [][]byte{der, ca.Raw}, PrivateKey: key}
}

func loadPair(certFile, keyFile string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cb, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, err
	}
	kb, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, err
	}
	c, k := pemBlock(cb), pemBlock(kb)
	if c == nil || k == nil {
		return nil, nil, fmt.Errorf("bad PEM in %s or %s", certFile, keyFile)
	}
	cert, err := x509.ParseCertificate(c)
	if err != nil {
		return nil, nil, err
	}
	key, err := x509.ParseECPrivateKey(k)
	return cert, key, err
}

func pemBlock(b []byte) []byte {
	if p, _ := pem.Decode(b); p != nil {
		return p.Bytes
	}
	return nil
}

// jwkOf is the JWK of an EC or RSA public key (RFC 7517/7518).
func jwkOf(pub interface{}) map[string]interface{} {
	b64 := base64.RawURLEncoding.EncodeToString
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		size := (k.Curve.Params().BitSize + 7) / 8
		return map[string]interface{}{"kty": "EC", "crv": k.Curve.Params().Name,
			"x": b64(k.X.FillBytes(make([]byte, size))), "y": b64(k.Y.FillBytes(make([]byte, size)))}
	case *rsa.PublicKey:
		return map[string]interface{}{"kty": "RSA", "n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}
	}
	return nil
}
