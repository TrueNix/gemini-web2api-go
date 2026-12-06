package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// Verify each model name resolves to the correct hex id and header value.
func TestModelHeader(t *testing.T) {
	withPoolCookie(t) // make login-only models selectable; see TestProHiddenWithoutCookie

	cases := []struct{ name, wantHex string }{
		{"gemini-3.6-flash", hexFlash36},
		{"gemini-3.5-flash-lite", hexFlashLite},
		{"gemini-3.8-flash", hexFlash38},
	}
	for _, c := range cases {
		name, mc, err := resolveModel(c.name)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if mc.HexID != c.wantHex {
			t.Errorf("%s: hex=%s want %s", c.name, mc.HexID, c.wantHex)
		}
		h := buildGeminiHeaders("", "", mc.HexID)
		got := h["x-goog-ext-525001261-jspb"]
		want := `[1,null,null,null,"` + c.wantHex + `"]`
		if got != want {
			t.Errorf("%s: header=%s want %s", c.name, got, want)
		}
		t.Logf("%-32s -> mode=%d header=%s", name, mc.Mode, got)
	}

	// @think=N is a legacy fake parameter; strip and ignore it without erroring or changing routing
	name, mc, err := resolveModel("gemini-3.6-flash@think=2")
	if err != nil || name != "gemini-3.6-flash" || mc.HexID != hexFlash36 {
		t.Errorf("@think suffix should be ignored, got name=%s hex=%s err=%v", name, mc.HexID, err)
	}
	// Unknown models still error; no silent fallback
	if _, _, err := resolveModel("no-such-model"); err == nil {
		t.Error("unknown model should error")
	}
	// Removed legacy aliases must error explicitly, not silently fall back to 3.6 Flash
	for _, gone := range []string{"gemini-3.5-flash", "gemini-3.5-flash-thinking",
		"gemini-3.5-flash-thinking-lite", "gemini-auto", "gemini-flash-lite"} {
		if _, _, err := resolveModel(gone); err == nil {
			t.Errorf("removed alias %s should error", gone)
		}
	}
	// 守的是「不许冒出假模型」：thinking 版复用同样的 hex，所以看**去重后的 hex 数**，
	// 不是条目数。3.6/3.5-lite/3.1-pro/3.8-flash + 4 Argon（#35）+ 4 Neon（#84）= 6 个；
	// 4 Hydrogen（#74）复用原 3.8 Flash 的 hex，不增加独立 hex。
	hexes := map[string]bool{}
	for _, m := range Models {
		hexes[m.HexID] = true
	}
	if len(hexes) != 6 {
		t.Errorf("只应存在 6 个真模型 hex, got %d", len(hexes))
	}
	// 反过来：每个真 hex 都应该有一个 thinking 版
	for _, base := range []string{hexFlash36, hexFlashLite, hexPro31, hexFlash38, hexArgon4, hexNeon4} {
		found := false
		for _, m := range Models {
			if m.HexID == base && m.Thinking {
				found = true
			}
		}
		if !found {
			t.Errorf("hex %s is missing a thinking variant", base)
		}
	}
}

// A real "rejected" response from a packet capture: only an end frame, no content frame (216 bytes).
// Note the end frame carries BardErrorInfo[1096], but a normal response's end frame carries the same code,
// so the only reliable test is "whether there is a content frame".
const rejectedRaw = ")]}'\n\n122\n" +
	`[["wrb.fr",null,null,null,null,[13,null,[["type.googleapis.com/assistant.boq.bard.application.BardErrorInfo",[1096]]]]]]` +
	"\n56\n" + `[["di",192],["af.httprm",191,"8196459853603899163",2]]` +
	"\n25\n" + `[["e",4,null,null,216]]` + "\n"

// Normal response: has a content frame, [39] is the model hex id, [42] is the display name, end frame also carries 1096.
const okRaw = ")]}'\n\n900\n" +
	`[["wrb.fr",null,"[null,[\"c_x\",\"r_y\"],null,null,[[\"rc_z\",[\"banana\"],null,null,null,null,null,null,[2],\"en\"]],null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,\"fbb127bbb056c959\",null,null,\"3.6 Flash\",true]"]]` +
	"\n122\n" +
	`[["wrb.fr",null,null,null,null,[13,null,[["type.googleapis.com/assistant.boq.bard.application.BardErrorInfo",[1096]]]]]]` + "\n"

