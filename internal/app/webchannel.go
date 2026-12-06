package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

// New-protocol processSession (Google WebChannel), toggled by web_channel.
//
// The backend didn't change, the transport layer did: the upstream still sends the StreamGenerate
// inner array, and the downstream frames still carry the old response array
// ([null,[cid,rid],null,null,[[rc,[body]…]]…]). So here we wrap the downstream frames into
// old-format wrb.fr lines for the caller, and body, reasoning chain, model name, downgrade
// detection, and media retrieval are all reused as-is.
//
// Flow (host is geminiweb-pa.clients6.google.com):
//  1. Handshake POST count=0: get gsessionid (response header) and SID (response body). Auth is
//     bound to the session at this step: the API key, model header, and SAPISIDHASH in
//     $httpHeaders, plus the cookie this request itself carries.
//  2. Downstream GET long-poll: frames are "length\n JSON" back-to-back. The server closes after
//     about 60 seconds idle, so reconnect with AID.
//  3. Upstream POST: ofs=0 sends inner (body slot left empty); after the downstream acks, wait
//     wcPromptGap then send ofs=1 body; after the "generation done" marker, send ofs=2 to finish,
//     and the server sends the remaining frames (title etc.) then the end frame [null,null,null,[]].
//
// Measured criteria (2026-11-02, item-by-item comparison on a logged-in account):
//   - Sending ofs=2 right after the body: session id and title present, no body — it's the finish
//     signal, so you must wait for generation to complete.
//   - Handshake $httpHeaders carries SAPISIDHASH while the handshake request carries no cookie:
//     status 16 "missing credential". So the authorization header is only added when a cookie is
//     present, and the cookie is carried on every step.
//   - Not declaring X-WebChannel-Content-Type: application/json+protobuf: 400 "Root element must be
//     a message" — the server parses as proto3 JSON and rejects the JSPB array.
//   - GET without credentials and without SAPISIDHASH doesn't affect the result.
//   - Sending the body immediately after ofs=0: mostly returns only session id and rid, no
//     generation, see wcPromptGap.
//
// Coverage: this single-turn path (streamGenerateOnce) — text (3.6 Flash / 3.1 Pro / Flash-Lite,
// streaming and non-streaming), image input, image generation, and anonymous all work. Multi-turn
// continuation (conversation.go) still uses the old endpoint.
// Known limitation: extended thinking didn't switch on — model header field 16 is sent as usual,
// but the report still says "3.1 Pro" rather than "3.1 Pro High". Music and video untested.
const wcEndpoint = "https://geminiweb-pa.clients6.google.com/v1/processSession"

// wcAckWait is the upper bound for waiting on the ofs=0 ack; the body is sent anyway if it's not received by then.
const wcAckWait = 3 * time.Second

// wcPromptGap is the time to wait after receiving the ofs=0 ack and before sending the body.
//
// The ack only means it was received, not that the session is ready: sending the body right after
// the ack succeeds measured about 1 in 6 times on the same account in a row, the rest returning
// only session id and rid with no generation, or a generic failure message; with a 500ms gap, 5 in
// a row all succeed. The browser sends ofs=0 while the user is still typing, and the body usually
// arrives several seconds later, so this gap is naturally present anyway.
const wcPromptGap = 500 * time.Millisecond

// wcRequest is the full input needed for one new-protocol request.
type wcRequest struct {
	Inner    []interface{} // the inner sent at ofs=0, body slot left empty
	Prompt   string        // the body sent at ofs=1
	HexID    string
	Mode     int
	Think    int
	Cookie   string
	SAPISID  string
	AuthUser int
	SourceIP string
}

// wcStatusError is the error the server gives in a downstream frame ({"__sm__":{"status":…}}).
type wcStatusError struct {
	Code int // google.rpc.Code (16=UNAUTHENTICATED) or HTTP status code (400)
	Msg  string
}

func (e *wcStatusError) Error() string {
	return fmt.Sprintf("processSession status %d: %s", e.Code, e.Msg)
}

