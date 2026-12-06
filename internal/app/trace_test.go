package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func withLogContent(t *testing.T, on bool) {
	t.Helper()
	rtMu.Lock()
	prev := rtVal.LogContent
	rtVal.LogContent = on
	rtMu.Unlock()
	t.Cleanup(func() {
		rtMu.Lock()
		rtVal.LogContent = prev
		rtMu.Unlock()
	})
}

func TestRequireAPIKeySetsTrace(t *testing.T) {
	var got string
	h := requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		got = traceFromContext(r.Context())
	})
	h(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if len(got) != 16 {
		t.Fatalf("trace id = %q, want 16 hex chars", got)
	}
}

func TestCaptureClientCarriesTraceWhenLogClientOff(t *testing.T) {
	rtMu.Lock()
	prev := rtVal.LogClient
	rtVal.LogClient = false
	rtMu.Unlock()
	t.Cleanup(func() { rtMu.Lock(); rtVal.LogClient = prev; rtMu.Unlock() })

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r = r.WithContext(withTrace(r.Context(), "00112233aabbccdd"))
	ci := captureClient(r)
	if ci == nil || ci.TraceID != "00112233aabbccdd" || ci.IP != "" {
		t.Fatalf("captureClient = %+v, want trace only and no caller data", ci)
	}
}

func TestInsertRequestStoresTraceID(t *testing.T) {
	model := "test-trace-id"
	insertRequest(&RequestRow{TS: 1, Model: model, Status: 200, Endpoint: "chat.completions",
		TraceID: "feedfacecafebeef"})
	t.Cleanup(func() { _, _ = getDB().Exec(`DELETE FROM requests WHERE model=?`, model) })
	var tr string
	if err := getDB().QueryRow(`SELECT COALESCE(trace_id,'') FROM requests WHERE model=?`, model).Scan(&tr); err != nil {
		t.Fatal(err)
	}
	if tr != "feedfacecafebeef" {
		t.Fatalf("trace_id = %q", tr)
	}
}

// waitDump polls for the asynchronously inserted http_dump_log row of trace.
func waitDump(t *testing.T, trace string) (headers, body, decoded, text string) {
	t.Helper()
	t.Cleanup(func() { _, _ = getDB().Exec(`DELETE FROM http_dump_log WHERE trace_id=?`, trace) })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := getDB().QueryRow(`SELECT COALESCE(headers,''), COALESCE(body,''), COALESCE(body_decoded,''), COALESCE(text,'')
			FROM http_dump_log WHERE trace_id=?`, trace).Scan(&headers, &body, &decoded, &text)
		if err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no http_dump_log row for trace %s", trace)
	return
}

func sendThroughDebugTransport(t *testing.T, trace, body string) {
	t.Helper()
	sendThroughDebugTransportFrom(t, trace, body, "")
}

