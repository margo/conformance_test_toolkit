package main

// The signature scheme a client used in its TLS CertificateVerify
// (MARGO-DEV-IDENT-005: RSA signatures use SHA-256; IDENT-006: RSA signatures
// other than certificate and CSR signatures use RSASSA-PSS). Go's TLS server
// does not expose it, so the MIAF listener keeps the first bytes each client
// sends and the TLS 1.3 client handshake secrets:
//   - TLS 1.2: CertificateVerify is sent in the clear and read directly.
//   - TLS 1.3: the client's handshake records are decrypted with the client
//     handshake traffic secret (AES-GCM suites; ChaCha20-Poly1305 gives no
//     verdict). TLS 1.3 itself allows only RSASSA-PSS for RSA here.
// The secrets stay in memory and are dropped with the connection.

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"sync"
)

const clientHelloCaptureBytes = 64 << 10

// capturedConns: remote address -> the bytes the client sent first.
var capturedConns sync.Map

// clientHandshakeSecrets: client random (hex) -> CLIENT_HANDSHAKE_TRAFFIC_SECRET.
var clientHandshakeSecrets sync.Map

// sigSchemes: remote address -> the scheme found for that connection ("" when unknown).
var sigSchemes sync.Map

type capturingListener struct{ net.Listener }

func (l capturingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return c, err
	}
	cc := &capturingConn{Conn: c}
	capturedConns.Store(c.RemoteAddr().String(), cc)
	return cc, nil
}

type capturingConn struct {
	net.Conn
	mu  sync.Mutex
	buf []byte
}

func (c *capturingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		if room := clientHelloCaptureBytes - len(c.buf); room > 0 {
			if n < room {
				room = n
			}
			c.buf = append(c.buf, p[:room]...)
		}
		c.mu.Unlock()
	}
	return n, err
}

func (c *capturingConn) Close() error {
	addr := c.RemoteAddr().String()
	capturedConns.Delete(addr)
	sigSchemes.Delete(addr)
	if random := clientRandom(c.captured()); random != "" {
		clientHandshakeSecrets.Delete(random)
	}
	return c.Conn.Close()
}

func (c *capturingConn) captured() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf...)
}

// keyLogRecorder is the tls.Config KeyLogWriter: it keeps only the client
// handshake traffic secrets, in memory.
type keyLogRecorder struct{}

func (keyLogRecorder) Write(p []byte) (int, error) {
	for _, line := range strings.Split(string(p), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "CLIENT_HANDSHAKE_TRAFFIC_SECRET" {
			if secret, err := hex.DecodeString(f[2]); err == nil {
				clientHandshakeSecrets.Store(strings.ToLower(f[1]), secret)
			}
		}
	}
	return len(p), nil
}

// tlsRecord is one TLS record of the captured client bytes.
type tlsRecord struct {
	typ    byte
	header []byte
	body   []byte
}

func tlsRecords(b []byte) []tlsRecord {
	var out []tlsRecord
	for len(b) >= 5 {
		n := int(binary.BigEndian.Uint16(b[3:5]))
		if len(b) < 5+n {
			break
		}
		out = append(out, tlsRecord{typ: b[0], header: b[:5], body: b[5 : 5+n]})
		b = b[5+n:]
	}
	return out
}

// clientRandom: the random of the first ClientHello, hex, or "".
func clientRandom(b []byte) string {
	recs := tlsRecords(b)
	if len(recs) == 0 || recs[0].typ != 22 {
		return ""
	}
	hs := recs[0].body
	if len(hs) < 4+2+32 || hs[0] != 1 {
		return ""
	}
	return hex.EncodeToString(hs[6:38])
}

// certificateVerifyScheme finds the CertificateVerify (type 15) in a run of
// handshake messages.
func certificateVerifyScheme(hs []byte) (uint16, bool) {
	for len(hs) >= 4 {
		n := int(hs[1])<<16 | int(hs[2])<<8 | int(hs[3])
		if len(hs) < 4+n {
			return 0, false
		}
		if hs[0] == 15 && n >= 2 {
			return binary.BigEndian.Uint16(hs[4:6]), true
		}
		hs = hs[4+n:]
	}
	return 0, false
}