func TestEmptyFrameDetection(t *testing.T) {
	if got := extractResponseText(rejectedRaw); got != "" {
		t.Errorf("rejected response should parse to empty text, got %q", got)
	}
	if got := extractResponseText(okRaw); got != "banana" {
		t.Errorf("normal response should parse to banana, got %q", got)
	}
}

// usage must match the requests table's method (both use tiktoken), not fall back to chars/4.
func TestUsageUsesTokenizer(t *testing.T) {
	initTokenizer()
	// Pick a sample where tiktoken and chars/4 differ clearly, otherwise the assertion can't tell old from new implementation.
	prompt := "请详细解释注意力机制的计算过程，并说明多头注意力为什么有效。"
	text := "自注意力通过查询、键、值三组投影计算token之间的相关性权重。"

	if tokenizerOK && countTokens(prompt) == len(prompt)/4 {
		t.Skipf("sample has no discriminating power (tiktoken and chars/4 both %d), use a different sample", countTokens(prompt))
	}

	u := buildUsage(prompt, text, false)
	if u["prompt_tokens"] != countTokens(prompt) || u["completion_tokens"] != countTokens(text) {
		t.Errorf("chat usage did not use countTokens: %v", u)
	}
	if u["total_tokens"] != u["prompt_tokens"]+u["completion_tokens"] {
		t.Errorf("total does not equal the sum of the two: %v", u)
	}
	if tokenizerOK && u["prompt_tokens"] == len(prompt)/4 {
		t.Errorf("prompt_tokens landed on chars/4, still the old implementation: %v", u)
	}

	r := buildUsage(prompt, text, true)
	if r["input_tokens"] != countTokens(prompt) || r["output_tokens"] != countTokens(text) {
		t.Errorf("responses usage did not use countTokens: %v", r)
	}
	if _, ok := r["prompt_tokens"]; ok {
		t.Error("responses API should not have a prompt_tokens field")
	}
}

func TestToolChoice(t *testing.T) {
	for _, c := range []struct {
		in         interface{}
		mode, name string
	}{
		{nil, "auto", ""},
		{"auto", "auto", ""},
		{"none", "none", ""},
		{"required", "required", ""},
		{map[string]interface{}{"type": "function",
			"function": map[string]interface{}{"name": "get_weather"}}, "required", "get_weather"},
		{"garbage", "auto", ""},
	} {
		m, n := parseToolChoice(c.in)
		if m != c.mode || n != c.name {
			t.Errorf("%v -> (%s,%s) want (%s,%s)", c.in, m, n, c.mode, c.name)
		}
	}

	tools := []map[string]interface{}{
		{"type": "function", "function": map[string]interface{}{"name": "get_weather"}},
		{"type": "function", "function": map[string]interface{}{"name": "send_email"}},
	}
	msgs := []map[string]interface{}{{"role": "user", "content": "hi"}}

	// none: tool definitions must not enter the prompt at all
	if p := mustPrompt(t, msgs, tools, "none"); strings.Contains(p, "get_weather") {
		t.Errorf("tool_choice=none should not inject tool definitions: %s", p)
	}
	// required: must contain the forcing wording
	p := mustPrompt(t, msgs, tools, "required")
	if !strings.Contains(p, "MUST call one of the tools") {
		t.Errorf("tool_choice=required is missing the forcing instruction: %s", p)
	}
	// specific function: keep only that function and name it explicitly
	p = mustPrompt(t, msgs, tools, map[string]interface{}{"type": "function",
		"function": map[string]interface{}{"name": "get_weather"}})
	if !strings.Contains(p, `MUST call the tool "get_weather"`) {
		t.Errorf("specific function is missing the forcing instruction: %s", p)
	}
	if strings.Contains(p, "send_email") {
		t.Errorf("specifying a function should not include other tools: %s", p)
	}
	// auto: keep the original lenient wording
	if p := mustPrompt(t, msgs, tools, "auto"); !strings.Contains(p, "when needed") {
		t.Errorf("auto should keep the lenient wording: %s", p)
	}
}

