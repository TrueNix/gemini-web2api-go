package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientIP(t *testing.T) {
	cases := []struct {
		name       string
		trust      string
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{"peer only", "", "10.0.0.5:1234", map[string]string{"X-Forwarded-For": "1.2.3.4"}, "10.0.0.5"},
		{"xff rightmost from private peer", "xff", "10.0.0.5:1234", map[string]string{"X-Forwarded-For": "1.2.3.4, 5.6.7.8"}, "5.6.7.8"},
		{"xff public peer ignored", "xff", "198.51.100.5:1234", map[string]string{"X-Forwarded-For": "1.2.3.4"}, "198.51.100.5"},
		{"x-real-ip", "xff", "127.0.0.1:1234", map[string]string{"X-Real-IP": "9.9.9.9"}, "9.9.9.9"},
		{"cf", "cf", "10.0.0.5:1234", map[string]string{"CF-Connecting-IP": "8.8.8.8"}, "8.8.8.8"},
		{"invalid xff falls back", "xff", "10.0.0.5:1234", map[string]string{"X-Forwarded-For": "not-an-ip"}, "10.0.0.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := cfg.TrustProxy
			cfg.TrustProxy = tc.trust
			t.Cleanup(func() { cfg.TrustProxy = old })
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			if got := clientIP(r); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDebugTransportCapturesSourceIPFromContext(t *testing.T) {
	buf := withDebugGlobals(t, true, false, 0, nil)

	var seen http.Header
	tr := &debugTransport{base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = r.Header.Clone()
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}

	req, _ := http.NewRequestWithContext(withSourceIP(context.Background(), "203.0.113.9"),
		http.MethodPost, "https://gemini.google.com/app", strings.NewReader("x"))
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if got := seen.Get("X-Gw2a-Source-IP"); got != "" {
		t.Fatalf("source IP leaked into HTTP headers: %q", got)
	}
	items := debugHTTPRing.List(1, true)
	if len(items) != 1 || items[0].SourceIP != "203.0.113.9" {
		t.Fatalf("captured source IP = %+v", items)
	}
	if strings.Contains(items[0].Text, "203.0.113.9") {
		t.Fatal("source IP leaked into dump text")
	}
	if buf.Len() == 0 {
		t.Fatal("expected a dump")
	}
}

func TestAdminChatForwardsSourceIP(t *testing.T) {
	var gotXFF string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXFF = r.Header.Get("X-Forwarded-For")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	oldPort := cfg.Port
	cfg.Port = atoiDefault(port, oldPort)
	t.Cleanup(func() { cfg.Port = oldPort })

	req := httptest.NewRequest(http.MethodPost, "/admin/api/chat",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	req.RemoteAddr = "198.51.100.7:4567"
	rr := httptest.NewRecorder()
	handleAdminChat(rr, req)
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if gotXFF != "198.51.100.7" {
		t.Fatalf("X-Forwarded-For = %q", gotXFF)
	}
}