// httpStatus maps a downstream error to an HTTP status, for the upper layer's retry and cookie
// health logic. Only 16 (missing/invalid credential) counts as a cookie error; 7 (API key not
// recognized) is our problem and must not be charged to the account.
func (e *wcStatusError) httpStatus() int {
	switch e.Code {
	case 16:
		return 401
	case 400:
		return 400
	}
	return 502
}

// --- API key ---

// d2zJAe from the page's WIZ. Unrelated to login state (the anonymous page and login page are the
// same one), so caching per egress is unnecessary; one global copy.
var wcKeyRe = regexp.MustCompile(`"d2zJAe":"(AIza[0-9A-Za-z_-]{35})"`)

const wcKeyTTL = 6 * time.Hour

var (
	wcKeyMu sync.Mutex
	wcKey   string
	wcKeyAt time.Time
)

func webChannelAPIKey(proxyURL string) (string, error) {
	wcKeyMu.Lock()
	defer wcKeyMu.Unlock()
	if wcKey != "" && time.Since(wcKeyAt) < wcKeyTTL {
		return wcKey, nil
	}
	body, err := fetchAppPage("", 0, proxyURL)
	if err != nil {
		if wcKey != "" {
			return wcKey, nil // page fetch failed, use the old one; the key rarely changes
		}
		return "", fmt.Errorf("fetch processSession API key: %w", err)
	}
	m := wcKeyRe.FindSubmatch(body)
	if m == nil {
		if wcKey != "" {
			return wcKey, nil
		}
		return "", errors.New("fetch processSession API key: no d2zJAe in page")
	}
	wcKey, wcKeyAt = string(m[1]), time.Now()
	return wcKey, nil
}

// --- request headers ---

