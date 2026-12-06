package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

// convState is the state of one native Gemini conversation. The whole conversation is bound to the
// same cookie / egress and doesn't switch mid-way — switching makes Gemini treat it as another
// conversation and the continuation cid goes stale.
type convState struct {
	cid, rid, rcid, tok26 string
	turn                  int    // in-conversation turn index, filled into inner[17], +1 each turn
	cookie                string // conversation-bound cookie: a logged-in account's cookie, or the session from anonymous /app
	sapisid               string // used to compute SAPISIDHASH when logged in; empty when anonymous
	isLogin               bool
	accountID             int64
	authuser              int // the logged-in account's index (/u/N); unchanged for the whole conversation, 0 when anonymous
	proxyID               int64
	proxyURL              string
	updated               time.Time
}

const (
	// convTTL is aligned with the ~2-hour lifetime of an exported cookie; an expired conversation state has no reuse value.
	convTTL = 90 * time.Minute
	convMax = 4000
)

var (
	convMu    sync.Mutex
	convStore = map[string]*convState{}
)

// convTake atomically consumes the longest matching proper prefix. A state is
// never left under an old fingerprint after Google advances it: concurrent
// duplicates and forks start fresh instead of mutating the same upstream turn.
func convTake(keys []string) (*convState, int) {
	convMu.Lock()
	defer convMu.Unlock()
	for i := len(keys) - 2; i >= 0; i-- {
		st, ok := convStore[keys[i]]
		if !ok {
			continue
		}
		delete(convStore, keys[i])
		if time.Since(st.updated) > convTTL {
			continue
		}
		copy := *st
		return &copy, i + 1
	}
	return nil, 0
}

// convPut stores a conversation, evicting a batch of the oldest when over capacity.
func convPut(key string, st *convState) {
	if key == "" {
		return
	}
	convMu.Lock()
	defer convMu.Unlock()
	snapshot := *st
	snapshot.updated = time.Now()
	convStore[key] = &snapshot
	if len(convStore) > convMax {
		// Simple eviction: delete the expired; if still over, delete a small batch of the oldest.
		var oldestK string
		var oldestT time.Time
		first := true
		for k, v := range convStore {
			if time.Since(v.updated) > convTTL {
				delete(convStore, k)
				continue
			}
			if first || v.updated.Before(oldestT) {
				oldestK, oldestT, first = k, v.updated, false
			}
		}
		if len(convStore) > convMax && oldestK != "" {
			delete(convStore, oldestK)
		}
	}
}

// canonicalMessages retains the semantic message structure, including tools.
// JSON escaping makes embedded control characters unambiguous.
func canonicalMessages(messages []map[string]interface{}) string {
	b, _ := json.Marshal(normalizeConversationMessages(messages))
	return string(b)
}

func hashStr(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

var rcidRe = regexp.MustCompile(`"(rc_[A-Za-z0-9_-]{6,})"`)

// candidateID takes the reply candidate id from the frame: inner[4][0][0] (rc_xxx).
func candidateID(f []interface{}) string {
	if len(f) <= 4 {
		return ""
	}
	cands, ok := f[4].([]interface{})
	if !ok || len(cands) == 0 {
		return ""
	}
	first, ok := cands[0].([]interface{})
	if !ok || len(first) == 0 {
		return ""
	}
	if s, ok := first[0].(string); ok && strings.HasPrefix(s, "rc_") {
		return s
	}
	return ""
}

// parseConvIDs takes the four things continuation needs from the StreamGenerate response:
// cid=[1][0], rid=[1][1], tok26=frame[26], rcid=the rc_xxx at frame[4][0][0] (the logged-in
// continuation needs it in the 3rd position; empty when anonymous).
// rcid must be taken from the decoded inner JSON: in the raw outer string the quotes are escaped
// (\"rc_xxx\"), so the regex "(rc_...)" doesn't match; the regex is kept only as a fallback.
func parseConvIDs(raw string) (cid, rid, rcid, tok26 string) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 || row[0] != "wrb.fr" {
				continue
			}
			payload, ok := row[2].(string)
			if !ok {
				continue
			}
			var f []interface{}
			if json.Unmarshal([]byte(payload), &f) != nil {
				continue
			}
			if len(f) > 1 {
				if meta, ok := f[1].([]interface{}); ok && len(meta) >= 2 {
					if s, ok := meta[0].(string); ok && s != "" {
						cid = s
					}
					if s, ok := meta[1].(string); ok && s != "" {
						rid = s
					}
				}
			}
			if len(f) > 26 {
				if s, ok := f[26].(string); ok && s != "" {
					tok26 = s
				}
			}
			if s := candidateID(f); s != "" {
				rcid = s
			}
		}
	}
	if rcid == "" {
		if m := rcidRe.FindStringSubmatch(raw); m != nil {
			rcid = m[1]
		}
	}
	return
}