// Core streaming invariant: all deltas concatenated must exactly equal the final text, with nothing lost or duplicated.
func TestDeltaTrackerAccumulates(t *testing.T) {
	// Each upstream frame is the cumulative full text, growing frame by frame
	frames := []string{
		"Transformer",
		"Transformer 的核心",
		"Transformer 的核心是自注意力",
		"Transformer 的核心是自注意力机制。",
	}
	d := &deltaTracker{}
	var got string
	for _, f := range frames {
		got += d.Push(f)
	}
	want := cleanGeminiText(frames[len(frames)-1])
	if got != want {
		t.Errorf("delta concatenation=%q want %q", got, want)
	}
	if d.emitted != want {
		t.Errorf("emitted=%q want %q", d.emitted, want)
	}

	// A duplicate frame must not be emitted again
	if extra := d.Push(frames[len(frames)-1]); extra != "" {
		t.Errorf("a duplicate frame should not produce a delta, got %q", extra)
	}
	// A shorter frame (arriving out of order) is not emitted either
	if extra := d.Push("Transformer"); extra != "" {
		t.Errorf("a shorter frame should not produce a delta, got %q", extra)
	}
	// Skip when the prefix doesn't match; emitted stays unchanged
	before := d.emitted
	if extra := d.Push("完全不同的一段文本，比原来的还要长很多很多很多很多"); extra != "" {
		t.Errorf("a non-prefix frame should not produce a delta, got %q", extra)
	}
	if d.emitted != before {
		t.Errorf("a non-prefix frame should not change emitted")
	}

	// remainingText fills in the tail that the tracker skipped
	full := want + "补充的尾巴"
	if r := remainingText(full, &StreamResult{Emitted: d.emitted}); r != "补充的尾巴" {
		t.Errorf("remainingText=%q want %q", r, "补充的尾巴")
	}
	// When not truly streaming (Emitted empty), it should return the full text
	if r := remainingText(full, &StreamResult{}); r != full {
		t.Errorf("should return the full text when Emitted is empty")
	}
	// Don't resend when the prefix doesn't match, to avoid duplication
	if r := remainingText("另一段内容", &StreamResult{Emitted: d.emitted}); r != "" {
		t.Errorf("should not resend when the prefix doesn't match, got %q", r)
	}
}

// The server silently downgrades (an anonymous 3.1 Pro request actually gets 3.5 Flash-Lite); you can't
// detect that from the request name, so extract the self-reported model name from the response frame and record it separately.
func TestExtractUpstreamModel(t *testing.T) {
	if got := extractUpstreamModel(okRaw); got != "3.6 Flash" {
		t.Errorf("normal response should extract '3.6 Flash', got %q", got)
	}
	// A model name with an "extended" suffix must be captured fully, not truncated at the space
	downgraded := `[["wrb.fr",null,"[null,[\"c_x\",\"r_y\"],null,null,[[\"rc_z\",[\"hi\"]]],null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,\"fbb127bbb056c959\",null,null,\"3.6 Flash 扩展\",true]"]]`
	if got := extractUpstreamModel(downgraded); got != "3.6 Flash 扩展" {
		t.Errorf("should extract '3.6 Flash 扩展', got %q", got)
	}
	// A rejected response has no model name; don't guess
	if got := extractUpstreamModel(rejectedRaw); got != "" {
		t.Errorf("rejected response should return empty, got %q", got)
	}
}