// wcModelHeaderBin is the proto version of x-goog-ext-525001261-jspb: JSPB array index n ↔ proto
// field n+1. Field 1=1, 5=hex, 15=mode, 16=think. As with the old protocol, the server selects the
// model from this header, not the payload.
func wcModelHeaderBin(hexID string, mode, think int) string {
	var b []byte
	b = append(b, 0x08, 0x01)
	if hexID != "" {
		b = append(b, 0x2a)
		b = appendVarint(b, uint64(len(hexID)))
		b = append(b, hexID...)
	}
	if mode > 0 {
		b = append(b, 0x78) // 15<<3|0
		b = appendVarint(b, uint64(mode))
	}
	if think > 0 {
		b = append(b, 0x80, 0x01) // 16<<3|0
		b = appendVarint(b, uint64(think))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

// wcHTTPHeaders is the value of $httpHeaders in the handshake URL (joined as "K:V\r\n").
// The authorization header is only added when a cookie is present: an authorization header without
// a cookie makes the server report "missing credential" (see the file header). The new protocol's
// host can't carry a /u/N path, so account selection relies on X-Goog-AuthUser (as per the browser
// capture).
func wcHTTPHeaders(apiKey string, r wcRequest) string {
	var b strings.Builder
	add := func(k, v string) { b.WriteString(k + ":" + v + "\r\n") }
	add("X-Goog-Api-Key", apiKey)
	add("x-goog-ext-525001261-bin", wcModelHeaderBin(r.HexID, r.Mode, r.Think))
	add("X-WebChannel-Content-Type", "application/json+protobuf")
	if r.Cookie != "" && r.SAPISID != "" {
		add("Authorization", makeSAPISIDHash(r.SAPISID))
		add("X-Goog-AuthUser", strconv.Itoa(r.AuthUser))
	}
	return b.String()
}

func wcZX() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}

// --- HTTP ---

type wcResp struct {
	status    int
	setCookie []string
	sessionID string
	body      io.ReadCloser
}

// wcSend sends one request. Same egress rule as doGeminiRequest: with a proxy configured use
// stdlib, for a direct connection use tls-client.
func wcSend(ctx context.Context, method, u, body, cookie, proxyURL string) (*wcResp, error) {
	headers := map[string]string{
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Origin":          "https://gemini.google.com",
		"Referer":         "https://gemini.google.com/",
	}
	if method == "POST" {
		headers["Content-Type"] = "application/x-www-form-urlencoded"
	}
	if cookie != "" {
		headers["Cookie"] = cookie
	}
	if ip := sourceIPFromContext(ctx); ip != "" {
		headers[debugSourceIPHeader] = ip
	}
	var rd io.Reader
	if method == "POST" {
		rd = strings.NewReader(body)
	}
	if proxyURL != "" {
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return nil, err
		}
		applyChromeHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := getStdlibClient(proxyURL).Do(req)
		if err != nil {
			return nil, wcRedactErr(err)
		}
		return &wcResp{resp.StatusCode, resp.Header.Values("Set-Cookie"),
			resp.Header.Get("X-HTTP-Session-Id"), resp.Body}, nil
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	applyBrowserFHeaders(req)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := getTLSClient().Do(req)
	if err != nil {
		return nil, wcRedactErr(err)
	}
	return &wcResp{resp.StatusCode, resp.Header.Values("Set-Cookie"),
		resp.Header.Get("X-HTTP-Session-Id"), resp.Body}, nil
}

// wcRedactErr strips the query string from the URL in a connection-layer error. stdlib and fhttp
// Do failures return a *url.Error whose Error() carries the full URL: the handshake URL's
// $httpHeaders holds SAPISIDHASH and the API key, and the up/downstream URLs hold the session id,
// so re-raising it as-is would leak into logs, request records, and the error returned to the
// client. Err is preserved, so timeout detection is unaffected.
func wcRedactErr(err error) error {
	ue, ok := err.(*url.Error)
	if !ok {
		return err
	}
	cp := *ue
	if i := strings.IndexByte(cp.URL, '?'); i >= 0 {
		cp.URL = cp.URL[:i] + "?<redacted>"
	}
	return &cp
}

// --- frames ---

// wcItem is one [id, payload] entry in a downstream frame.
type wcItem struct {
	ID      int64
	Payload json.RawMessage
}

// wcReadFrames reads [id,payload] entries from r frame by frame and hands each to fn; stops when fn
// returns false.
//
// The frame format is "length\n JSON" back-to-back with no separator. The length is counted as a
// JS string length (UTF-16 code units), which doesn't match Go's byte count, so we don't slice by
// length: read the length as a JSON number and discard it, and what follows immediately is one
// complete JSON value that json.Decoder can find the boundary of itself.
func wcReadFrames(r io.Reader, fn func(wcItem) bool) error {
	dec := json.NewDecoder(r)
	for {
		var n json.Number
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var frame []json.RawMessage
		if err := dec.Decode(&frame); err != nil {
			return err
		}
		for _, it := range frame {
			var pair []json.RawMessage
			if json.Unmarshal(it, &pair) != nil || len(pair) < 2 {
				continue
			}
			id, _ := strconv.ParseInt(string(pair[0]), 10, 64)
			if !fn(wcItem{ID: id, Payload: pair[1]}) {
				return nil
			}
		}
	}
}

// wcEvent is the meaning of one downstream payload.
type wcEvent struct {
	Line string // wrb.fr line wrapped into the old format (only when there is content)
	Ack  bool   // the server's ack of ofs=0 (message [[]])
	Done bool   // generation-done marker
	End  bool   // stream end ([[null,null,null,[]]] or ["close"])
	Err  *wcStatusError
}

// wcClassify parses one downstream payload.
//
// The payload is a control frame (["noop"] / ["close"]), an error ({"__sm__":…}), or an array
// holding a single message [msg]. Content message shape:
// [null,[seq,null×5,[[flag,[rid],null,[null,null,null,X]]]]], where X is the old response's inner
// array; flag=1 means generation done. The end message is [null,null,null,[]].
func wcClassify(p json.RawMessage) wcEvent {
	s := strings.TrimSpace(string(p))
	switch s {
	case `["noop"]`:
		return wcEvent{}
	case `["close"]`:
		return wcEvent{End: true}
	}
	if strings.HasPrefix(s, "{") {
		if e := wcParseStatus(p); e != nil {
			return wcEvent{Err: e}
		}
		return wcEvent{}
	}
	var msgs []json.RawMessage
	if json.Unmarshal(p, &msgs) != nil || len(msgs) == 0 {
		return wcEvent{}
	}
	msg := strings.TrimSpace(string(msgs[0]))
	switch msg {
	case `[null,null,null,[]]`:
		return wcEvent{End: true}
	case `[[]]`:
		return wcEvent{Ack: true}
	}
	var top []json.RawMessage
	if json.Unmarshal([]byte(msg), &top) != nil || len(top) < 2 {
		return wcEvent{}
	}
	var body []json.RawMessage
	if json.Unmarshal(top[1], &body) != nil || len(body) < 7 {
		return wcEvent{}
	}
	var cands [][]json.RawMessage
	if json.Unmarshal(body[6], &cands) != nil || len(cands) == 0 || len(cands[0]) < 4 {
		return wcEvent{}
	}
	ev := wcEvent{Done: strings.TrimSpace(string(cands[0][0])) == "1"}
	var wrap []json.RawMessage
	if json.Unmarshal(cands[0][3], &wrap) != nil || len(wrap) < 4 {
		return ev
	}
	inner := strings.TrimSpace(string(wrap[3]))
	if inner == "" || inner == "null" {
		return ev
	}
	line, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", nil, inner}})
	ev.Line = string(line)
	return ev
}

// wcParseStatus parses {"__sm__":{"status":…}}. Two shapes observed:
//
//	[[[16,"Request is missing required authentication credential…"]]]
//	[[{"error":{"code":400,"message":"Invalid JSON payload…"}}]]
func wcParseStatus(p json.RawMessage) *wcStatusError {
	var sm struct {
		SM struct {
			Status [][]json.RawMessage `json:"status"`
		} `json:"__sm__"`
	}
	if json.Unmarshal(p, &sm) != nil || len(sm.SM.Status) == 0 || len(sm.SM.Status[0]) == 0 {
		return nil
	}
	first := sm.SM.Status[0][0]
	var tuple []json.RawMessage
	if json.Unmarshal(first, &tuple) == nil && len(tuple) >= 1 {
		e := &wcStatusError{}
		_ = json.Unmarshal(tuple[0], &e.Code)
		if len(tuple) >= 2 {
			_ = json.Unmarshal(tuple[1], &e.Msg)
		}
		return e
	}
	var obj struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(first, &obj) == nil && obj.Error.Code != 0 {
		return &wcStatusError{Code: obj.Error.Code, Msg: obj.Error.Message}
	}
	return &wcStatusError{Code: 2, Msg: truncate(string(p), 200)}
}

// --- main flow ---

// doWebChannelRequest sends one request over the new protocol; its return values align with
// doGeminiRequest: (HTTP status, old-format raw, TTFB in ms, Set-Cookie, err). A downstream error
// is mapped to a status code by wcStatusError.httpStatus with the body as the error text, so the
// upper layer's retry and cookie health logic works as-is.
func doWebChannelRequest(r wcRequest, proxyURL string, onLine func(string) error) (int, []byte, int64, []string, error) {
	sendAt := time.Now()
	apiKey, err := webChannelAPIKey(proxyURL)
	if err != nil {
		return 0, nil, 0, nil, err
	}
	timeout := time.Duration(rtCfg().RequestTimeout) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ctx = withSourceIP(ctx, r.SourceIP)

	var setCookie []string
	var setCookieMu sync.Mutex
	keepCookies := func(sc []string) {
		setCookieMu.Lock()
		setCookie = append(setCookie, sc...)
		setCookieMu.Unlock()
	}

	// 1) handshake
	rid := int64(10000 + rand.Intn(80000))
	hsURL := fmt.Sprintf("%s?VER=8&RID=%d&CVER=22&X-HTTP-Session-Id=gsessionid&$httpHeaders=%s&zx=%s&t=1",
		wcEndpoint, rid, url.QueryEscape(wcHTTPHeaders(apiKey, r)), wcZX())
	rid++
	hs, err := wcSend(ctx, "POST", hsURL, "count=0", r.Cookie, proxyURL)
	if err != nil {
		return 0, nil, 0, nil, err
	}
	keepCookies(hs.setCookie)
	hsBody, _ := io.ReadAll(io.LimitReader(hs.body, 1<<20))
	hs.body.Close()
	if hs.status != 200 {
		return hs.status, hsBody, 0, setCookie, nil
	}
	var sid string
	_ = wcReadFrames(strings.NewReader(string(hsBody)), func(it wcItem) bool {
		var arr []interface{}
		if json.Unmarshal(it.Payload, &arr) == nil && len(arr) >= 2 && arr[0] == "c" {
			sid, _ = arr[1].(string)
			return false
		}
		return true
	})
	gsid := hs.sessionID
	if sid == "" || gsid == "" {
		return 502, []byte("processSession handshake got no session: " + truncate(string(hsBody), 200)), 0, setCookie, nil
	}
	sess := fmt.Sprintf("gsessionid=%s&SID=%s", url.QueryEscape(gsid), url.QueryEscape(sid))

	// 2) downstream: a dedicated goroutine reads frames, reconnecting with AID whenever the server
	// closes the connection, until the stream ends or times out.
	var lastID atomic.Int64
	events := make(chan wcEvent, 64)
	getErr := make(chan error, 1)
	getReady := make(chan struct{})
	var readyOnce sync.Once
	go func() {
		defer close(events)
		for ctx.Err() == nil {
			gURL := fmt.Sprintf("%s?%s&VER=8&RID=rpc&AID=%d&CI=0&TYPE=xmlhttp&zx=%s&t=1",
				wcEndpoint, sess, lastID.Load(), wcZX())
			g, err := wcSend(ctx, "GET", gURL, "", r.Cookie, proxyURL)
			if err != nil {
				getErr <- err
				return
			}
			keepCookies(g.setCookie)
			if g.status != 200 {
				b, _ := io.ReadAll(io.LimitReader(g.body, 4096))
				g.body.Close()
				getErr <- fmt.Errorf("processSession downstream HTTP %d: %s", g.status, truncate(string(b), 200))
				return
			}
			readyOnce.Do(func() { close(getReady) })
			ended := false
			rerr := wcReadFrames(g.body, func(it wcItem) bool {
				if it.ID > lastID.Load() {
					lastID.Store(it.ID)
				}
				ev := wcClassify(it.Payload)
				if ev.Line == "" && !ev.Done && !ev.End && !ev.Ack && ev.Err == nil {
					return true
				}
				select {
				case events <- ev:
				case <-ctx.Done():
					return false
				}
				if ev.End || ev.Err != nil {
					ended = true
					return false
				}
				return true
			})
			g.body.Close()
			if ended {
				return
			}
			if rerr != nil && ctx.Err() == nil {
				getErr <- rerr
				return
			}
		}
	}()

	// 3) upstream
	post := func(ofs int, data interface{}) error {
		j, err := json.Marshal(data)
		if err != nil {
			return err
		}
		n := atomic.AddInt64(&rid, 1) - 1
		pURL := fmt.Sprintf("%s?VER=8&%s&RID=%d&AID=%d&zx=%s&t=1", wcEndpoint, sess, n, lastID.Load(), wcZX())
		resp, err := wcSend(ctx, "POST", pURL,
			fmt.Sprintf("count=1&ofs=%d&req0___data__=%s", ofs, url.QueryEscape(string(j))), r.Cookie, proxyURL)
		if err != nil {
			return err
		}
		keepCookies(resp.setCookie)
		b, _ := io.ReadAll(io.LimitReader(resp.body, 4096))
		resp.body.Close()
		if resp.status != 200 {
			return fmt.Errorf("processSession upstream ofs=%d HTTP %d: %s", ofs, resp.status, truncate(string(b), 200))
		}
		return nil
	}
	meta := []interface{}{1, r.HexID, "en", uuid.NewString()}
	ofs0 := []interface{}{[]interface{}{meta, 0, nil, nil, nil, nil, nil,
		[]interface{}{nil, nil, nil, nil, []interface{}{r.Inner, nil, nil, 1}}}}
	ofs1 := []interface{}{nil, []interface{}{1, nil, nil, nil, nil, nil, nil, nil, []interface{}{r.Prompt}}}
	ofs2 := []interface{}{nil, nil, nil, []interface{}{1}}
	// First wait for the downstream to be established: the ofs=0 ack is received over the
	// downstream, and without it established the ack can't arrive.
	select {
	case <-getReady:
	case e := <-getErr:
		return 0, nil, 0, setCookie, e
	case <-ctx.Done():
		return 0, nil, 0, setCookie, fmt.Errorf("processSession downstream not established (%s): %w", timeout, errUpstreamTimeout)
	}
	if err := post(0, ofs0); err != nil {
		return 0, nil, 0, setCookie, err
	}

	// 4) receive the downstream until the end frame. The body (ofs=1) must wait until the
	// downstream returns the ofs=0 ack ([[]]): sending it ahead of the ack makes the server return
	// only session id and rid with no generation (measured intermittent, a timing race). If the ack
	// never comes, resend on timeout to avoid a deadlock.
	var raw strings.Builder
	var ttfb int64 = -1
	closing := false
	promptSent := false
	sendPrompt := func() error {
		promptSent = true
		time.Sleep(wcPromptGap)
		return post(1, ofs1)
	}
	ackTimer := time.NewTimer(wcAckWait)
	defer ackTimer.Stop()
	for {
		select {
		case <-ackTimer.C:
			if !promptSent {
				if err := sendPrompt(); err != nil {
					return 0, nil, 0, setCookie, err
				}
			}
			continue
		case ev, ok := <-events:
			if !ok {
				select {
				case e := <-getErr:
					return 0, []byte(raw.String()), ttfbOr(ttfb, sendAt), setCookie, e
				default:
				}
				if ctx.Err() != nil {
					return 0, []byte(raw.String()), ttfbOr(ttfb, sendAt), setCookie,
						fmt.Errorf("processSession timeout (%s): %w", timeout, errUpstreamTimeout)
				}
				return 200, []byte(raw.String()), ttfbOr(ttfb, sendAt), setCookie, nil
			}
			if ev.Err != nil {
				return ev.Err.httpStatus(), []byte(ev.Err.Error()), ttfbOr(ttfb, sendAt), setCookie, nil
			}
			if ev.Ack && !promptSent {
				if err := sendPrompt(); err != nil {
					return 0, nil, 0, setCookie, err
				}
			}
			if ev.Line != "" {
				if ttfb < 0 {
					ttfb = time.Since(sendAt).Milliseconds()
				}
				raw.WriteString(ev.Line)
				raw.WriteByte('\n')
				if onLine != nil {
					if err := onLine(ev.Line); err != nil {
						return 200, []byte(raw.String()), ttfb, setCookie, err
					}
				}
			}
			if ev.Done && !closing {
				// The finish signal must wait until generation completes; sending it early cuts off the body (see the file header).
				closing = true
				go func() { _ = post(2, ofs2) }()
			}
			if ev.End {
				return 200, []byte(raw.String()), ttfbOr(ttfb, sendAt), setCookie, nil
			}
		case <-ctx.Done():
			return 0, []byte(raw.String()), ttfbOr(ttfb, sendAt), setCookie,
				fmt.Errorf("processSession timeout (%s): %w", timeout, errUpstreamTimeout)
		}
	}
}

func ttfbOr(ttfb int64, start time.Time) int64 {
	if ttfb >= 0 {
		return ttfb
	}
	return time.Since(start).Milliseconds()
}

// wcInnerWithoutPrompt copies inner and clears the body slot: the browser sends an empty body at
// ofs=0, and the body goes via ofs=1.
func wcInnerWithoutPrompt(inner []interface{}) []interface{} {
	out := append([]interface{}(nil), inner...)
	if first, ok := out[0].([]interface{}); ok && len(first) > 0 {
		f := append([]interface{}(nil), first...)
		f[0] = ""
		out[0] = f
	}
	return out
}
