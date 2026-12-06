package app

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

// Upstream HTTP request dumps.
//
// This exists to answer one question: what exactly does the request to Google look
// like? Method, full URL, every header (UA / Sec-CH-UA / Sec-Fetch-* / Cookie /
// SAPISIDHASH / X-Goog-* / bl / f.sid ...), plus an optional body preview. The
// requests table and normal logs never show the headers, which is what you need when
// the TLS fingerprint/headers disagree, cookies are missing, account routing is wrong,
// or a proxy is rewriting the request.
//
// Both transports are covered:
//   - proxied requests use stdlib net/http, wrapped via debugTransport (RoundTripper);
//   - direct requests use tls-client, wrapped via debugTLSClient (HttpClient.Do).
//
// Capture is on by default (debug_http) and keeps the latest debugHTTPRingCapacity
// requests in memory; the admin "HTTP Dump" page lists and copies them. --debug-http
// additionally mirrors every dump to stderr / a file.
//
// This is not a byte-perfect packet capture: it prints the request as it enters the
// transport, so headers the transport adds later (Accept-Encoding, Connection) are
// absent (Host / Content-Length are synthesized). For byte-level traffic, use
// mitmproxy on the proxy leg.

const (
	defaultDebugHTTPBodyLimit = 262144
	// 200 entries x (256 KiB body cap + ~3 KB headers) ~= 52 MB worst case; typical
	// prompts are a few KB, so the real footprint stays far lower. Cleared on restart.
	debugHTTPRingCapacity = 200
)

// CapturedRequest is one request shown/copyable in the panel. Text is the complete
// raw dump; list responses omit it (too heavy) and only detail-by-id includes it.
type CapturedRequest struct {
	ID        uint64 `json:"id"`
	TS        int64  `json:"ts"` // unix milliseconds
	Time      string `json:"time"`
	Transport string `json:"transport"` // direct | proxy
	Method    string `json:"method"`
	URL       string `json:"url"`
	Host      string `json:"host"`
	BodyTotal int64  `json:"body_total"`
	BodyShown int    `json:"body_shown"`
	Redacted  bool   `json:"redacted"`
	SourceIP  string `json:"source_ip,omitempty"`
	EgressIP  string `json:"egress_ip,omitempty"`
	TraceID   string `json:"trace_id,omitempty"` // joins to requests.trace_id
	Text      string `json:"text,omitempty"`
}

type httpDumpRing struct {
	mu      sync.RWMutex
	entries []CapturedRequest
}

var debugHTTPRing = &httpDumpRing{}

func (r *httpDumpRing) Add(c CapturedRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= debugHTTPRingCapacity {
		copy(r.entries, r.entries[1:])
		r.entries = r.entries[:len(r.entries)-1]
	}
	r.entries = append(r.entries, c)
}

// List returns the newest limit entries (newest first). withText=false drops Text.
func (r *httpDumpRing) List(limit int, withText bool) []CapturedRequest {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 || limit > len(r.entries) {
		limit = len(r.entries)
	}
	out := make([]CapturedRequest, 0, limit)
	for i := len(r.entries) - 1; i >= 0 && len(out) < limit; i-- {
		c := r.entries[i]
		if !withText {
			c.Text = ""
		}
		out = append(out, c)
	}
	return out
}

func (r *httpDumpRing) Get(id uint64) (CapturedRequest, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for i := len(r.entries) - 1; i >= 0; i-- {
		if r.entries[i].ID == id {
			return r.entries[i], true
		}
	}
	return CapturedRequest{}, false
}

func (r *httpDumpRing) Clear() {
	r.mu.Lock()
	r.entries = nil
	r.mu.Unlock()
}

func (r *httpDumpRing) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

var (
	debugHTTPSeq       atomic.Uint64
	debugHTTPSecrets   atomic.Bool
	debugHTTPBodyLimit atomic.Int64
	debugHTTPConsole   atomic.Bool
	debugHTTPWriterMu  sync.Mutex
	debugHTTPWriter    io.Writer = os.Stderr
)