// Without a cookie, 3.1 Pro is always silently downgraded to Flash-Lite, so don't expose it at all:
// let the client get a clear error at selection time rather than a "success but not actually Pro" reply.
// (With a valid cookie it really works; see the availableModels comment.)
func TestProHiddenWithoutCookie(t *testing.T) {
	// The cookie pool is empty here (TestMain provides a fresh temporary DB)
	if _, ok := availableModels()["gemini-3.8-flash"]; ok {
		t.Error("3.8 Flash should not be exposed without a cookie")
	}
	// inner[80] (extended thinking) only works when logged in; the server silently ignores it for anonymous requests,
	// so thinking variants, like 3.1 Pro, must not be exposed
	for name, m := range availableModels() {
		if m.Thinking {
			t.Errorf("thinking variants should not be exposed without a cookie: %s", name)
		}
	}
	if len(availableModels()) != 2 {
		t.Errorf("only 2 models should remain without a cookie, got %d", len(availableModels()))
	}
	_, _, err := resolveModel("gemini-3.8-flash")
	if err == nil {
		t.Fatal("selecting 3.8 Flash without a cookie should error")
	}
	// The error message must explain why and what to do, not just say unknown model
	if !strings.Contains(err.Error(), "cookie") ||
		!strings.Contains(err.Error(), "downgraded") ||
		!strings.Contains(err.Error(), "admin panel") {
		t.Errorf("error message does not explain the cause and the fix: %v", err)
	}

	withPoolCookie(t)
	if _, ok := availableModels()["gemini-3.8-flash"]; !ok {
		t.Error("3.8 Flash should be exposed with a cookie")
	}
	if _, _, err := resolveModel("gemini-3.8-flash"); err != nil {
		t.Errorf("should not error with a cookie: %v", err)
	}
	for _, n := range []string{"gemini-3.6-flash-thinking", "gemini-3.5-flash-lite-thinking",
		"gemini-4-hydrogen-thinking"} {
		if _, ok := availableModels()[n]; !ok {
			t.Errorf("%s should be exposed with a cookie", n)
		}
	}
	// A genuinely nonexistent model is still unknown model and must not be masked by the cookie hint
	if _, _, err := resolveModel("no-such-model"); err == nil ||
		!strings.Contains(err.Error(), "unknown model") {
		t.Errorf("unknown model should report unknown model, got %v", err)
	}
}

// withRetiredModel 往模型表里临时塞一个已下线的模型，用完删掉。
// 现在没有真的下线模型（3.1 Pro 的位置被 4 Neon 接替了），但机制要留着给下一次。
func withRetiredModel(t *testing.T, name string) {
	t.Helper()
	Models[name] = ModelConfig{HexID: hexPro31, Mode: 3, Retired: "gone upstream; use gemini-4-hydrogen instead"}
	t.Cleanup(func() { delete(Models, name) })
}

// 上游下线的模型：有没有 cookie 都不进列表，请求直接报下线原因，
// 不能被「要 cookie」或「unknown model」的提示盖掉。
func TestRetiredModels(t *testing.T) {
	const n = "gemini-test-retired"
	withRetiredModel(t, n)
	check := func(when string) {
		if _, ok := availableModels()[n]; ok {
			t.Errorf("%s: 下线模型 %s 不该出现在列表里", when, n)
		}
		_, _, err := resolveModel(n)
		if err == nil || !strings.Contains(err.Error(), "retired") ||
			!strings.Contains(err.Error(), "gemini-4-hydrogen") {
			t.Errorf("%s: %s 应报下线并给出替代, got %v", when, n, err)
		}
	}
	check("no cookie")
	withPoolCookie(t)
	check("with cookie")
}

// 3.1 Pro 的位置现在是 4 Neon：老名字有 cookie 时照常可用，不再报下线。
func TestPro31IsNeonAlias(t *testing.T) {
	withPoolCookie(t)
	for _, n := range []string{"gemini-3.1-pro", "gemini-3.1-pro-thinking", "gemini-4-neon", "gemini-4-neon-thinking"} {
		if _, ok := availableModels()[n]; !ok {
			t.Errorf("%s 应出现在列表里", n)
		}
		_, mc, err := resolveModel(n)
		if err != nil || mc.Mode != 3 {
			t.Errorf("%s: mode=%d err=%v", n, mc.Mode, err)
		}
	}
}