// getAnonSession does an anonymous GET /app to obtain a session cookie (NID/COMPASS etc.), serving
// as the conversation carrier for anonymous multi-turn. Continuation requests must carry it every
// turn, or the server treats it as a new conversation (measured: 0/4 without it, 4/4 with it). Must
// go through the same egress as the real request.
func getAnonSession(proxyURL string) (string, error) {
	req := func() (*http.Response, io.ReadCloser, []string, error) {
		if proxyURL != "" {
			r, err := http.NewRequest("GET", "https://gemini.google.com/app", nil)
			if err != nil {
				return nil, nil, nil, err
			}
			applyChromeHeaders(r)
			for k, v := range appPageHeaders() {
				r.Header.Set(k, v)
			}
			resp, err := getStdlibClient(proxyURL).Do(r)
			if err != nil {
				return nil, nil, nil, err
			}
			return resp, resp.Body, resp.Header.Values("Set-Cookie"), nil
		}
		r, err := fhttp.NewRequest("GET", "https://gemini.google.com/app", nil)
		if err != nil {
			return nil, nil, nil, err
		}
		applyBrowserFHeaders(r)
		for k, v := range appPageHeaders() {
			r.Header.Set(k, v)
		}
		resp, err := getTLSClient().Do(r)
		if err != nil {
			return nil, nil, nil, err
		}
		return nil, resp.Body, resp.Header.Values("Set-Cookie"), nil
	}
	_, body, setCookies, err := req()
	if err != nil {
		return "", err
	}
	if body != nil {
		io.Copy(io.Discard, body)
		body.Close()
	}
	var pairs []string
	seen := map[string]bool{}
	for _, sc := range setCookies {
		nv := strings.SplitN(sc, ";", 2)[0]
		name := strings.TrimSpace(strings.SplitN(nv, "=", 2)[0])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		pairs = append(pairs, strings.TrimSpace(nv))
	}
	if len(pairs) == 0 {
		return "", fmt.Errorf("anonymous /app returned no Set-Cookie")
	}
	return strings.Join(pairs, "; "), nil
}

// convAccountUnusableError means the conversation-bound logged-in account couldn't get an XSRF
// token: the cookie expired or was blocked. A new conversation moves on to the next account; a
// continuation is bound to this account and can only report the error.
type convAccountUnusableError struct {
	AccountID int64
	Err       error
}

func (e *convAccountUnusableError) Error() string { return "failed to get XSRF: " + e.Err.Error() }
func (e *convAccountUnusableError) Unwrap() error { return e.Err }

