package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func resetEgress(t *testing.T) {
	t.Helper()
	egressMu.Lock()
	egressCache = map[string]egressResult{}
	egressMu.Unlock()
}

func TestFetchEgressIP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "203.0.113.77\n")
	}))
	defer srv.Close()
	old := egressProbeURLs
	egressProbeURLs = []string{srv.URL}
	t.Cleanup(func() { egressProbeURLs = old })

	ip, err := fetchEgressIP("")
	if err != nil || ip != "203.0.113.77" {
		t.Fatalf("fetchEgressIP = %q, %v", ip, err)
	}
}

func TestProbeEgressCaches(t *testing.T) {
	resetEgress(t)
	t.Cleanup(func() { resetEgress(t) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "198.51.100.42")
	}))
	defer srv.Close()
	old := egressProbeURLs
	egressProbeURLs = []string{srv.URL}
	t.Cleanup(func() { egressProbeURLs = old })

	probeEgress("")
	if got := cachedEgress(""); got != "198.51.100.42" {
		t.Fatalf("cached egress = %q", got)
	}
	if got := egressDisplay(""); got != "198.51.100.42" {
		t.Fatalf("display = %q", got)
	}
}

func TestEgressDisplayProxyFallback(t *testing.T) {
	resetEgress(t)
	t.Cleanup(func() { resetEgress(t) })
	if got := egressDisplay("http://proxy.example.com:7777"); got != "proxy.example.com" {
		t.Fatalf("fallback = %q", got)
	}
	egressMu.Lock()
	egressCache["http://proxy.example.com:7777"] = egressResult{ip: "192.0.2.9", at: time.Now()}
	egressMu.Unlock()
	if got := egressDisplay("http://proxy.example.com:7777"); got != "192.0.2.9" {
		t.Fatalf("cached = %q", got)
	}
}