// 默认模型存的是下线模型时换成 fallbackDefaultModel，其余字段不动。
func TestReplaceRetiredDefault(t *testing.T) {
	withRetiredModel(t, "gemini-test-retired")
	c := RuntimeConfig{DefaultModel: "gemini-test-retired", RetryAttempts: 7}
	replaceRetiredDefault(&c)
	if c.DefaultModel != fallbackDefaultModel || c.RetryAttempts != 7 {
		t.Errorf("got %+v", c)
	}
	c = RuntimeConfig{DefaultModel: "gemini-4-carbon"}
	replaceRetiredDefault(&c)
	if c.DefaultModel != "gemini-4-carbon" {
		t.Errorf("a non-retired default model was changed: %s", c.DefaultModel)
	}
}

// modelNeedsLogin is the single shared criterion for "which models to exclude without a cookie" and
// "#20 anon-first: whether to consume an account", pinned per model: plain-text non-thinking 3.6/3.5-lite work anonymously, the rest all require login.
func TestModelNeedsLogin(t *testing.T) {
	anon := map[string]bool{"gemini-3.6-flash": true, "gemini-3.5-flash-lite": true}
	for name, mc := range Models {
		want := !anon[name]
		if got := modelNeedsLogin(mc); got != want {
			t.Errorf("%s: modelNeedsLogin=%v want %v", name, got, want)
		}
	}
	// Must match availableModels' exclusion criterion: without a cookie, exactly the anonymous-capable set is exposed
	for name := range availableModels() {
		if modelNeedsLogin(Models[name]) {
			t.Errorf("%s is exposed by availableModels but judged to need login; the two criteria disagree", name)
		}
	}
}

// cookieAcctView's health derivation (#18 panel red flag): fail_count>0 is always red (including auto-disabled dead accounts),
// manually disabled with no failures = gray, never succeeded = pending check, otherwise = ok.
func TestCookieHealthView(t *testing.T) {
	cases := []struct {
		a    CookieAccount
		want string
	}{
		{CookieAccount{Status: "enabled", FailCount: 0, LastOkAt: 100}, "ok"},
		{CookieAccount{Status: "enabled", FailCount: 3, LastOkAt: 100}, "dead"},
		{CookieAccount{Status: "disabled", FailCount: 5, LastOkAt: 100}, "dead"},
		{CookieAccount{Status: "disabled", FailCount: 0}, "disabled"},
		{CookieAccount{Status: "enabled", FailCount: 0, LastOkAt: 0}, "unknown"},
	}
	for _, c := range cases {
		if got := cookieAcctView(c.a)["health"]; got != c.want {
			t.Errorf("status=%s fail=%d ok=%d: health=%v want %s",
				c.a.Status, c.a.FailCount, c.a.LastOkAt, got, c.want)
		}
	}
}

// pickCookieAccount's SELECT+UPDATE must be atomic: N accounts picked by N concurrent requests,
// each should get a different account. Without a lock, two requests SELECT the same "least recently used"
// account and both use it (easier to expose under -race).
func TestPickCookieConcurrentDistinct(t *testing.T) {
	const n = 8
	for i := 0; i < n; i++ {
		id, err := accountAdd("conc", fmt.Sprintf("SAPISID=d%d; SID=x", i), "")
		if err != nil {
			t.Fatalf("failed to insert account: %v", err)
		}
		t.Cleanup(func() { _ = accountDelete(id) })
	}

	got := make([]int64, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if a, ok := pickCookieAccount(); ok {
				got[idx] = a.ID
			}
		}(i)
	}
	close(start) // let all goroutines race to pick at roughly the same time
	wg.Wait()

	seen := map[int64]int{}
	for _, id := range got {
		seen[id]++
	}
	for id, c := range seen {
		if c > 1 {
			t.Errorf("account #%d was concurrently picked %d times; picking is not serialized", id, c)
		}
	}
}