func sendThroughDebugTransportFrom(t *testing.T, trace, body, sourceIP string) {
	t.Helper()
	tr := &debugTransport{base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	req, _ := http.NewRequestWithContext(withSourceIP(withTrace(context.Background(), trace), sourceIP),
		http.MethodPost, "https://gemini.google.com/v1/processSession", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", "SID=secretvalue")
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPDumpPersistsWithTrace(t *testing.T) {
	withDebugGlobals(t, true, false, 4096, io.Discard)
	withLogContent(t, true)
	sendThroughDebugTransport(t, "0123456789abcdef", "f.req=hello%20world&at=AKxSecretToken%3A1765")

	headers, body, decoded, text := waitDump(t, "0123456789abcdef")
	if !strings.Contains(headers, "Content-Type") {
		t.Fatalf("headers not stored: %q", headers)
	}
	if strings.Contains(headers, "secretvalue") || strings.Contains(text, "secretvalue") {
		t.Fatal("cookie value leaked into http_dump_log")
	}
	if strings.Contains(body+decoded+text, "AKxSecretToken") {
		t.Fatal("at= XSRF token leaked into http_dump_log")
	}
	if body != "f.req=hello%20world&at=<redacted>" || decoded != "f.req=hello world&at=<redacted>" || text == "" {
		t.Fatalf("body=%q decoded=%q text-empty=%v", body, decoded, text == "")
	}
}

func TestHTTPDumpOmitsBodyWhenLogContentOff(t *testing.T) {
	withDebugGlobals(t, true, false, 4096, io.Discard)
	withLogContent(t, false)
	sendThroughDebugTransport(t, "fedcba9876543210", "f.req=private%20prompt")

	headers, body, decoded, text := waitDump(t, "fedcba9876543210")
	if headers == "" {
		t.Fatal("headers should still be stored")
	}
	if body != "" || decoded != "" || text != "" {
		t.Fatalf("content stored with log_content off: body=%q decoded=%q text=%q", body, decoded, text)
	}
}

func TestHTTPDumpSourceIPFollowsLogClient(t *testing.T) {
	withDebugGlobals(t, true, false, 4096, io.Discard)
	for _, on := range []bool{true, false} {
		rtMu.Lock()
		prev := rtVal.LogClient
		rtVal.LogClient = on
		rtMu.Unlock()
		trace := "aaaaaaaaaaaaaaa0"
		if !on {
			trace = "aaaaaaaaaaaaaaa1"
		}
		sendThroughDebugTransportFrom(t, trace, "x=1", "203.0.113.50")
		waitDump(t, trace)
		var ip string
		_ = getDB().QueryRow(`SELECT COALESCE(source_ip,'') FROM http_dump_log WHERE trace_id=?`, trace).Scan(&ip)
		rtMu.Lock()
		rtVal.LogClient = prev
		rtMu.Unlock()
		if on && ip != "203.0.113.50" {
			t.Fatalf("log_client on: source_ip = %q", ip)
		}
		if !on && ip != "" {
			t.Fatalf("log_client off: source_ip stored as %q", ip)
		}
	}
}

func TestRedactFormTokens(t *testing.T) {
	cases := map[string]string{
		"f.req=x&at=AKx123%3A99": "f.req=x&at=<redacted>",
		"at=AKx123&f.req=x":      "at=<redacted>&f.req=x",
		"f.req=x&format=json":    "f.req=x&format=json", // "format=" must not match
		"line1\nat=tok\nline3":   "line1\nat=<redacted>\nline3",
	}
	for in, want := range cases {
		if got := redactFormTokens(in); got != want {
			t.Fatalf("redactFormTokens(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHTTPDumpLogMasksCredentialsEvenWithSecretsFlag(t *testing.T) {
	withDebugGlobals(t, true, true, 4096, io.Discard) // --debug-http-secrets on
	withLogContent(t, true)
	sendThroughDebugTransport(t, "5ec7e75ec7e75ec7", "f.req=x")

	headers, _, _, text := waitDump(t, "5ec7e75ec7e75ec7")
	if strings.Contains(headers, "secretvalue") || strings.Contains(text, "secretvalue") {
		t.Fatalf("cookie value stored despite research-log masking:\n%s", headers)
	}
	if !strings.Contains(headers, "Cookie: SID=<redacted>") {
		t.Fatalf("cookie header not masked as expected:\n%s", headers)
	}
}

func TestRedactDumpHeaders(t *testing.T) {
	in := "POST https://x/ HTTP/1.1\nCookie: SID=abc; HSID=def\nAuthorization: SAPISIDHASH 123_abc\nContent-Type: a\n\nf.req=x"
	out := redactDumpHeaders(in)
	for _, leak := range []string{"abc", "def", "123_abc"} {
		if strings.Contains(out, leak) {
			t.Fatalf("%q survived redaction:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "Content-Type: a") || !strings.Contains(out, "f.req=x") {
		t.Fatalf("non-credential content changed:\n%s", out)
	}
}
