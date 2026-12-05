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

// 上游请求转储。
//
// 这个功能只解决一个问题：把「发往 Google 的那条请求到底长什么样」原样看出来 ——
// 方法、完整 URL、全部请求头（UA / Sec-CH-UA / Sec-Fetch-* / Cookie / SAPISIDHASH /
// X-Goog-* / bl / f.sid …），可选再带一小段 body。排查 TLS 指纹与 header 对不上、
// cookie 没带上、账号路由走错、代理改写了请求时，靠 requests 表里的元数据和普通
// 日志是看不出来的。
//
// 两个传输层都覆盖：
//   - 走代理时是 stdlib net/http，用 debugTransport 包 RoundTripper；
//   - 直连时是 tls-client，用 debugTLSClient 包 HttpClient.Do。
//
// 捕获默认开启（debug_http），最近 debugHTTPRingCapacity 条留在内存里，面板
// 「HTTP 抓包」页展示并可复制。--debug-http 额外把每条转储打到 stderr / 文件。
//
// 这不是抓包级的字节还原：它打印的是「交给传输层的请求」，Transport 自己补的
// Accept-Encoding / Connection 之类不会出现（Host / Content-Length 会补上）。
// 要逐字节看线上流量，仍然得在代理那一层用 mitmproxy。

const (
	defaultDebugHTTPBodyLimit = 1024
	// 200 条 ×（头 ~3KB + body 预览 1KB）≈ 1MB 内存，够翻最近的请求，也不至于把
	// 常驻进程吃胖。重启即清空。
	debugHTTPRingCapacity = 200
)

// CapturedRequest 是面板里一条可查看 / 复制的请求记录。Text 是完整的原始转储，
// 列表接口不下发它（太重），只有按 id 查详情时才带。
type CapturedRequest struct {
	ID        uint64 `json:"id"`
	TS        int64  `json:"ts"` // unix 毫秒
	Time      string `json:"time"`
	Transport string `json:"transport"` // direct | proxy
	Method    string `json:"method"`
	URL       string `json:"url"`
	Host      string `json:"host"`
	BodyTotal int64  `json:"body_total"`
	BodyShown int    `json:"body_shown"`
	Redacted  bool   `json:"redacted"`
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

// List 返回最新的 limit 条（新的在前）。withText=false 时去掉完整转储。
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

// setupDebugHTTP 应用 --debug-http-* 参数。console 为真时每条捕获额外打到
// stderr / 文件；捕获本身由运行时配置 debug_http 控制，默认开。
// 输出文件打不开时退回 stderr，不阻断启动。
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
		fmt.Fprintf(os.Stderr, "[debug-http] 打不开 %s: %v（改用 stderr）\n", file, err)
		return
	}
	debugHTTPWriterMu.Lock()
	debugHTTPWriter = f
	debugHTTPWriterMu.Unlock()
}

// debugHTTPActive 每次请求现读运行时配置：面板开关改完立刻生效。
func debugHTTPActive() bool {
	return rtCfg().DebugHTTP
}

// recordCapturedRequest 存进内存环，按需再抄一份到 stderr / 文件。
func recordCapturedRequest(c CapturedRequest) {
	debugHTTPRing.Add(c)
	if debugHTTPConsole.Load() {
		writeDebugDump(c.Text)
	}
}

// debugTransport 包住 stdlib 的 RoundTripper（走代理那条路）。
type debugTransport struct {
	base http.RoundTripper
}

func (t *debugTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !debugHTTPActive() || req == nil {
		return t.base.RoundTrip(req)
	}
	recordCapturedRequest(captureHTTPRequest(req, "proxy"))
	return t.base.RoundTrip(req)
}

// debugTLSClient 包住 tls-client 的 HttpClient（直连真指纹那条路）。
// 内嵌接口：除了 Do 之外的十几个方法原样转发。
type debugTLSClient struct {
	tls_client.HttpClient
}

func (c *debugTLSClient) Do(req *fhttp.Request) (*fhttp.Response, error) {
	if !debugHTTPActive() || req == nil {
		return c.HttpClient.Do(req)
	}
	recordCapturedRequest(captureFHTTPRequest(req, "direct"))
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

// —— 两个请求类型的薄适配 ——

type dumpRequest struct {
	method        string
	url           string
	proto         string
	host          string
	header        map[string][]string
	contentLength int64
	hasBody       bool
}

func captureHTTPRequest(req *http.Request, transport string) CapturedRequest {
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
	}, preview, total, transport)
}

func captureFHTTPRequest(req *fhttp.Request, transport string) CapturedRequest {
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
	}, preview, total, transport)
}

// buildCapturedRequest 生成面板条目和可复制的原始文本。body 预览已经在
// captureBody 里读完并接回去了，这里只负责排版。
func buildCapturedRequest(r dumpRequest, preview []byte, total int64, transport string) CapturedRequest {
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
		Text:      b.String(),
	}
}

type headerEntry struct{ key, value string }

// collectHeaders 把请求头整理成稳定顺序的输出。Host 优先，其次 Content-Length /
// Transfer-Encoding，其余按名字排序，同名的多个值各占一行。第二返回值表示是否
// 真的打码了某个凭证头（面板据此显示「已打码」标记）。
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
		// fhttp 把 header 顺序塞在同名字典里，不是真实 header，别打出来。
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

// sensitiveHeaders 默认打码的头：带凭证的那些。--debug-http-secrets 可看明文。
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
	// 值里的换行会把一行日志劈开、伪造出新的头行，先压平。
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	if secrets || !sensitiveHeaders[strings.ToLower(name)] {
		return value
	}
	switch strings.ToLower(name) {
	case "cookie", "cookie2", "set-cookie":
		return redactCookie(value)
	case "authorization", "proxy-authorization":
		// 保留 scheme（Bearer / SAPISIDHASH / Basic），只抹掉凭证本身。
		if i := strings.IndexByte(value, ' '); i > 0 {
			return value[:i] + " <redacted>"
		}
		return "<redacted>"
	default:
		return "<redacted>"
	}
}

// redactCookie 保留 cookie 名、抹掉值：能看出带了哪些项、有没有 OSID / SAPISID，
// 又不把登录态写进日志。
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

// captureBody 读前 limit 字节做预览，返回 (预览, 拼回原 body 的 reader, 总长)。
// 只在 Content-Length 已知且为正时读，避免对 chunked / 流式 body 提前阻塞。
// replay 非 nil 时调用方要把它换回 req.Body，由传输层最后 Close 原 body。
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

// sanitizePreview 保留可读字符；控制字符和非法 UTF-8 换成点，避免把终端写花。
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