func init() {
	debugHTTPBodyLimit.Store(defaultDebugHTTPBodyLimit)
}

// setupDebugHTTP applies the --debug-http-* flags. When console is true every capture
// is also written to stderr / the file; capture itself is controlled by the runtime
// debug_http setting (on by default). If the file cannot be opened, fall back to
// stderr instead of failing startup.
func setupDebugHTTP(file string, secrets bool, bodyLimit int, console bool) {
	if bodyLimit < 0 {
		bodyLimit = 0
	}
	debugHTTPBodyLimit.Store(int64(bodyLimit))
	debugHTTPSecrets.Store(secrets)
	debugHTTPConsole.Store(console || file != "")
	if file == "" {
		return
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[debug-http] cannot open %s: %v (falling back to stderr)\n", file, err)
		return
	}
	debugHTTPWriterMu.Lock()
	debugHTTPWriter = f
	debugHTTPWriterMu.Unlock()
}

// debugHTTPActive reads the runtime config per request, so the panel toggle applies
// immediately.
func debugHTTPActive() bool {
	return rtCfg().DebugHTTP
}

// recordCapturedRequest stores the capture in the memory ring and mirrors it to
// stderr / the file when console output is enabled.
func recordCapturedRequest(c CapturedRequest) {
	debugHTTPRing.Add(c)
	persistHTTPDump(c)      // panel ring cache (http_dumps, newest 200)
	go insertHTTPDumpLog(c) // full research history (http_dump_log), off the request path
	if debugHTTPConsole.Load() {
		writeDebugDump(c.Text)
	}
}

// debugTransport wraps stdlib's RoundTripper (the proxied path).
type debugTransport struct {
	base     http.RoundTripper
	proxyURL string
}

func (t *debugTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return t.base.RoundTrip(req)
	}
	sourceIP := sourceIPFromContext(req.Context())
	if !debugHTTPActive() {
		return t.base.RoundTrip(req)
	}
	c := captureHTTPRequest(req, "proxy", sourceIP)
	c.EgressIP = egressDisplay(t.proxyURL)
	c.TraceID = traceFromContext(req.Context())
	recordCapturedRequest(c)
	return t.base.RoundTrip(req)
}

// debugTLSClient wraps tls-client's HttpClient (the direct fingerprint path).
// It embeds the interface, so every method except Do is forwarded unchanged.
type debugTLSClient struct {
	tls_client.HttpClient
}

func (c *debugTLSClient) Do(req *fhttp.Request) (*fhttp.Response, error) {
	if req == nil {
		return c.HttpClient.Do(req)
	}
	sourceIP := sourceIPFromContext(req.Context())
	if !debugHTTPActive() {
		return c.HttpClient.Do(req)
	}
	cr := captureFHTTPRequest(req, "direct", sourceIP)
	cr.EgressIP = egressDisplay("")
	cr.TraceID = traceFromContext(req.Context())
	recordCapturedRequest(cr)
	return c.HttpClient.Do(req)
}

func writeDebugDump(s string) {
	if s == "" {
		return
	}
	debugHTTPWriterMu.Lock()
	defer debugHTTPWriterMu.Unlock()
	if debugHTTPWriter == nil {
		return
	}
	_, _ = io.WriteString(debugHTTPWriter, s)
}

// -- thin adapters for the two request types --

type dumpRequest struct {
	method        string
	url           string
	proto         string
	host          string
	header        map[string][]string
	contentLength int64
	hasBody       bool
}

func captureHTTPRequest(req *http.Request, transport string, sourceIP ...string) CapturedRequest {
	preview, replay, total := captureBody(req.Body, req.ContentLength)
	if replay != nil {
		req.Body = replay
	}
	host := req.Host
	rawURL := ""
	if req.URL != nil {
		rawURL = req.URL.String()
		if host == "" {
			host = req.URL.Host
		}
	}
	return buildCapturedRequest(dumpRequest{
		method:        req.Method,
		url:           rawURL,
		proto:         req.Proto,
		host:          host,
		header:        req.Header,
		contentLength: req.ContentLength,
		hasBody:       req.Body != nil,
	}, preview, total, transport, firstString(sourceIP))
}

