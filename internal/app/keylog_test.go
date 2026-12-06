package app

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// stdlibClientHello does one real handshake with the proxied-path transport against a
// local TLS server and returns what the server saw in the ClientHello. Only the proxy
// hop is removed (Proxy=nil); the TLS config is untouched, so this is the hello Google
// would get through a CONNECT tunnel. The handshake fails on the self-signed cert, but
// the ClientHello has already been recorded by then.
func stdlibClientHello(t *testing.T, proxyKey string) string {
	t.Helper()
	var mu sync.Mutex
	var got string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		got = fmt.Sprintf("alpn=%v ext=%v ciphers=%v curves=%v versions=%v sigs=%v",
			h.SupportedProtos, h.Extensions, h.CipherSuites, h.SupportedCurves,
			h.SupportedVersions, h.SignatureSchemes)
		mu.Unlock()
		return nil, nil
	}}
	srv.StartTLS()
	defer srv.Close()

	tr := baseTransport(getStdlibClient(proxyKey).Transport).(*http.Transport).Clone()
	tr.Proxy = nil
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err == nil {
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if got == "" {
		t.Fatalf("server saw no ClientHello (err %v)", err)
	}
	return got
}

// Turning the keylog on must not change the proxied-path ClientHello. net/http drops
// HTTP/2 and the ALPN extension whenever a TLSClientConfig is set without
// ForceAttemptHTTP2, which silently changed JA3/JA4 in a live capture.
func TestTLSKeyLogKeepsClientHello(t *testing.T) {
	rtMu.Lock()
	saved := rtVal
	rtVal.RequestTimeout = 79
	rtMu.Unlock()
	defer func() { rtMu.Lock(); rtVal = saved; rtMu.Unlock() }()

	tlsKeyLog = nil
	off := stdlibClientHello(t, "http://127.0.0.1:3")

	if err := initTLSKeyLog(filepath.Join(t.TempDir(), "keys.log")); err != nil {
		t.Fatal(err)
	}
	defer func() { tlsKeyLog = nil }()
	on := stdlibClientHello(t, "http://127.0.0.1:4")

	if on != off {
		t.Fatalf("keylog changed the ClientHello\n off: %s\n on:  %s", off, on)
	}
	if want := "alpn=[h2 http/1.1]"; len(on) < len(want) || on[:len(want)] != want {
		t.Fatalf("proxied path should offer h2: %s", on)
	}
}

// The --tls-keylog sink must reach BOTH egress paths (direct tls-client and
// proxied stdlib), and the writer must preserve each NSS-keylog line. This is the
// capture that shows Google the real on-wire fingerprint, so a silent gap on
// either leg would blind the report.
func TestTLSKeyLogWiring(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.log")
	if err := initTLSKeyLog(path); err != nil {
		t.Fatalf("initTLSKeyLog: %v", err)
	}
	defer func() { tlsKeyLog = nil }()
	if tlsKeyLog == nil {
		t.Fatal("tlsKeyLog nil after init")
	}

	// Force a unique cache key so both clients build fresh WITH the keylog option
	// attached (clients cache by timeout; a value no other test uses dodges reuse).
	rtMu.Lock()
	saved := rtVal
	rtVal.RequestTimeout = 77
	rtMu.Unlock()
	defer func() { rtMu.Lock(); rtVal = saved; rtMu.Unlock() }()

	// Writer round-trips to the file, and the file is private (0600).
	const line = "CLIENT_RANDOM abc 123\n"
	if _, err := tlsKeyLog.Write([]byte(line)); err != nil {
		t.Fatalf("write: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != line {
		t.Fatalf("keylog content = %q err %v", b, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("keylog perms = %v, want 0600", fi.Mode().Perm())
	}

	// Proxied path: a freshly built stdlib client carries the KeyLogWriter on its
	// TLS config. Unique proxy URL + unique timeout guarantee a fresh build.
	c := getStdlibClient("http://127.0.0.1:2")
	tr, ok := baseTransport(c.Transport).(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.KeyLogWriter == nil {
		t.Fatal("stdlib client missing KeyLogWriter on proxied path")
	}

	// Direct path: builds without error with the WithTransportOptions keylog
	// branch exercised (fresh build via the unique timeout key above).
	if getTLSClient() == nil {
		t.Fatal("tls client nil with keylog enabled")
	}
}

// baseTransport unwraps the --debug-http capture wrapper to reach the real transport.
func baseTransport(rt http.RoundTripper) http.RoundTripper {
	if dt, ok := rt.(*debugTransport); ok {
		return dt.base
	}
	return rt
}
