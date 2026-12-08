// Package transport builds the credentials of the connection to the SVMM server.
//
// The channel uses mutual TLS: the agent checks the server against the private CA it is
// given (and only that CA), and shows its own certificate, which the server checks against
// the same CA. The common name of that certificate is the agent's identity, so it must equal
// the agent id the agent sends as the CloudEvent source. TLS 1.3 is the minimum.
package transport

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Files are the paths of the agent's certificate, its key and the CA that signs the server.
type Files struct {
	Cert, Key, CA string
	// ServerName is the name the server certificate is checked against. Empty means the host
	// of the server address, which is what grpc does by default.
	ServerName string
}

// Credentials returns the transport credentials. With insecure set there is no TLS at all
// (development only). Otherwise the files are required and the certificate must be issued
// for agentID.
func Credentials(files Files, agentID string, insecureMode bool) (credentials.TransportCredentials, error) {
	if insecureMode {
		return insecure.NewCredentials(), nil
	}
	cfg, err := TLSConfig(files, agentID)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(cfg), nil
}

// TLSConfig is the client TLS configuration for files, checked against agentID.
func TLSConfig(files Files, agentID string) (*tls.Config, error) {
	if files.Cert == "" || files.Key == "" || files.CA == "" {
		return nil, errors.New("TLS needs a certificate, a key and the CA (-tls-cert, -tls-key, -tls-ca); use -insecure only for development")
	}
	pair, err := tls.LoadX509KeyPair(files.Cert, files.Key)
	if err != nil {
		return nil, fmt.Errorf("loading the agent certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("reading the agent certificate: %w", err)
	}
	if leaf.Subject.CommonName != agentID {
		return nil, fmt.Errorf("the certificate is issued to %q but the agent id is %q: the server would refuse every event; use -agent-id %s", leaf.Subject.CommonName, agentID, leaf.Subject.CommonName)
	}
	pem, err := os.ReadFile(files.CA)
	if err != nil {
		return nil, fmt.Errorf("reading the CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no certificate", files.CA)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		RootCAs:      pool, // only this CA: the system roots are not trusted
		ServerName:   files.ServerName,
		MinVersion:   tls.VersionTLS13,
	}, nil
}