func captureFHTTPRequest(req *fhttp.Request, transport string, sourceIP ...string) CapturedRequest {
	preview, replay, total := captureBody(req.Body, req.ContentLength)
	if replay != nil {
		req.Body = replay
	}
	host := req.Host
	rawURL := ""
	if req.URL != nil {
		rawURL = req.URL.String()
		if host == "" {
			host = req.URL.Host
		}
	}
	return buildCapturedRequest(dumpRequest{
		method:        req.Method,
		url:           rawURL,
		proto:         req.Proto,
		host:          host,
		header:        req.Header,
		contentLength: req.ContentLength,
		hasBody:       req.Body != nil,
	}, preview, total, transport, firstString(sourceIP))
}

func firstString(v []string) string {
	if len(v) > 0 {
		return v[0]
	}
	return ""
}

// buildCapturedRequest creates the panel entry and the copyable raw text. The body
// preview was already read and reattached by captureBody; this only formats it.
func buildCapturedRequest(r dumpRequest, preview []byte, total int64, transport, sourceIP string) CapturedRequest {
	id := debugHTTPSeq.Add(1)
	now := time.Now()

	proto := r.proto
	if proto == "" {
		proto = "HTTP/1.1"
	}

	entries, redacted := collectHeaders(r.header, r.host, r.contentLength, r.hasBody)

	var b strings.Builder
	fmt.Fprintf(&b, "===== DEBUG HTTP #%d %s =====\n", id, now.Format("2006-01-02T15:04:05.000Z07:00"))
	fmt.Fprintf(&b, "%s %s %s\n", r.method, r.url, proto)
	for _, e := range entries {
		fmt.Fprintf(&b, "%s: %s\n", e.key, e.value)
	}
	b.WriteString("\n")

	if len(preview) > 0 {
		if total > int64(len(preview)) {
			fmt.Fprintf(&b, "-- body: %d bytes total, first %d shown --\n", total, len(preview))
		} else {
			fmt.Fprintf(&b, "-- body: %d bytes --\n", total)
		}
		b.WriteString(sanitizePreview(preview))
		if !bytes.HasSuffix(preview, []byte("\n")) {
			b.WriteString("\n")
		}
	} else if r.hasBody && debugHTTPBodyLimit.Load() > 0 && r.contentLength < 0 {
		b.WriteString("-- body: unknown length (streamed), not captured --\n")
	}

	fmt.Fprintf(&b, "===== END DEBUG HTTP #%d =====\n", id)

	return CapturedRequest{
		ID:        id,
		TS:        now.UnixMilli(),
		Time:      now.Format("15:04:05"),
		Transport: transport,
		Method:    r.method,
		URL:       r.url,
		Host:      r.host,
		BodyTotal: total,
		BodyShown: len(preview),
		Redacted:  redacted,
		SourceIP:  sourceIP,
		Text:      b.String(),
	}
}

type headerEntry struct{ key, value string }

