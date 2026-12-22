package main

// CTT test CA: the mock MIS adds its anchors (one EC, one RSA) to the Trust
// Bundle it serves (mis.go), so the device trusts what it issues. For each test
// window below the mock WFM presents a WFM SVID from the test CA that differs
// from a valid one in one point (PUT /api/v1/test/server-identity
// {"<key>": seconds}). New in-memory certificates per mock start; nothing is
// written to disk. During these windows the mock WFM does not resume TLS
// sessions, so every connection is a full handshake the device must validate.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const testAIAPath = "/ctt-mis/aia/intermediate.cer" // served on the mock MIS plain HTTP port

var (
	testCAOnce          sync.Once
	testCAEC, testCARSA *x509.Certificate
	testCAECKey         *ecdsa.PrivateKey
	testCARSAKey        *rsa.PrivateKey
	testAIAIntermediate *x509.Certificate // issues the "aia" leaf; never sent in the handshake
	testAIAKey          *ecdsa.PrivateKey
)

// testCAAnchors returns the test CA certificates for the Trust Bundle.
func testCAAnchors() []*x509.Certificate {
	testCAOnce.Do(func() {
		var err error
		if testCAEC, testCAECKey, err = newCert("CTT test CA (EC)", nil, nil, true); err != nil {
			return
		}
		testCARSAKey, _ = rsa.GenerateKey(rand.Reader, 2048)
		tmpl := caTemplate("CTT test CA (RSA)")
		if der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &testCARSAKey.PublicKey, testCARSAKey); err == nil {
			testCARSA, _ = x509.ParseCertificate(der)
		}
		testAIAIntermediate, testAIAKey, _ = newCert("CTT test intermediate (AIA only)", testCAEC, testCAECKey, true)
	})
	if testCAEC == nil || testCARSA == nil {
		return nil
	}
	return []*x509.Certificate{testCAEC, testCARSA}
}

func caTemplate(cn string) *x509.Certificate {
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	return &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(5, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
}

// testLeaf: a WFM SVID from the test CA; change describes its one defect.
type testLeaf struct {
	name, key string
	change    func(t *x509.Certificate, td, id string) // edits the valid template
	issuer    string                                  // "ec" (default), "rsa-pss", "rsa-pkcs1", "aia"
	badSig    bool                                    // flip a bit of the signature
}

var testLeaves = []testLeaf{
	{name: "test-ca-valid", key: "testCaValidSeconds"},
	{name: "test-ca-rsa-pss", key: "testCaRsaPssSeconds", issuer: "rsa-pss"},
	{name: "test-ca-rsa-pkcs1", key: "testCaRsaPkcs1Seconds", issuer: "rsa-pkcs1"},
	{name: "bad-signature-ec", key: "badSignatureEcSeconds", badSig: true},
	{name: "bad-signature-rsa", key: "badSignatureRsaSeconds", issuer: "rsa-pkcs1", badSig: true},
	{name: "leaf-is-ca", key: "leafIsCaSeconds", change: func(t *x509.Certificate, _, _ string) { t.IsCA = true }},
	{name: "leaf-key-cert-sign", key: "leafKeyCertSignSeconds", change: func(t *x509.Certificate, _, _ string) {
		t.KeyUsage |= x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}},
	{name: "root-path", key: "rootPathSeconds", change: func(t *x509.Certificate, td, _ string) {
		t.URIs = []*url.URL{{Scheme: "spiffe", Host: td}}
	}},
	{name: "two-uri-sans", key: "twoUriSansSeconds", change: func(t *x509.Certificate, td, _ string) {
		t.URIs = append(t.URIs, &url.URL{Scheme: "spiffe", Host: td, Path: "/margo/wfm/ctt-second-id"})
	}},
	{name: "other-trust-domain", key: "otherTrustDomainSeconds", change: func(t *x509.Certificate, td, id string) {
		t.URIs = []*url.URL{{Scheme: "spiffe", Host: "ctt-other.example", Path: strings.TrimPrefix(id, "spiffe://"+td)}}
	}},
	{name: "dns-name-only", key: "dnsNameOnlySeconds", change: func(t *x509.Certificate, td, _ string) {
		// The host name and address match the mock WFM; the SPIFFE ID is not its.
		t.URIs = []*url.URL{{Scheme: "spiffe", Host: td, Path: "/margo/wfm/ctt-not-this-wfm"}}
		t.DNSNames = []string{"localhost", cttHostAddress()}
		if ip := net.ParseIP(cttHostAddress()); ip != nil {
			t.IPAddresses = []net.IP{ip}
		}
	}},
	{name: "aia-only", key: "aiaOnlySeconds", issuer: "aia"},
}

func init() {
	for _, l := range testLeaves {
		l := l
		svidWindows = append(svidWindows, &svidWindow{name: l.name, key: l.key, gen: func() (*tls.Certificate, error) { return l.make() }})
	}
}

func (l testLeaf) make() (*tls.Certificate, error) {
	if testCAAnchors() == nil {
		return nil, errNoTestCA
	}
	id := wfmSPIFFEID
	u, err := url.Parse(id)
	if err != nil {
		return nil, err
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: l.name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true, URIs: []*url.URL{u}}
	if l.change != nil {
		l.change(tmpl, u.Host, id)
	}
	var parent *x509.Certificate
	var parentKey interface{}
	switch l.issuer {
	case "rsa-pss":
		parent, parentKey, tmpl.SignatureAlgorithm = testCARSA, testCARSAKey, x509.SHA256WithRSAPSS
	case "rsa-pkcs1":
		parent, parentKey, tmpl.SignatureAlgorithm = testCARSA, testCARSAKey, x509.SHA256WithRSA
	case "aia":
		parent, parentKey = testAIAIntermediate, testAIAKey
		tmpl.IssuingCertificateURL = []string{"http://" + net.JoinHostPort(cttHostAddress(), strings.TrimPrefix(MISPlainPort, ":")) + testAIAPath}
	default:
		parent, parentKey = testCAEC, testCAECKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		return nil, err
	}
	if l.badSig {
		der[len(der)-1] ^= 0x01 // the signature is the last field of the certificate
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

type testCAError string

func (e testCAError) Error() string { return string(e) }

const errNoTestCA = testCAError("the CTT test CA could not be created (see the mock WFM log)")
