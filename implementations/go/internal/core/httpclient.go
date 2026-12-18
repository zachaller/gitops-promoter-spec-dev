package core

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"time"
)

// LoadRootCAs implements the start-up half of rule C-8: when SSL_CERT_FILE is set, the file must be readable and
// hold at least one certificate. The returned pool holds the system roots plus the file's certificates; nil when
// SSL_CERT_FILE is unset (then the system roots apply).
func LoadRootCAs() (*x509.CertPool, error) {
	path := os.Getenv("SSL_CERT_FILE")
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read SSL_CERT_FILE %q: %w", path, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	extra := x509.NewCertPool()
	if !extra.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("SSL_CERT_FILE %q holds no PEM certificate", path)
	}
	pool.AppendCertsFromPEM(data)
	return pool, nil
}

// TLSConfig returns a TLS client config that trusts rt.RootCAs (C-8).
func (rt *Runtime) TLSConfig() *tls.Config {
	return &tls.Config{RootCAs: rt.RootCAs, MinVersion: tls.VersionTLS12}
}

// HTTPTransport returns a new transport for the program's own HTTPS clients (SCM APIs, web requests): it trusts
// rt.RootCAs and honours the proxy environment variables. Callers may modify the returned value.
func (rt *Runtime) HTTPTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = rt.TLSConfig()
	return t
}

// HTTPClient returns a client using HTTPTransport with the given overall timeout (0 = none).
func (rt *Runtime) HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: rt.HTTPTransport(), Timeout: timeout}
}