func hkdfExpandLabel(h func() crypto.Hash, secret []byte, label string, length int) ([]byte, error) {
	var info bytes.Buffer
	binary.Write(&info, binary.BigEndian, uint16(length))
	full := "tls13 " + label
	info.WriteByte(byte(len(full)))
	info.WriteString(full)
	info.WriteByte(0) // empty context
	return hkdf.Expand(h().New, secret, info.String(), length)
}

// clientSigScheme returns the signature scheme of the connection's client
// CertificateVerify, e.g. "PSSWithSHA256", or "" when it cannot be read.
func clientSigScheme(addr string, state *tls.ConnectionState) string {
	if state == nil || len(state.PeerCertificates) == 0 {
		return ""
	}
	if v, ok := sigSchemes.Load(addr); ok {
		return v.(string)
	}
	scheme := ""
	if v, ok := capturedConns.Load(addr); ok {
		if s, err := readClientSigScheme(v.(*capturingConn).captured(), state); err == nil {
			scheme = s
		}
	}
	if scheme != "" {
		sigSchemes.Store(addr, scheme)
	}
	return scheme
}

func readClientSigScheme(b []byte, state *tls.ConnectionState) (string, error) {
	recs := tlsRecords(b)
	switch state.Version {
	case tls.VersionTLS12:
		var hs []byte
		for _, r := range recs {
			if r.typ == 20 { // ChangeCipherSpec: the clear-text handshake is over
				break
			}
			if r.typ == 22 {
				hs = append(hs, r.body...)
			}
		}
		if s, ok := certificateVerifyScheme(hs); ok {
			return tls.SignatureScheme(s).String(), nil
		}
		return "", fmt.Errorf("no CertificateVerify in the TLS 1.2 handshake")
	case tls.VersionTLS13:
		var hash func() crypto.Hash
		keyLen := 0
		switch state.CipherSuite {
		case tls.TLS_AES_128_GCM_SHA256:
			hash, keyLen = func() crypto.Hash { return crypto.SHA256 }, 16
		case tls.TLS_AES_256_GCM_SHA384:
			hash, keyLen = func() crypto.Hash { return crypto.SHA384 }, 32
		default:
			return "", fmt.Errorf("cipher suite %s is not read", tls.CipherSuiteName(state.CipherSuite))
		}
		v, ok := clientHandshakeSecrets.Load(clientRandom(b))
		if !ok {
			return "", fmt.Errorf("no client handshake secret")
		}
		secret := v.([]byte)
		key, err := hkdfExpandLabel(hash, secret, "key", keyLen)
		if err != nil {
			return "", err
		}
		iv, err := hkdfExpandLabel(hash, secret, "iv", 12)
		if err != nil {
			return "", err
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return "", err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return "", err
		}
		var hs []byte
		seq := uint64(0)
		for _, r := range recs {
			if r.typ != 23 { // the encrypted handshake comes in application_data records
				continue
			}
			nonce := append([]byte(nil), iv...)
			for i := 0; i < 8; i++ {
				nonce[len(nonce)-1-i] ^= byte(seq >> (8 * i))
			}
			seq++
			plain, err := aead.Open(nil, nonce, r.body, r.header)
			if err != nil {
				break // past the handshake: application data uses other keys
			}
			plain = bytes.TrimRight(plain, "\x00")
			if len(plain) == 0 || plain[len(plain)-1] != 22 {
				break
			}
			hs = append(hs, plain[:len(plain)-1]...)
			if s, ok := certificateVerifyScheme(hs); ok {
				return tls.SignatureScheme(s).String(), nil
			}
		}
		return "", fmt.Errorf("no CertificateVerify in the TLS 1.3 handshake")
	}
	return "", fmt.Errorf("TLS version %x is not read", state.Version)
}
