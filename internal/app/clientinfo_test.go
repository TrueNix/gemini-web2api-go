package app

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func withLogClient(t *testing.T, on bool) {
	t.Helper()
	rtMu.Lock()
	saved := rtVal
	rtVal.LogClient = on
	rtMu.Unlock()
	t.Cleanup(func() { rtMu.Lock(); rtVal = saved; rtMu.Unlock() })
}

func TestCaptureClientOffReturnsNil(t *testing.T) {
	withLogClient(t, false)
	if ci := captureClient(httptest.NewRequest("GET", "/", nil)); ci != nil {
		t.Fatalf("log_client off should capture nothing, got %+v", ci)
	}
}

func TestCaptureClientHeadersExcludeCredentials(t *testing.T) {
	withLogClient(t, true)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.RemoteAddr = "203.0.113.7:51234"
	r.Header.Set("Authorization", "Bearer sk-secret")
	r.Header.Set("X-Api-Key", "sk-secret")
	r.Header.Set("X-Goog-Api-Key", "secret")
	r.Header.Set("Cookie", "SID=secret")
	r.Header.Set("User-Agent", "OpenAI/Python 1.99.0")
	r.Header.Set("X-Stainless-Lang", "python")
	r.Header.Set("X-Stainless-Runtime-Version", "3.12.4")
	r.Header.Set("X-Custom-Thing", "drop me")

	ci := captureClient(r)
	if ci == nil {
		t.Fatal("captureClient returned nil with log_client on")
	}
	if ci.IP != "203.0.113.7" || ci.Port != 51234 {
		t.Fatalf("peer = %s:%d, want 203.0.113.7:51234", ci.IP, ci.Port)
	}
	if ci.UserAgent != "OpenAI/Python 1.99.0" {
		t.Fatalf("UserAgent = %q", ci.UserAgent)
	}
	var h map[string]string
	if err := json.Unmarshal([]byte(ci.Headers), &h); err != nil {
		t.Fatalf("headers not JSON: %v", err)
	}
	for _, banned := range []string{"authorization", "x-api-key", "x-goog-api-key", "cookie", "x-custom-thing"} {
		if _, ok := h[banned]; ok {
			t.Errorf("header %q must not be stored", banned)
		}
	}
	if h["x-stainless-lang"] != "python" || h["x-stainless-runtime-version"] != "3.12.4" {
		t.Errorf("x-stainless headers missing: %v", h)
	}
}

func TestInsertRequestStoresClientColumns(t *testing.T) {
	model := "test-client-roundtrip"
	insertRequest(&RequestRow{TS: 1, Model: model, Status: 200, Endpoint: "chat.completions",
		ClientIP: "198.51.100.9", ClientPort: 443, ClientUA: "OpenAI/Python 1.99.0",
		ClientHeaders: `{"x-stainless-lang":"python"}`})
	insertRequest(&RequestRow{TS: 2, Model: model, Status: 200, Endpoint: "chat.completions"})
	t.Cleanup(func() { _, _ = getDB().Exec(`DELETE FROM requests WHERE model=?`, model) })

	var ip, ua, hdr string
	var port int
	err := getDB().QueryRow(`SELECT client_ip, client_port, client_ua, client_headers
		FROM requests WHERE model=? AND ts=1`, model).Scan(&ip, &port, &ua, &hdr)
	if err != nil {
		t.Fatal(err)
	}
	if ip != "198.51.100.9" || port != 443 || ua != "OpenAI/Python 1.99.0" || hdr != `{"x-stainless-lang":"python"}` {
		t.Fatalf("round trip mismatch: %s %d %s %s", ip, port, ua, hdr)
	}
	var nulls int
	err = getDB().QueryRow(`SELECT COUNT(*) FROM requests WHERE model=? AND ts=2
		AND client_ip IS NULL AND client_port IS NULL AND client_ua IS NULL AND client_headers IS NULL`, model).Scan(&nulls)
	if err != nil || nulls != 1 {
		t.Fatalf("empty client fields should be NULL (got %d, err %v)", nulls, err)
	}
}

func TestResolveClientIP(t *testing.T) {
	cases := []struct {
		name, mode, peer, realIP, xff, cf string
		wantIP                            string
		wantForwarded                     bool
	}{
		{"no trust ignores headers", "", "203.0.113.7", "1.2.3.4", "5.6.7.8", "", "203.0.113.7", false},
		{"xff from loopback uses X-Real-IP", "xff", "127.0.0.1", "198.51.100.9", "", "", "198.51.100.9", true},
		{"xff uses rightmost entry", "xff", "10.0.0.2", "", "6.6.6.6, 198.51.100.9", "", "198.51.100.9", true},
		{"xff from public peer is spoofable, ignored", "xff", "203.0.113.7", "1.2.3.4", "", "", "203.0.113.7", false},
		{"xff with garbage falls back to peer", "xff", "127.0.0.1", "not-an-ip", "", "", "127.0.0.1", false},
		{"cf header", "cf", "104.16.0.1", "", "", "198.51.100.9", "198.51.100.9", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			if c.realIP != "" {
				r.Header.Set("X-Real-IP", c.realIP)
			}
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			if c.cf != "" {
				r.Header.Set("CF-Connecting-IP", c.cf)
			}
			ip, fwd := resolveClientIP(r, c.peer, c.mode)
			if ip != c.wantIP || fwd != c.wantForwarded {
				t.Fatalf("got (%s, %v), want (%s, %v)", ip, fwd, c.wantIP, c.wantForwarded)
			}
		})
	}
}
