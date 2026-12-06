package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"testing"
	"time"
)

func testCACert(t *testing.T) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "Burp Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return pemBytes, der
}

func clearTestCA(t *testing.T) {
	t.Helper()
	caMu.Lock()
	caPool = nil
	caCert = nil
	caMu.Unlock()
	caVer.Add(1)
	resetClientCaches()
}

func TestNormalizeCAPEMAndDER(t *testing.T) {
	pemBytes, der := testCACert(t)

	gotPEM, cert, err := normalizeCA(pemBytes)
	if err != nil {
		t.Fatalf("PEM: %v", err)
	}
	if cert.Subject.CommonName != "Burp Test CA" || len(gotPEM) == 0 {
		t.Fatalf("PEM cert = %+v", cert)
	}

	gotPEM2, cert2, err := normalizeCA(der)
	if err != nil {
		t.Fatalf("DER: %v", err)
	}
	if cert2.Subject.CommonName != cert.Subject.CommonName || len(gotPEM2) == 0 {
		t.Fatalf("DER cert = %+v", cert2)
	}
}

func TestNormalizeCARejectsGarbage(t *testing.T) {
	if _, _, err := normalizeCA([]byte("not a certificate")); err == nil {
		t.Fatal("expected error")
	}
}

func TestApplyCAPoolAndStatus(t *testing.T) {
	clearTestCA(t)
	t.Cleanup(func() { clearTestCA(t) })

	pemBytes, _ := testCACert(t)
	if _, err := applyCAPool(pemBytes); err != nil {
		t.Fatal(err)
	}
	pool, ver := caSnapshot()
	if pool == nil || ver == 0 {
		t.Fatalf("pool=%v version=%d", pool, ver)
	}
	st := caStatus()
	if !st.Loaded || st.Subject == "" || st.SHA256 == "" || st.NotAfter == 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestStdlibClientUsesCustomCA(t *testing.T) {
	clearTestCA(t)
	t.Cleanup(func() { clearTestCA(t) })

	pemBytes, _ := testCACert(t)
	if _, err := applyCAPool(pemBytes); err != nil {
		t.Fatal(err)
	}
	c := getStdlibClient("http://127.0.0.1:1")
	tr, ok := c.Transport.(*debugTransport)
	if !ok {
		t.Fatalf("transport = %T", c.Transport)
	}
	base, ok := tr.base.(*http.Transport)
	if !ok {
		t.Fatalf("base = %T", tr.base)
	}
	if base.TLSClientConfig == nil || base.TLSClientConfig.RootCAs == nil {
		t.Fatal("custom CA was not installed into the stdlib transport")
	}
}
