package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

// withDebugGlobals temporarily changes the debug switches and restores them after the test.
func withDebugGlobals(t *testing.T, enabled, secrets bool, bodyLimit int, w io.Writer) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	if w == nil {
		w = buf
	}

	rtMu.Lock()
	prevCfg := rtVal
	rtVal.DebugHTTP = enabled
	rtMu.Unlock()

	prevSecrets := debugHTTPSecrets.Swap(secrets)
	prevLimit := debugHTTPBodyLimit.Swap(int64(bodyLimit))
	prevConsole := debugHTTPConsole.Swap(true)

	debugHTTPWriterMu.Lock()
	prevWriter := debugHTTPWriter
	debugHTTPWriter = w
	debugHTTPWriterMu.Unlock()

	debugHTTPRing.Clear()

	t.Cleanup(func() {
		rtMu.Lock()
		rtVal = prevCfg
		rtMu.Unlock()
		debugHTTPSecrets.Store(prevSecrets)
		debugHTTPBodyLimit.Store(prevLimit)
		debugHTTPConsole.Store(prevConsole)
		debugHTTPWriterMu.Lock()
		debugHTTPWriter = prevWriter
		debugHTTPWriterMu.Unlock()
		debugHTTPRing.Clear()
	})

	if bw, ok := w.(*bytes.Buffer); ok {
		return bw
	}
	return buf
}

func TestDumpHTTPRequestRedactsAndKeepsAllHeadersAndBody(t *testing.T) {
	withDebugGlobals(t, false, false, 1024, nil)

	body := `{"prompt":"hello"}`
	req, err := http.NewRequest("POST",
		"https://gemini.google.com/_/BardChatUi/data/batchexecute?rpcids=abc&bl=boq", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", "__Secure-1PSID=secret-psid; OSID=secret-osid")
	req.Header.Set("Authorization", "SAPISIDHASH 1699000000_deadbeef")
	req.Header.Set("X-Goog-Api-Key", "key-123")
	req.Header.Set("User-Agent", "Mozilla/5.0 Chrome/146.0.0.0")
	req.Header.Set(`Sec-CH-UA`, `"Chromium";v="146"`)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Add("Accept", "application/json")
	req.Header.Add("Accept", "text/plain")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")

	dump := captureHTTPRequest(req, "proxy").Text

	checks := []string{
		"POST https://gemini.google.com/_/BardChatUi/data/batchexecute?rpcids=abc&bl=boq HTTP/1.1",
		"Host: gemini.google.com",
		fmt.Sprintf("Content-Length: %d", len(body)),
		"Cookie: __Secure-1PSID=<redacted>; OSID=<redacted>",
		"Authorization: SAPISIDHASH <redacted>",
		"X-Goog-Api-Key: <redacted>",
		"User-Agent: Mozilla/5.0 Chrome/146.0.0.0",
		`Sec-Ch-Ua: "Chromium";v="146"`,
		"Sec-Fetch-Site: same-origin",
		"Accept: application/json",
		"Accept: text/plain",
		"Content-Type: application/x-www-form-urlencoded;charset=UTF-8",
		fmt.Sprintf("-- body: %d bytes --", len(body)),
		`{"prompt":"hello"}`,
	}
	for _, want := range checks {
		if !strings.Contains(dump, want) {
			t.Errorf("dump missing %q\n--- dump ---\n%s", want, dump)
		}
	}
	for _, leak := range []string{"secret-psid", "secret-osid", "deadbeef", "key-123"} {
		if strings.Contains(dump, leak) {
			t.Errorf("dump leaked %q\n--- dump ---\n%s", leak, dump)
		}
	}

	// The preview must be spliced back into the body, otherwise the transport sends an empty body.
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("body after dump: %v", err)
	}
	if string(got) != body {
		t.Errorf("body after dump = %q, want %q", got, body)
	}
}

func TestDumpHTTPRequestSecretsFlagRevealsValues(t *testing.T) {
	withDebugGlobals(t, false, true, 0, nil)

	req, _ := http.NewRequest("GET", "https://gemini.google.com/app", nil)
	req.Header.Set("Cookie", "SID=secret-sid; HSID=secret-hsid")
	req.Header.Set("Authorization", "Bearer secret-token")

	dump := captureHTTPRequest(req, "proxy").Text
	for _, want := range []string{"SID=secret-sid", "HSID=secret-hsid", "Authorization: Bearer secret-token"} {
		if !strings.Contains(dump, want) {
			t.Errorf("secrets dump missing %q\n%s", want, dump)
		}
	}
	if strings.Contains(dump, "<redacted>") {
		t.Errorf("secrets dump still redacted\n%s", dump)
	}
}

