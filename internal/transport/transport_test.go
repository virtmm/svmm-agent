package transport_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/transport"
)

type pki struct {
	dir    string
	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate
	ca     string
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "svmm-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	p := &pki{dir: t.TempDir(), caKey: key, caCert: cert}
	p.ca = p.write(t, "ca.crt", "CERTIFICATE", der)
	return p
}

func (p *pki) write(t *testing.T, name, kind string, der []byte) string {
	t.Helper()
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// issue makes a certificate for cn, as an agent (client) or the server.
func (p *pki) issue(t *testing.T, cn string, server bool) transport.Files {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if server {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.DNSNames = []string{"localhost"}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	return transport.Files{
		Cert: p.write(t, cn+".crt", "CERTIFICATE", der),
		Key:  p.write(t, cn+".key", "PRIVATE KEY", keyDER),
		CA:   p.ca,
	}
}

func TestInsecureNeedsNoFiles(t *testing.T) {
	if _, err := transport.Credentials(transport.Files{}, "a", true); err != nil {
		t.Fatal(err)
	}
}

func TestFilesAreRequiredWithTLS(t *testing.T) {
	_, err := transport.Credentials(transport.Files{}, "a", false)
	if err == nil || !strings.Contains(err.Error(), "-insecure") {
		t.Fatalf("err = %v", err)
	}
}

func TestCertificateMustBeIssuedForTheAgentID(t *testing.T) {
	p := newPKI(t)
	files := p.issue(t, "svma-one", false)

	if _, err := transport.TLSConfig(files, "svma-one"); err != nil {
		t.Fatal(err)
	}
	_, err := transport.TLSConfig(files, "svma-two")
	if err == nil || !strings.Contains(err.Error(), "svma-one") {
		t.Fatalf("err = %v", err)
	}
}

func TestTLSConfigIsPinnedAndModern(t *testing.T) {
	p := newPKI(t)
	cfg, err := transport.TLSConfig(p.issue(t, "svma-one", false), "svma-one")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS13 || cfg.RootCAs == nil || len(cfg.Certificates) != 1 {
		t.Fatalf("config = %+v", cfg)
	}
}

func TestBrokenFilesAreReported(t *testing.T) {
	p := newPKI(t)
	files := p.issue(t, "svma-one", false)

	bad := files
	bad.CA = filepath.Join(p.dir, "missing.crt")
	if _, err := transport.TLSConfig(bad, "svma-one"); err == nil {
		t.Fatal("a missing CA must fail")
	}
	bad = files
	bad.CA = files.Cert[:len(files.Cert)-4] + ".key" // PEM but no certificate
	if _, err := transport.TLSConfig(bad, "svma-one"); err == nil {
		t.Fatal("a CA file without a certificate must fail")
	}
	bad = files
	bad.Key = files.CA
	if _, err := transport.TLSConfig(bad, "svma-one"); err == nil {
		t.Fatal("a key that does not match must fail")
	}
}

// The configuration really does mutual TLS with a server that requires it, and refuses a
// server signed by another CA.
func TestHandshake(t *testing.T) {
	p := newPKI(t)
	serverFiles := p.issue(t, "localhost", true)
	serverPair, err := tls.LoadX509KeyPair(serverFiles.Cert, serverFiles.Key)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(p.caCert)

	listen := func(p *pki, pair tls.Certificate) string {
		l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates: []tls.Certificate{pair},
			ClientCAs:    pool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS13,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() { _, _ = c.(*tls.Conn).Read(make([]byte, 1)); _ = c.Close() }()
			}
		}()
		return l.Addr().String()
	}

	cfg, err := transport.TLSConfig(p.issue(t, "svma-one", false), "svma-one")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ServerName = "localhost"
	addr := listen(p, serverPair)

	conn, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatalf("handshake with the right CA: %v", err)
	}
	_ = conn.Close()

	// A server whose certificate comes from another CA is not trusted.
	other := newPKI(t)
	otherFiles := other.issue(t, "localhost", true)
	otherPair, _ := tls.LoadX509KeyPair(otherFiles.Cert, otherFiles.Key)
	addr = listen(other, otherPair)
	if conn, err := tls.Dial("tcp", addr, cfg); err == nil {
		_ = conn.Close()
		t.Fatal("a server signed by another CA must not be trusted")
	}
}

func TestTLSConfigChecksTheServerNameItIsGiven(t *testing.T) {
	p := newPKI(t)
	files := p.issue(t, "svma-one", false)
	files.ServerName = "lab.local"
	cfg, err := transport.TLSConfig(files, "svma-one")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerName != "lab.local" {
		t.Fatalf("ServerName = %q", cfg.ServerName)
	}
}