// convXSRF gets the XSRF token for a logged-in conversation, handling failure the same way as the
// single-turn path (the account-picking part of gemini.go): force one rotation and retry; if that
// recovers, swap the new cookie into the conversation; if not and the cookie is to blame
// (xsrfErrBlamesCookie), record one failure. Previously a failure here just returned, with no
// count and no account switch, so with multi_turn on a dead account's fail_count stayed 0 and it
// kept showing healthy, failing every new conversation that landed on it.
func convXSRF(conv *convState, proxyURL string) (string, error) {
	tok, err := getXSRF(conv.cookie, conv.authuser, proxyURL)
	if err == nil {
		return tok, nil
	}
	if acct := accountByID(conv.accountID); acct != nil {
		if _, _, rerr := rotateAccount(*acct); rerr == nil {
			if fresh := accountByID(conv.accountID); fresh != nil {
				if tok2, err2 := getXSRF(fresh.Cookie, fresh.AuthUser, proxyURL); err2 == nil {
					logf("[cookie] account #%d usable again after rotation", fresh.ID)
					conv.cookie = fresh.Cookie
					conv.sapisid = extractSAPISID(fresh.Cookie)
					return tok2, nil
				}
			}
		}
	}
	if xsrfErrBlamesCookie(err) {
		markCookieByStatus(conv.accountID, 401, err.Error())
	}
	logf("[conv] account #%d unusable: %v", conv.accountID, err)
	return "", &convAccountUnusableError{AccountID: conv.accountID, Err: err}
}