func TestDumpHTTPRequestBodyTruncation(t *testing.T) {
	withDebugGlobals(t, false, false, 10, nil)

	body := strings.Repeat("a", 100)
	req, _ := http.NewRequest("POST", "https://example.test/upload", strings.NewReader(body))
	dump := captureHTTPRequest(req, "proxy").Text

	if !strings.Contains(dump, "-- body: 100 bytes total, first 10 shown --") {
		t.Errorf("missing truncation banner\n%s", dump)
	}
	if !strings.Contains(dump, strings.Repeat("a", 10)+"\n") {
		t.Errorf("missing 10-byte preview\n%s", dump)
	}

	got, _ := io.ReadAll(req.Body)
	if string(got) != body {
		t.Errorf("body after truncated dump has %d bytes, want 100", len(got))
	}
}

func TestDumpHTTPRequestHeadersOnlyWhenBodyLimitZero(t *testing.T) {
	withDebugGlobals(t, false, false, 0, nil)

	req, _ := http.NewRequest("POST", "https://example.test/x", strings.NewReader("payload"))
	dump := captureHTTPRequest(req, "proxy").Text
	if strings.Contains(dump, "payload") || strings.Contains(dump, "-- body") {
		t.Errorf("body should be absent when limit=0\n%s", dump)
	}
	if got, _ := io.ReadAll(req.Body); string(got) != "payload" {
		t.Errorf("body was consumed: %q", got)
	}
}

// roundTripFunc lets tests verify pass-through without starting a real server.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDebugTransportForwardsAndDumps(t *testing.T) {
	var (
		gotHeader http.Header
		gotBody   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	buf := withDebugGlobals(t, true, false, 64, nil)

	client := &http.Client{Transport: &debugTransport{base: http.DefaultTransport}}
	req, _ := http.NewRequest("POST", srv.URL+"/v1/chat?stream=1", strings.NewReader("hello body"))
	req.Header.Set("X-Test", "yes")
	req.Header.Set("Cookie", "SID=topsecret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if string(respBody) != "ok" {
		t.Errorf("response body = %q", respBody)
	}

	if gotHeader.Get("X-Test") != "yes" || gotHeader.Get("Cookie") != "SID=topsecret" {
		t.Errorf("server headers = %v", gotHeader)
	}
	if gotBody != "hello body" {
		t.Errorf("server body = %q, want %q", gotBody, "hello body")
	}

	dump := buf.String()
	for _, want := range []string{
		"POST " + srv.URL + "/v1/chat?stream=1 HTTP/1.1",
		"Host: " + strings.TrimPrefix(srv.URL, "http://"),
		"X-Test: yes",
		"Cookie: SID=<redacted>",
		"Content-Length: 10",
		"-- body: 10 bytes --",
		"hello body",
	} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump missing %q\n--- dump ---\n%s", want, dump)
		}
	}
	if strings.Contains(dump, "topsecret") {
		t.Errorf("dump leaked cookie value\n%s", dump)
	}
}

func TestDebugTransportLiveToggle(t *testing.T) {
	buf := withDebugGlobals(t, false, false, 0, nil)
	tr := &debugTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}

	req, _ := http.NewRequest("GET", "https://example.test/one", nil)
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("disabled transport wrote output:\n%s", buf.String())
	}

	rtMu.Lock()
	rtVal.DebugHTTP = true
	rtMu.Unlock()

	req2, _ := http.NewRequest("GET", "https://example.test/two", nil)
	if _, err := tr.RoundTrip(req2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "https://example.test/two") {
		t.Fatalf("enabled transport did not dump:\n%s", buf.String())
	}
}

