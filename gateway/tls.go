package gateway

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
)

// NewTrustingClient returns a client that trusts only the certificate
// authorities in the PEM file caCert, in place of the system's roots, as
// curl --cacert does. the authority is a property of the transport, so nothing
// above it knows it is there. an empty caCert is http.DefaultClient.
func NewTrustingClient(caCert string) (*http.Client, error) {
	if caCert == "" {
		return http.DefaultClient, nil
	}
	data, err := os.ReadFile(caCert)
	if err != nil {
		return nil, fmt.Errorf("read '%s': %w", caCert, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("'%s' holds no PEM certificate", caCert)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	return &http.Client{Transport: transport}, nil
}

// serverTLSConfig loads the certificate and key the local listener serves
// with.
func serverTLSConfig(cert, key string) (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}}, nil
}

// trustingClient builds the client for one site's ca_cert, naming the field
// when the file cannot be used.
func trustingClient(field, caCert string) (*http.Client, error) {
	client, err := NewTrustingClient(caCert)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return client, nil
}