// streamGenerateConv sends one turn of a conversation. turn==0 is the first turn (creates the
// conversation), >0 is continuation (sends only the new message). The whole conversation is bound
// to conv.cookie / conv.proxyID and switches neither account nor egress mid-way. On success it
// backfills conv's cid/rid/rcid/tok26 and turn+1 for the next continuation.
func streamGenerateConv(prompt string, mc ModelConfig, conv *convState,
	onDelta, onReasoning func(string)) (*StreamResult, error) {
	p, slotOK, slotErr := acquireSlot(conv.proxyID)
	if !slotOK {
		return &StreamResult{}, slotErr
	}
	defer releaseSlot(p.ID)
	proxyURL := p.URL
	pickedOK := p.ID > 0

	// The first turn fixes the egress; continuation reuses the conversation's original egress
	// (acquireSlot already prefers it, but if the original egress can't be obtained it has to
	// switch, which likely fails the continuation, backstopped by the caller falling back to a full
	// resend).
	if conv.turn == 0 {
		conv.proxyID = p.ID
		conv.proxyURL = proxyURL
		// Anonymous first turn: with no login cookie, obtain a session cookie on the spot as the conversation carrier.
		if conv.cookie == "" && !conv.isLogin {
			c, err := getAnonSession(proxyURL)
			if err != nil {
				return &StreamResult{ProxyID: p.ID, ProxyName: p.Name}, fmt.Errorf("failed to create anonymous session: %w", err)
			}
			conv.cookie = c
		}
	}

	// When logged in, every turn must carry at (XSRF); anonymous doesn't.
	xsrf := ""
	if conv.isLogin && conv.cookie != "" {
		tok, err := convXSRF(conv, proxyURL)
		if err != nil {
			return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID}, err
		}
		xsrf = tok
	}

	inner := make([]interface{}, innerSlots)
	inner[0] = []interface{}{prompt, 0, nil, nil, nil, nil, 0}
	inner[1] = []interface{}{"en"}
	if conv.turn == 0 {
		inner[2] = []interface{}{"", "", "", nil, nil, nil, nil, nil, nil, ""}
	} else {
		// Continuation: [cid, rid, rcid(logged-in)/""(anonymous), null×6, tok26]
		inner[2] = []interface{}{conv.cid, conv.rid, conv.rcid,
			nil, nil, nil, nil, nil, nil, conv.tok26}
	}
	inner[6] = []interface{}{0}
	inner[7] = 1
	inner[10] = 1
	inner[11] = 0
	inner[17] = []interface{}{[]interface{}{conv.turn}}
	inner[18] = 0
	inner[27] = 1
	inner[30] = []interface{}{4}
	inner[41] = []interface{}{1}
	inner[53] = 0
	reqUUID := uuid.NewString()
	inner[59] = reqUUID
	inner[61] = []interface{}{}
	inner[68] = 1
	mode := mc.wireMode(conv.isLogin) // 匿名续接也带 /app 拿的 session cookie，不能拿 cookie 非空判登录
	inner[79] = mode
	tw := mc.thinkWire()
	inner[80] = tw
	inner[91] = 0
	inner[96] = 0
	if tw != thinkingNormal {
		inner[96] = 1
	}
	applyNoHangSlots(inner, mc.Mode, conv.isLogin,
		conv.isLogin && paidAccount(conv.cookie, conv.sapisid, xsrf, proxyURL, conv.authuser), tw)

	innerJSON, _ := json.Marshal(inner)
	outerJSON, _ := json.Marshal([]interface{}{nil, string(innerJSON)})

	buildBody := func(at string) string {
		form := url.Values{}
		form.Set("f.req", string(outerJSON))
		if at != "" {
			form.Set("at", at)
		}
		return form.Encode()
	}
	body := buildBody(xsrf)

	geminiHeaders := buildGeminiHeaders(conv.cookie, conv.sapisid, mc.HexID)
	setAuthUserHeaders(geminiHeaders, conv.authuser)
	geminiHeaders["x-goog-ext-525001261-jspb"] = buildModelHeader(mc.HexID, mode, mc.thinkWire(), uuid.NewString())
	geminiHeaders["x-goog-ext-525005358-jspb"] = fmt.Sprintf(`["%s",1]`, reqUUID)
	if mc.SourceIP != "" {
		geminiHeaders[debugSourceIPHeader] = mc.SourceIP
	}

	reqid := time.Now().UnixNano() % 1000000
	endpoint := fmt.Sprintf(
		"%s/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate?bl=%s&hl=en&_reqid=%d&rt=c",
		geminiBase(conv.authuser), currentBL(proxyURL), reqid)

	tracker := &deltaTracker{}
	rtracker := &deltaTracker{}
	strictCheck := strictLineCheck(mc, func() int64 { return conv.accountID })
	var lineCB func(string) error
	if onDelta != nil || onReasoning != nil || strictCheck != nil {
		lineCB = func(line string) error {
			if strictCheck != nil {
				if err := strictCheck(line); err != nil {
					return err
				}
			}
			// Intercept the failure message before it's streamed to the client, abort the read and retry (see the same spot in gemini.go).
			if failureReplyInLine(line) {
				return errUpstreamFailureReply
			}
			if onReasoning != nil {
				if r := reasoningInLine(line); r != "" {
					if d := rtracker.Push(r); d != "" {
						onReasoning(d)
					}
				}
			}
			if onDelta == nil {
				return nil
			}
			for _, t := range renderedTextsInLine(line, false) {
				if d := tracker.Push(t); d != "" {
					onDelta(d)
				}
			}
			return nil
		}
	}

	t0 := time.Now()
	var lastErr error
	for attempt := 0; attempt < rtCfg().RetryAttempts; attempt++ {
		statusCode, raw, ttfb, setCookie, err := doGeminiRequest(endpoint, body, geminiHeaders, proxyURL, lineCB)
		if len(setCookie) > 0 && conv.cookie != "" {
			if merged := mergeSetCookie(conv.cookie, setCookie); merged != conv.cookie {
				conv.cookie = merged
			}
		}
		// Downgrade: a retry on the same account still downgrades, so hand it straight to the upper layer (see the same spot in gemini.go).
		var mde *ModelDowngradedError
		if errors.As(err, &mde) {
			return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID,
				UpstreamModel: mde.Reported, TotalMs: time.Since(t0).Milliseconds(),
				Emitted: tracker.emitted, EmittedReasoning: rtracker.emitted}, err
		}
		if err != nil || statusCode != 200 || !hasContentFrame(string(raw)) {
			if err == nil && statusCode == 200 {
				lastErr = fmt.Errorf("continuation returned no content frame (session may be stale, raw %d bytes)", len(raw))
			} else if err != nil {
				lastErr = err
			} else {
				lastErr = fmt.Errorf("upstream HTTP %d: %s", statusCode, truncate(string(raw), 160))
			}
			// The failure message is unrelated to the egress, so don't record it against proxy health
			if pickedOK && !errors.Is(err, errUpstreamFailureReply) {
				recordProxyResult(p.ID, false, lastErr.Error())
			}
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			if !retryAfterTimeout(err) {
				logf("upstream timeout, retry_on_timeout off, not retrying: %v", err)
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				if errors.Is(err, errUpstreamFailureReply) {
					logf("retry %d/%d: %v", attempt+1, rtCfg().RetryAttempts, err)
				}
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		// Non-streaming has no lineCB, so detect the failure message here. The continuation state
		// isn't backfilled yet, so a resend still follows on from the previous turn.
		if hasFailureReply(string(raw)) {
			lastErr = errUpstreamFailureReply
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				logf("retry %d/%d: %v", attempt+1, rtCfg().RetryAttempts, lastErr)
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		// Success: backfill the continuation state.
		cid, rid, rcid, tok26 := parseConvIDs(string(raw))
		if cid != "" {
			conv.cid = cid
		}
		if rid != "" {
			conv.rid = rid
		}
		if rcid != "" {
			conv.rcid = rcid
		}
		conv.tok26 = tok26 // updated every turn (may be empty)
		conv.turn++
		if pickedOK {
			recordProxyResult(p.ID, true, "")
		}
		result := &StreamResult{
			Emitted:          tracker.emitted,
			EmittedReasoning: rtracker.emitted,
			Raw:              string(raw),
			Reasoning:        extractReasoning(string(raw)),
			UpstreamModel:    extractUpstreamModel(string(raw)),
			ProxyID:          p.ID,
			ProxyName:        p.Name,
			AccountID:        conv.accountID,
			TTFBMs:           ttfb,
			TotalMs:          time.Since(t0).Milliseconds(),
		}
		fetchUnrequestedMedia(mc, result, conv.cookie, conv.sapisid, xsrf, proxyURL, conv.authuser)
		return result, nil
	}
	return &StreamResult{ProxyID: p.ID, ProxyName: p.Name, AccountID: conv.accountID}, lastErr
}

// callGeminiConv is the entry point when multi-turn is enabled: it recognizes continuation by the
// history prefix.
//   - Known history-prefix hit -> send all newly added messages (user or tool results), keeping
//     the history server-side.
//   - No hit -> create a new conversation, first turn sends the full concatenated history
//     (including the tools instruction, handing the current context to the server).
//
// Supports tools (continuation also parses the ```tool_call``` fence); images go through the
// original single-turn path (callGemini).
func callGeminiConv(messages []map[string]interface{}, mc ModelConfig,
	tools []map[string]interface{}, toolChoice interface{},
	onDelta, onReasoning func(string), options ...conversationOptions) (string, []ToolCall, *StreamResult, error) {
	messages = normalizeConversationMessages(messages)
	var opt conversationOptions
	if len(options) > 0 {
		opt = options[0]
	}
	scope := convScopeKey(mc, tools, toolChoice, opt.requestScope)
	conv, prefixLen := convTake(convPrefixKeys(messages, scope, opt.normalizeToolIDs))
	fresh := conv == nil

	var prompt string
	if fresh {
		// The first turn carries the tools instruction: the model needs it to know how to emit the
		// tool_call fence; continuation turns don't resend it (the instruction is already in the
		// server-side first-turn history).
		prompt, _ = messagesToPrompt(messages, tools, toolChoice)
		logf("[conv] new session, first turn sends %d bytes (tools=%d)", len(prompt), len(tools))
	} else {
		prompt = buildPrompt(messages[prefixLen:], nil, nil)
		logf("[conv] continuation hit turn=%d, sending only %d bytes (%d new messages, history kept server-side)", conv.turn, len(prompt), len(messages)-prefixLen)
	}

	// strict_model account switching is only done for a new conversation: a continuation
	// conversation is locked to its original account, so on a downgrade we only record cooldown and
	// error out to invalidate this conversation; the client's retry resends in full as a new
	// conversation and naturally picks another account.
	exclude := map[int64]bool{}
	var res *StreamResult
	var err error
	for try := 0; try < maxCookieTries; try++ {
		if fresh {
			conv = &convState{}
			// With a cookie pool, use a logged-in account (fuller capabilities), otherwise anonymous
			// (first turn obtains a session cookie on the spot).
			// #20 anon-first: when the model doesn't need login state, don't tie up an account
			// (multi-turn is already gated to no-image no-tools, and attachments are always absent,
			// so the second argument is false). Must short-circuit before the call: picking an
			// account updates last_used_at, and picking without using wastes a turn.
			if !anonFirstEligible(mc, false) {
				a, _, perr := pickAccountForModel(mc, exclude)
				if perr != nil {
					// 换号时已经没号可挑：上一个号是取不到 XSRF，就报它，别说成降级
					var unusable *convAccountUnusableError
					if try > 0 && errors.As(err, &unusable) {
						break
					}
					var last *ModelDowngradedError
					if try > 0 && errors.As(err, &last) {
						// No account left to pick when switching: report the previous account's real downgrade, filling in the thaw time
						last.RetryAfter = perr.(*ModelDowngradedError).RetryAfter
						break
					}
					return "", nil, &StreamResult{}, perr
				}
				if a != nil {
					conv.cookie = a.Cookie
					conv.sapisid = extractSAPISID(a.Cookie)
					conv.isLogin = true
					conv.accountID = a.ID
					conv.authuser = a.AuthUser
					conv.proxyID = a.ProxyID
				}
			}
		}
		res, err = runConversationTurn(prompt, mc, conv, onDelta, onReasoning)
		// 新会话的号取不到 XSRF（convXSRF 里已记过失败）：排除它，换下一个号。
		var unusable *convAccountUnusableError
		if fresh && errors.As(err, &unusable) && unusable.AccountID > 0 {
			exclude[unusable.AccountID] = true
			continue
		}
		if !retryOnAnotherAccount(res, err, mc, exclude) || !fresh {
			break
		}
	}
	if err != nil {
		// The old head was consumed before generation; an ambiguous failure must
		// not restore it because the upstream may already have advanced.
		return "", nil, res, err
	}
	text := extractResponseText(res.Raw)
	var toolCalls []ToolCall
	var dropped string
	if len(tools) > 0 {
		text, toolCalls, dropped = parseToolCallsDiag(text)
	}
	// 文本模型被上游切去生图 / 音乐（#105）：产物附在正文后面，续接历史也按这份正文记。
	if len(res.Artifacts) > 0 {
		text = appendArtifactMarkdown(text, res.Artifacts)
	}
	if text == "" && len(toolCalls) == 0 && dropped != "" {
		return "", nil, res, fmt.Errorf("upstream reply had only an unparseable tool_call block (%s; raw %d bytes)", dropped, len(res.Raw))
	}
	if text == "" && len(toolCalls) == 0 {
		return "", nil, res, fmt.Errorf("upstream returned no content frame (raw %d bytes)", len(res.Raw))
	}
	// Save the exact logical assistant turn, including tool calls. Only the new
	// head is published; tool-only replies must remain distinguishable.
	keys := convPrefixKeys(conversationMessagesWithReply(messages, text, toolCalls), scope, opt.normalizeToolIDs)
	if len(keys) > 0 {
		convPut(keys[len(keys)-1], conv)
	}
	return text, toolCalls, res, nil
}

// runConversationTurn is the upstream seam used by continuation regression tests.
var runConversationTurn = streamGenerateConv
