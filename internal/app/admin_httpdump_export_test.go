package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func seedDumpExport(t *testing.T) {
	t.Helper()
	withDebugGlobals(t, true, false, 0, nil)
	debugHTTPRing.Clear()
	debugHTTPRing.Add(CapturedRequest{
		ID: 1, Time: "2026-12-06T10:00:00+02:00", Transport: "direct",
		Method: "POST", URL: "https://gemini.google.com/_/BardChatUi/data/x?q=1",
		Host: "gemini.google.com", SourceIP: "127.0.0.1", EgressIP: "37.142.105.10",
		BodyTotal: 42, BodyShown: 42,
		Text: "POST /_/BardChatUi/data/x?q=1 HTTP/1.1\r\nHost: gemini.google.com\r\n\r\n<unsafe>",
	})
}

func TestHTTPDumpExportCSV(t *testing.T) {
	seedDumpExport(t)
	rr := httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest(http.MethodGet, "/admin/api/httpdump?format=csv&limit=200", nil))
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if !strings.Contains(rr.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("content-type = %q", rr.Header().Get("Content-Type"))
	}
	if !strings.Contains(rr.Header().Get("Content-Disposition"), `filename="http-dump-`) {
		t.Fatalf("disposition = %q", rr.Header().Get("Content-Disposition"))
	}
	body := rr.Body.String()
	for _, want := range []string{"source_ip", "egress_ip", "127.0.0.1", "37.142.105.10", "gemini.google.com"} {
		if !strings.Contains(body, want) {
			t.Fatalf("CSV missing %q:\n%s", want, body)
		}
	}
}

func TestHTTPDumpExportCSVFormulaSafe(t *testing.T) {
	seedDumpExport(t)
	debugHTTPRing.Clear()
	debugHTTPRing.Add(CapturedRequest{ID: 2, Host: "=HYPERLINK(\"x\")", Method: "GET", EgressIP: "192.0.2.1"})
	rr := httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest(http.MethodGet, "/admin/api/httpdump?format=csv", nil))
	if !strings.Contains(rr.Body.String(), `"'=HYPERLINK`) {
		t.Fatalf("formula not escaped:\n%s", rr.Body.String())
	}
}

func TestHTTPDumpExportHTML(t *testing.T) {
	seedDumpExport(t)
	rr := httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest(http.MethodGet, "/admin/api/httpdump?format=html", nil))
	if rr.Code != 200 || !strings.Contains(rr.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("status/type = %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	body := rr.Body.String()
	for _, want := range []string{"HTTP Dump", "127.0.0.1", "37.142.105.10", "&lt;unsafe&gt;", "gemini.google.com"} {
		if !strings.Contains(body, want) {
			t.Fatalf("HTML missing %q", want)
		}
	}
	if strings.Contains(body, "<unsafe>") {
		t.Fatal("raw request was not HTML-escaped")
	}
}

func TestHTTPDumpExportRawIncludesIPs(t *testing.T) {
	seedDumpExport(t)
	rr := httptest.NewRecorder()
	handleAdminHTTPDump(rr, httptest.NewRequest(http.MethodGet, "/admin/api/httpdump?format=raw", nil))
	if rr.Code != 200 || !strings.Contains(rr.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("status/type = %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	body := rr.Body.String()
	for _, want := range []string{
		"source_ip (caller): 127.0.0.1",
		"egress_ip (Google): 37.142.105.10",
		"--- raw request ---",
		"POST /_/BardChatUi/data/x?q=1 HTTP/1.1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("raw export missing %q:\n%s", want, body)
		}
	}
}