func TestCaptureStoresRawTextInRing(t *testing.T) {
	withDebugGlobals(t, false, false, 64, nil)

	req, _ := http.NewRequest("POST", "https://gemini.google.com/_/BardChatUi/data/batchexecute?rpcids=abc",
		strings.NewReader(`{"x":1}`))
	req.Header.Set("Cookie", "SID=secret")
	req.Header.Set("X-Goog-AuthUser", "0")

	c := captureHTTPRequest(req, "direct")
	recordCapturedRequest(c)

	if c.ID == 0 || c.Method != "POST" || c.Host != "gemini.google.com" {
		t.Fatalf("bad capture metadata: %+v", c)
	}
	if c.Transport != "direct" || c.BodyTotal != int64(len(`{"x":1}`)) || c.BodyShown != len(`{"x":1}`) {
		t.Errorf("capture = %+v", c)
	}
	if !c.Redacted {
		t.Error("Redacted should be true when a Cookie was masked")
	}
	if !strings.Contains(c.Text, "Cookie: SID=<redacted>") || strings.Contains(c.Text, "secret") {
		t.Errorf("text not redacted:\n%s", c.Text)
	}

	if got := debugHTTPRing.Len(); got != 1 {
		t.Fatalf("ring len = %d", got)
	}
	got, ok := debugHTTPRing.Get(c.ID)
	if !ok || got.Text == "" {
		t.Fatalf("ring Get = %+v ok=%v", got, ok)
	}
	list := debugHTTPRing.List(10, false)
	if len(list) != 1 || list[0].Text != "" {
		t.Errorf("list should omit text: %+v", list)
	}
	if full := debugHTTPRing.List(10, true); len(full) != 1 || full[0].Text == "" {
		t.Error("full list should include text")
	}
}

func TestRingCapacityKeepsNewest(t *testing.T) {
	debugHTTPRing.Clear()
	t.Cleanup(debugHTTPRing.Clear)
	for i := 1; i <= debugHTTPRingCapacity+5; i++ {
		debugHTTPRing.Add(CapturedRequest{ID: uint64(i), Method: "GET"})
	}
	if got := debugHTTPRing.Len(); got != debugHTTPRingCapacity {
		t.Fatalf("len = %d, want %d", got, debugHTTPRingCapacity)
	}
	list := debugHTTPRing.List(0, false)
	if list[0].ID != uint64(debugHTTPRingCapacity+5) {
		t.Errorf("newest = %d", list[0].ID)
	}
	if last := list[len(list)-1].ID; last != 6 {
		t.Errorf("oldest kept = %d, want 6", last)
	}
}

func TestCaptureDoesNotRequireConsoleOutput(t *testing.T) {
	buf := withDebugGlobals(t, true, false, 0, nil)
	rtMu.Lock()
	rtVal.DebugHTTP = true
	rtMu.Unlock()
	debugHTTPConsole.Store(false)

	tr := &debugTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	req, _ := http.NewRequest("GET", "https://example.test/quiet", nil)
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("console output should be off:\n%s", buf.String())
	}
	if debugHTTPRing.Len() != 1 {
		t.Errorf("ring len = %d, want 1", debugHTTPRing.Len())
	}
}

func TestAdminHTTPDumpAPI(t *testing.T) {
	withDebugGlobals(t, true, false, 0, nil)

	req, _ := http.NewRequest("GET", "https://example.test/a", nil)
	c := captureHTTPRequest(req, "proxy")
	recordCapturedRequest(c)

	// List: metadata only, no full text.
	rr := httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest("GET", "/admin/api/httpdump?limit=10", nil))
	if rr.Code != 200 {
		t.Fatalf("list status = %d: %s", rr.Code, rr.Body.String())
	}
	var list struct {
		Items    []CapturedRequest `json:"items"`
		Total    int               `json:"total"`
		Capacity int               `json:"capacity"`
		Capture  bool              `json:"capture"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Text != "" || list.Total != 1 || !list.Capture {
		t.Fatalf("list = %+v", list)
	}

	// Detail: includes the full text.
	rr = httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest("GET",
		fmt.Sprintf("/admin/api/httpdump?id=%d", c.ID), nil))
	if rr.Code != 200 {
		t.Fatalf("detail status = %d", rr.Code)
	}
	var detail CapturedRequest
	if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ID != c.ID || detail.Text == "" {
		t.Fatalf("detail = %+v", detail)
	}

	// Plain text: used by copy-all.
	rr = httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest("GET", "/admin/api/httpdump?format=text&limit=10", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "GET https://example.test/a") {
		t.Fatalf("text = %q", rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content-type = %q", ct)
	}

	// Clear.
	rr = httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest("DELETE", "/admin/api/httpdump", nil))
	if rr.Code != 200 || debugHTTPRing.Len() != 0 {
		t.Fatalf("clear status=%d len=%d", rr.Code, debugHTTPRing.Len())
	}

	// Unknown id.
	rr = httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest("GET", "/admin/api/httpdump?id=999999", nil))
	if rr.Code != 404 {
		t.Errorf("missing id status = %d", rr.Code)
	}
}

// stubTLSClient only implements Do; the embedded nil interface provides the rest and is never called.
type stubTLSClient struct {
	tls_client.HttpClient
	seenBody string
	seenReq  *fhttp.Request
}

func (s *stubTLSClient) Do(req *fhttp.Request) (*fhttp.Response, error) {
	s.seenReq = req
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		s.seenBody = string(b)
	}
	return &fhttp.Response{
		Status:     "200 OK",
		StatusCode: 200,
		Header:     fhttp.Header{},
		Body:       io.NopCloser(strings.NewReader("{}")),
	}, nil
}

func TestDebugTLSClientDumpsAndForwards(t *testing.T) {
	buf := withDebugGlobals(t, true, false, 128, nil)

	stub := &stubTLSClient{}
	client := &debugTLSClient{HttpClient: stub}

	req, err := fhttp.NewRequest("POST", "https://gemini.google.com/_/BardChatUi/data/batchexecute?rpcids=xyz",
		strings.NewReader(`{"f.req":"payload"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 Chrome/146.0.0.0")
	req.Header.Set("Cookie", "__Secure-1PSID=secret")
	req.Header.Set("X-Goog-AuthUser", "1")
	req.Header.Set("Header-Order:", "user-agent")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	if stub.seenReq != req {
		t.Error("wrapper did not forward the same request")
	}
	if stub.seenBody != `{"f.req":"payload"}` {
		t.Errorf("forwarded body = %q", stub.seenBody)
	}

	dump := buf.String()
	for _, want := range []string{
		"POST https://gemini.google.com/_/BardChatUi/data/batchexecute?rpcids=xyz HTTP/1.1",
		"Host: gemini.google.com",
		"User-Agent: Mozilla/5.0 Chrome/146.0.0.0",
		"Cookie: __Secure-1PSID=<redacted>",
		"X-Goog-Authuser: 1",
		fmt.Sprintf("Content-Length: %d", len(`{"f.req":"payload"}`)),
		`{"f.req":"payload"}`,
	} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump missing %q\n--- dump ---\n%s", want, dump)
		}
	}
	if strings.Contains(dump, "Header-Order") {
		t.Errorf("pseudo header leaked into dump\n%s", dump)
	}
}