// Anon-first (#20) picking criterion: always false when the switch is off (keeps old behavior); when on, only plain-text,
// non-thinking, no-tool, no-attachment requests go anonymous, everything else picks an account.
func TestAnonFirstEligible(t *testing.T) {
	set := func(on bool) { rtMu.Lock(); rtVal.AnonFirst = on; rtMu.Unlock() }
	defer set(false)

	plain := Models["gemini-3.6-flash"]
	pro := Models["gemini-3.1-pro"]
	img := Models["gemini-image"]
	think := Models["gemini-3.6-flash-thinking"]

	set(false)
	if anonFirstEligible(plain, false) {
		t.Error("should always be false when the switch is off (use an account whenever the pool has one)")
	}

	set(true)
	if !anonFirstEligible(plain, false) {
		t.Error("on + plain text with no attachment should go anonymous")
	}
	if anonFirstEligible(plain, true) {
		t.Error("attachments must pick an account (anonymous references are rejected by upstream 1100)")
	}
	if anonFirstEligible(pro, false) {
		t.Error("3.1 Pro needs login, cannot go anonymous")
	}
	if anonFirstEligible(img, false) {
		t.Error("image generation needs login, cannot go anonymous")
	}
	if anonFirstEligible(think, false) {
		t.Error("extended thinking needs login, cannot go anonymous")
	}
}