// collectHeaders turns request headers into a stable order: Host first, then
// Content-Length / Transfer-Encoding, then the rest sorted by name, with one line
// per value. The second return value reports whether a credential header was actually
// redacted (the panel uses it for the "redacted" badge).
func collectHeaders(h map[string][]string, host string, contentLength int64, hasBody bool) ([]headerEntry, bool) {
	lower := make(map[string]bool, len(h))
	for k := range h {
		lower[strings.ToLower(k)] = true
	}

	var entries []headerEntry
	if host != "" && !lower["host"] {
		entries = append(entries, headerEntry{"Host", host})
	}
	if hasBody && !lower["content-length"] && !lower["transfer-encoding"] {
		switch {
		case contentLength > 0:
			entries = append(entries, headerEntry{"Content-Length", fmt.Sprintf("%d", contentLength)})
		case contentLength < 0:
			entries = append(entries, headerEntry{"Transfer-Encoding", "chunked"})
		}
	}

	keys := make([]string, 0, len(h))
	for k := range h {
		// fhttp stores header order in the same map under a magic key; it is not a real
		// header, so do not print it.
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "header-order:") || strings.HasPrefix(lk, "pheader-order:") {
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return strings.ToLower(keys[i]) < strings.ToLower(keys[j])
	})

	secrets := debugHTTPSecrets.Load()
	redacted := false
	for _, k := range keys {
		vals := h[k]
		if len(vals) == 0 {
			entries = append(entries, headerEntry{textproto.CanonicalMIMEHeaderKey(k), ""})
			continue
		}
		if !secrets && sensitiveHeaders[strings.ToLower(k)] {
			redacted = true
		}
		for _, v := range vals {
			entries = append(entries, headerEntry{textproto.CanonicalMIMEHeaderKey(k), redactHeader(k, v, secrets)})
		}
	}
	return entries, redacted
}

// sensitiveHeaders are the credential-bearing headers redacted by default.
// --debug-http-secrets prints them in clear.
var sensitiveHeaders = map[string]bool{
	"cookie":              true,
	"cookie2":             true,
	"set-cookie":          true,
	"authorization":       true,
	"proxy-authorization": true,
	"x-api-key":           true,
	"x-goog-api-key":      true,
}

func redactHeader(name, value string, secrets bool) string {
	// A newline in a value would split the log line and forge a new header line;
	// flatten it first.
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	if secrets || !sensitiveHeaders[strings.ToLower(name)] {
		return value
	}
	switch strings.ToLower(name) {
	case "cookie", "cookie2", "set-cookie":
		return redactCookie(value)
	case "authorization", "proxy-authorization":
		// Keep the scheme (Bearer / SAPISIDHASH / Basic), redact only the credential.
		if i := strings.IndexByte(value, ' '); i > 0 {
			return value[:i] + " <redacted>"
		}
		return "<redacted>"
	default:
		return "<redacted>"
	}
}

// redactCookie keeps cookie names and masks values: you can still see which items
// were sent (OSID / SAPISID present?) without writing a live session into logs.
func redactCookie(v string) string {
	parts := strings.Split(v, ";")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			parts[i] = ""
			continue
		}
		if j := strings.IndexByte(p, '='); j >= 0 {
			parts[i] = p[:j+1] + "<redacted>"
		} else {
			parts[i] = p + "=<redacted>"
		}
	}
	return strings.Join(parts, "; ")
}

// captureBody reads up to limit bytes for the preview and returns (preview, reader
// that replays the original body, total length). It only reads when Content-Length is
// known and positive, so chunked/streaming bodies are not blocked early. When replay
// is non-nil the caller must install it back into req.Body; the transport closes the
// original body.
func captureBody(body io.ReadCloser, contentLength int64) ([]byte, io.ReadCloser, int64) {
	if body == nil || debugHTTPBodyLimit.Load() <= 0 || contentLength <= 0 {
		return nil, nil, contentLength
	}
	limit := int(debugHTTPBodyLimit.Load())
	buf, _ := io.ReadAll(io.LimitReader(body, int64(limit)))
	replay := &replayReadCloser{
		Reader: io.MultiReader(bytes.NewReader(buf), body),
		Closer: body,
	}
	return buf, replay, contentLength
}

type replayReadCloser struct {
	io.Reader
	io.Closer
}

// sanitizePreview keeps printable characters; control characters and invalid UTF-8
// become dots so the terminal/log stays readable.
func sanitizePreview(b []byte) string {
	s := strings.ToValidUTF8(string(b), ".")
	var out strings.Builder
	out.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			out.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			out.WriteByte('.')
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}
