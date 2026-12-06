package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientIP(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{"remote only", "10.0.0.5:1234", nil, "10.0.0.5"},
		{"xff first", "10.0.0.5:1234", map[string]string{"X-Forwarded-For": "1.2.3.4, 5.6.7.8"}, "1.2.3.4"},
		{"x-real-ip", "10.0.0.5:1234", map[string]string{"X-Real-IP": "9.9.9.9"}, "9.9.9.9"},
		{"invalid xff falls back", "10.0.0.5:1234", map[string]string{"X-Forwarded-For": "not-an-ip"}, "10.0.0.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

func TestDebugTransportCapturesSourceIPAndStripsMarker(t *testing.T) {
	buf := withDebugGlobals(t, true, false, 0, nil)

	var seen http.Header
	tr := &debugTransport{base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = r.Header.Clone()
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}

	req, _ := http.NewRequest(http.MethodPost, "https://gemini.google.com/app", strings.NewReader("x"))
	req.Header.Set(debugSourceIPHeader, "203.0.113.9")
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if got := seen.Get(debugSourceIPHeader); got != "" {
		t.Fatalf("marker header leaked upstream: %q", got)
	}
	items := debugHTTPRing.List(1, true)
	if len(items) != 1 || items[0].SourceIP != "203.0.113.9" {
		t.Fatalf("captured source IP = %+v", items)
	}
	if strings.Contains(items[0].Text, debugSourceIPHeader) {
		t.Fatal("marker header leaked into dump text")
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