// Error classification should be by "what to do when you see it", especially separating "transient upstream rejection" from "egress blocked"
// -- the former just retries, the latter must switch IP; mixing them makes diagnosis impossible.
func TestClassifyError(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"upstream returned no content frame (raw 381 bytes)", "upstream_rejected"},
		{"upstream reply had only an unparseable tool_call block (tool_call body 21 bytes: invalid character 'x' at offset 13; raw 5000 bytes)", "bad_tool_output"},
		{"direct IP slot full: rpm limit reached (configure proxies to scale)", "rate_limited_local"},
		{"all proxy slots full: rph limit reached", "rate_limited_local"},
		{"upstream HTTP 302: <HTML><HEAD><meta ...", "blocked_sorry"},
		{"upstream HTTP 429: too many requests", "upstream_429"},
		{"upstream HTTP 500: internal", "upstream_http_error"},
		{"unknown model: gemini-9", "bad_request"},
		{"image input not supported: ...", "bad_request"},
		{"dial tcp 1.2.3.4:10000: connectex: connection refused", "network"},
		{"remote error: tls: handshake failure", "network"},
	} {
		if got := classifyError(c.in); got != c.want {
			t.Errorf("classifyError(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// mustPrompt is a test convenience wrapper: messagesToPrompt now returns an error when the prompt is too long.
func mustPrompt(t *testing.T, msgs []map[string]interface{}, tools []map[string]interface{},
	toolChoice interface{}) string {
	t.Helper()
	p, _ := messagesToPrompt(msgs, tools, toolChoice)
	return p
}

// #68: inner[31] truthy = upstream error boilerplate. The frame shape is the minimal skeleton assembled from real captures.
func TestFailureReplyInLine(t *testing.T) {
	mk := func(v31 interface{}) string {
		inner := make([]interface{}, 32)
		inner[4] = []interface{}{[]interface{}{"rc_x", []interface{}{"I seem to be encountering an error. Can I try something else for you?"}}}
		inner[31] = v31
		ib, _ := json.Marshal(inner)
		line, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", nil, string(ib)}})
		return string(line)
	}
	cases := []struct {
		v    interface{}
		want bool
	}{{true, true}, {1, true}, {nil, false}, {false, false}, {0, false}}
	for _, c := range cases {
		if got := failureReplyInLine(mk(c.v)); got != c.want {
			t.Errorf("inner[31]=%v: got %v want %v", c.v, got, c.want)
		}
	}
	// A short inner (fewer than 32 slots) must not go out of bounds
	if failureReplyInLine(`[["wrb.fr",null,"[null,null,null,null,[[\"rc_x\",[\"hello world hello world hello world hello world hello world\"]]]]"]]` + strings.Repeat(" ", 200)) {
		t.Error("short inner misdetected")
	}
}

// 匿名和登录态下同一个 mode 拿到的模型不同（2026-11-30 实测）：匿名 mode 1 固定 3.5 Flash-Lite，
// mode 6 是网页 Auto。默认模型匿名走 Auto，flash-lite 匿名走 mode 1；带登录号时照旧。
func TestAnonWireMode(t *testing.T) {
	for name, want := range map[string][2]int{
		"gemini-3.6-flash":      {6, 1},
		"gemini-3.5-flash-lite": {1, 6},
		"gemini-4-hydrogen":     {1, 1},
		"gemini-4-neon":         {3, 3},
	} {
		mc := Models[name]
		if got := [2]int{mc.wireMode(false), mc.wireMode(true)}; got != want {
			t.Errorf("%s: wire mode anon/signed-in = %v, want %v", name, got, want)
		}
	}
}

// #111：上游吐 URL 途中先把半截包成 `[http://10.9](http://10.9)`，下一帧改成完整链接再继续。
// 半截链接不能先发出去，否则之后每帧都对不上前缀、后面的正文全丢。
func TestDeltaTrackerAutoLinkRewriteNoTruncation(t *testing.T) {
	frames := []string{
		"## 发现\n实测从 Carol 执行 `GET ",
		"## 发现\n实测从 Carol 执行 `GET [http://10.9](http://10.9)",
		"## 发现\n实测从 Carol 执行 `GET [http://10.95.43.43:8083/admin](http://10.95.43.43:8083/admin)` 可拿到明文 key。\n\n### 2. 第二条发现",
		"## 发现\n实测从 Carol 执行 `GET [http://10.95.43.43:8083/admin](http://10.95.43.43:8083/admin)` 可拿到明文 key。\n\n### 2. 第二条发现\n完整正文结尾。",
	}
	for _, chunk := range [][]string{frames, {frames[0], frames[1], frames[3]}} {
		d := &deltaTracker{}
		var got string
		for _, f := range chunk {
			got += d.Push(f)
		}
		finalText := cleanGeminiText(frames[len(frames)-1])
		got += remainingOf(finalText, d.emitted)
		if got != finalText {
			t.Fatalf("流式拼接不一致:\ngot:  %q\nwant: %q", got, finalText)
		}
		if d.diverged {
			t.Fatal("不该出现前缀失配")
		}
	}

	// 裸 URL 写到一半同样扣住；回复真以 URL 结尾时由 remainingOf 补回
	for _, s := range []string{"访问地址：https://example.com/path", "见 [https://a.b/c](https://a.b/c)"} {
		d := &deltaTracker{}
		out := d.Push(s)
		if out == s {
			t.Errorf("%q: 帧尾 URL 应先扣住", s)
		}
		if out += remainingOf(s, d.emitted); out != s {
			t.Errorf("末尾 URL 补发后 = %q，期望 %q", out, s)
		}
	}

	// URL 后面已经有别的字符：照常发出
	d := &deltaTracker{}
	if s := "打开 https://example.com 看看"; d.Push(s) != s {
		t.Errorf("稳定的 URL 不该被扣住: emitted=%q", d.emitted)
	}

	// 真的改写了已发内容：不猜续发点，返回空并标记
	d = &deltaTracker{}
	d.Push("第一段正文。")
	if got := d.Push("第一版改写过的正文，后面还有。"); got != "" || !d.diverged {
		t.Errorf("前缀失配应返回空并记录: got=%q diverged=%v", got, d.diverged)
	}
}

func TestStripCiteMarkers(t *testing.T) {
	in := "[cite_start]The left one is a red circle[cite: 1].\n| **Vision**[cite: 1] | `x`[cite: 2, 3] |[cite_end]\n```go\ns := \"[cite: 9]\"\n```"
	want := "The left one is a red circle.\n| **Vision** | `x` |\n```go\ns := \"[cite: 9]\"\n```"
	if got := cleanGeminiText(in); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestDeltaTrackerHoldsPartialCite(t *testing.T) {
	d := &deltaTracker{}
	var out string
	for _, f := range []string{"A red circle", "A red circle[", "A red circle[cite", "A red circle[cite: 1", "A red circle[cite: 1].", "A red circle[cite: 1]. Done"} {
		out += d.Push(f)
	}
	if out != "A red circle. Done" || d.diverged {
		t.Fatalf("got %q diverged=%v", out, d.diverged)
	}
}
