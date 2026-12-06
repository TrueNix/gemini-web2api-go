package app

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
)

// Optional extra CA certificate used to verify upstream TLS. This is for
// intercepting proxies such as Burp Suite or mitmproxy: export their CA
// (cacert.der or cacert.pem) and upload it in Settings -> Custom CA.
//
// The certificate is added on top of the system roots, never replaces them.
// When set, it is stored in the kv table and applied to both transports:
//   - direct tls-client: tls_client.WithTransportOptions(RootCAs: pool)
//   - proxied stdlib:    http.Transport.TLSClientConfig.RootCAs = pool
//
// Trusting a proxy CA allows that proxy to decrypt all upstream traffic. Only
// use it on a machine you control.

const caCertKVKey = "upstream_ca_pem"

type caStatusInfo struct {
	Loaded   bool   `json:"loaded"`
	Subject  string `json:"subject,omitempty"`
	Issuer   string `json:"issuer,omitempty"`
	NotAfter int64  `json:"not_after,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
}

var (
	caMu   sync.RWMutex
	caPool *x509.CertPool
	caCert *x509.Certificate
	caVer  atomic.Uint64
)

// initCustomCA loads the CA persisted in the database (if any). Invalid stored
// data is ignored with a log line so a bad upload cannot brick startup.
func initCustomCA() {
	raw := kvGet(caCertKVKey)
	if raw == "" {
		return
	}
	if _, err := applyCAPool([]byte(raw)); err != nil {
		fmt.Fprintf(os.Stderr, "[ca] ignoring stored certificate: %v\n", err)
	}
}

// caSnapshot returns the current pool (nil = system roots) and a version that
// is included in the client-cache keys.
func caSnapshot() (*x509.CertPool, uint64) {
	caMu.RLock()
	defer caMu.RUnlock()
	return caPool, caVer.Load()
}

func caStatus() caStatusInfo {
	caMu.RLock()
	defer caMu.RUnlock()
	if caCert == nil {
		return caStatusInfo{}
	}
	sum := sha256.Sum256(caCert.Raw)
	return caStatusInfo{
		Loaded:   true,
		Subject:  caCert.Subject.String(),
		Issuer:   caCert.Issuer.String(),
		NotAfter: caCert.NotAfter.Unix(),
		SHA256:   hex.EncodeToString(sum[:]),
	}
}

// setCustomCA parses PEM or DER, persists it, swaps the pool and drops the
// cached HTTP clients so the next request uses the new trust store.
func setCustomCA(data []byte) (caStatusInfo, error) {
	pemBytes, _, err := normalizeCA(data)
	if err != nil {
		return caStatusInfo{}, err
	}
	if _, err := applyCAPool(pemBytes); err != nil {
		return caStatusInfo{}, err
	}
	if err := kvSet(caCertKVKey, string(pemBytes)); err != nil {
		return caStatusInfo{}, err
	}
	resetClientCaches()
	return caStatus(), nil
}

func clearCustomCA() error {
	if err := kvSet(caCertKVKey, ""); err != nil {
		return err
	}
	caMu.Lock()
	caPool = nil
	caCert = nil
	caMu.Unlock()
	caVer.Add(1)
	resetClientCaches()
	return nil
}

// applyCAPool builds a pool containing the system roots plus the supplied
// certificate(s). It is used both for stored data and for a fresh upload.
func applyCAPool(pemBytes []byte) (*x509.Certificate, error) {
	cert, err := firstCertFromPEM(pemBytes)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		pool.AddCert(cert)
	}
	caMu.Lock()
	caPool = pool
	caCert = cert
	caMu.Unlock()
	caVer.Add(1)
	return cert, nil
}

// normalizeCA accepts either a PEM certificate (possibly with surrounding
// text) or a DER certificate, and returns normalized PEM plus the leaf.
func normalizeCA(data []byte) ([]byte, *x509.Certificate, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("empty certificate")
	}
	if block, _ := pem.Decode(data); block != nil {
		if block.Type != "CERTIFICATE" {
			return nil, nil, fmt.Errorf("PEM block is %q, expected CERTIFICATE", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("parse PEM certificate: %w", err)
		}
		// Re-encode only the certificate so trailing text/comments do not end up
		// in the database.
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}), cert, nil
	}
	cert, err := x509.ParseCertificate(data)
	if err != nil {
		return nil, nil, fmt.Errorf("not a PEM or DER certificate: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), cert, nil
}

func firstCertFromPEM(pemBytes []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("no PEM certificate block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	return cert, nil
}