func TestDebugDisabledStillForwards(t *testing.T) {
	buf := withDebugGlobals(t, false, false, 64, nil)
	stub := &stubTLSClient{}
	client := &debugTLSClient{HttpClient: stub}

	req, _ := fhttp.NewRequest("GET", "https://gemini.google.com/app", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if stub.seenReq != req {
		t.Error("request not forwarded")
	}
	if buf.Len() != 0 {
		t.Errorf("disabled client wrote dump:\n%s", buf.String())
	}
}

// The cache must hold the wrapped client. Storing the raw client means only the first
// request (which builds the client) gets a dump; later cache hits return the bare client.
// This was caught in a live run: one dump, then nothing.
func TestGetTLSClientCacheKeepsDumpWrapper(t *testing.T) {
	rtMu.Lock()
	prev := rtVal
	rtVal.RequestTimeout = 7 // separate cache key so other tests are unaffected
	rtMu.Unlock()
	t.Cleanup(func() {
		rtMu.Lock()
		rtVal = prev
		rtMu.Unlock()
	})

	first := getTLSClient()
	if _, ok := first.(*debugTLSClient); !ok {
		t.Fatalf("first client is %T, want *debugTLSClient", first)
	}
	second := getTLSClient()
	if _, ok := second.(*debugTLSClient); !ok {
		t.Fatalf("cache hit returned %T, want *debugTLSClient (dump would be skipped)", second)
	}
	if first != second {
		t.Error("cache did not return the same client")
	}
}

func TestSetupDebugHTTPWritesFile(t *testing.T) {
	path := t.TempDir() + "/dump.log"
	withDebugGlobals(t, false, false, 64, os.Stderr)

	setupDebugHTTP(path, true, 64, true)
	debugHTTPWriterMu.Lock()
	writer := debugHTTPWriter
	debugHTTPWriterMu.Unlock()
	t.Cleanup(func() {
		if f, ok := writer.(*os.File); ok {
			f.Close()
		}
	})

	rtMu.Lock()
	rtVal.DebugHTTP = true
	rtMu.Unlock()

	stub := &stubTLSClient{}
	client := &debugTLSClient{HttpClient: stub}
	req, _ := fhttp.NewRequest("GET", "https://gemini.google.com/app", nil)
	req.Header.Set("X-File-Test", "1")
	if _, err := client.Do(req); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "X-File-Test: 1") {
		t.Errorf("file dump missing header:\n%s", data)
	}
}
