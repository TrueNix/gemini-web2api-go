package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

// Gemini server-side model ids, from the authoritative list returned by batchexecute?rpcids=otAQ7b.
const (
	hexFlash36   = "fbb127bbb056c959" // 3.6 Flash
	hexFlashLite = "cf41b0e0dd7d53e5" // 3.5 Flash-Lite
	hexPro31     = "9d8ca3786ebdfbea" // 3.1 Pro
	// 3.7 Flash: rolled out per-account (gradual). The hex is the **primary hex** (first element)
	// of the 3.7 entry in otAQ7b: it appears in the lists of two independent rolled-out accounts,
	// and a user with 3.7 confirmed sending it reports "3.7 Flash" (issue #4 / PR #11). Do NOT use
	// 797f3d0293f288ad from the compat list -- that is the "current Flash" generic pointer; old
	// batch numbers sending it get 3.6, which masquerades as 3.7. Old batch numbers sending this
	// primary hex cleanly downgrade to 3.5 Flash-Lite (like 3.1 Pro), so it is gated behind a cookie.
	hexFlash38 = "56fdd199312815e2" // 3.8 Flash (was recorded as 3.7; Google upgraded this hex in place to 3.8, and the HAR response-frame display name is now "3.8 Flash")
	// 4 Hydrogen: the 3.8 Flash slot was upgraded in place, still using the same hex + Mode=1.
	// 2026-11-17 test: free accounts (tier 1) sending mode 1 also report "4 Hydrogen", not just
	// paid accounts; anonymous sending mode 1 reports 3.5 Flash-Lite.
	// Source: upstream issue #74 and the public otAQ7b list sample (2026-11-13):
	// https://github.com/azrinaldi/gemini-stealth-bridge/blob/ace32031a4ba9576d9f1d913c996e03d9bb6d087/internal/gemini/registry_names_test.go
	// Anonymous cannot get it reliably: mode 1 returns Flash-Lite, mode 6 is Auto and picks per question (tested 2026-11-30), so it still needs login.
	hexHydrogen4 = hexFlash38
	// 4 Argon (#35): primary hex 95a4c0abcba24364 in the otAQ7b list, short name Argon, codename
	// Argon4p0, display name "4 Argon". Paid/Ultra accounts only. Tested: **what actually selects it
	// is MODE=8 (header index 14 / inner[79]), not the hex**: on a borrowed Ultra account, hex=Argon
	// with mode=1 reports "3.8 Flash" (the mode 1 model), while hex=3.8Flash with mode=8 instead
	// reports "4 Argon" -- mode decides, hex is ignored. So the Argon entry's Mode must be 8. We still
	// set the hex to the Argon primary hex as the browser does (most faithful, and does not break if
	// they go back to keying on hex in the future).
	hexArgon4 = "95a4c0abcba24364"
	// 4 Neon（#84）：otAQ7b 里主 hex e6fa609c3fa255c0、短名 Neon、代号 Neon4p0、「Deeper analysis」，Mode=3。
	// 它接替的是 3.1 Pro 的位置：同一个 mode，compat hex 列表里就有 hexPro31。2026-11-19 Ultra 号实测
	// mode 3 回报 "4 Neon"、思考档回报 "4 Neon High" 带思考链；免费号 11-17 请求 mode 3 挂到超时。
	hexNeon4 = "e6fa609c3fa255c0"
)

// innerSlots is the length of the inner array in the payload. The browser sends 97-98 slots;
// we originally opened only 80, so inner[80] (extended thinking) had no slot at all and could
// not be filled even if we wanted to.
//
// Lengthening it is safe in itself: we once raised it from 80 to 102 to test whether inner[79]
// would come back to life, and it does not -- model selection is entirely decided by the
// x-goog-ext-525001261-jspb header, length has no effect.
const innerSlots = 99

// inner[80] / model header index 15 values: 1=normal, 2=extended thinking.
//
// **Only effective when signed in**: an anonymous request carrying it has it silently ignored
// server-side; the reply is still the normal model with a 0-character thinking chain (re-tested
// against signed-in captured parameters, 3 groups, 8/8 failed). So models carrying this, like
// 3.1 Pro, are not exposed without a cookie.
const (
	thinkingNormal   = 1
	thinkingExtended = 2
	// thinkingMedium is the wire value for 4 Argon's "Medium" thinking tier in the web UI
	// (low=1 / high=2 / medium=4). Basis: in the 2026-10-19 processSession capture, selecting
	// the Medium tier sends 4 in the think slot (new-protocol field #81 = old inner[80]);
	// consistent with #37's self-report. Medium-tier thinking happens server-side internally and
	// the response does not emit a thinking chain, so it is not mapped to reasoning_content.
	thinkingMedium = 4
)

// ModelConfig holds the server-side model id plus the legacy MODE_CATEGORY value.
type ModelConfig struct {
	// HexID goes in the x-goog-ext-525001261-jspb header, the only model switch the server honors.
	// Tested: without this header, inner[79] at 1..6 all land on 3.5 Flash-Lite; with the header
	// set to 3.6 and inner[79] set to 6 you get 3.6 -- the header overrides inner[79].
	HexID string
	Mode  int
	Desc  string
	// Thinking, when true, sets inner[80]=2, i.e. "extended thinking" in the web UI. Orthogonal to
	// HexID -- all three models can enable it, it is not specific to one model.
	Thinking bool
	// ThinkWire >0 is used directly as the thinking-tier wire value (header index 15 / inner[80]),
	// overriding the 1/2 derived from Thinking. Used for 4 Argon's "Medium" tier (=thinkingMedium=4).
	// Neither set = normal (1).
	ThinkWire int
	// Tool, when non-zero, sets inner[49], making the server switch backend models to generate media
	// artifacts (14=image generation Nano Banana / 21=music Lyria). The artifacts are not in the
	// StreamGenerate response; you have to go through hNvQHb for the download link and fetch the raw
	// bytes back with the cookie subset the download host honors, see media.go. Tied to being signed
	// in: an anonymous request for this is silently downgraded to an "Are you signed in?" text reply.
	Tool int
	// Upstream is the display name the server self-reports when this model is actually used (without
	// the thinking-tier suffix: "3.1 Pro High" is recorded as "3.1 Pro"). strict_model uses it to
	// detect silent downgrades; empty = no check (media tools report backend names like
	// "Nano Banana 2"). Only the display name works: the hex next to it now returns the Flash-Lite
	// one regardless of which model was actually used.
	Upstream string
	// Retired non-empty = upstream no longer offers this model, the value is the reason shown to the
	// client. Such models do not enter the model list; requests 400 with this message right away and
	// are not sent upstream (sending them either hangs until timeout or gets silently swapped for
	// another model). The name stays in the table rather than being deleted so old configs get
	// "retired, use X" instead of "unknown model".
	Retired string
	// UpstreamAliases is only for confirmed upstream renames: old client names still accept both the
	// original display name and the new one. An explicit request for the new model does not accept
	// the old display name, to avoid treating a not-yet-upgraded account as the new model.
	UpstreamAliases []string
	// SourceIP is filled per API call with the originating client address. It is
	// an internal display/debug value (HTTP Dump) and is never sent upstream.
	SourceIP string
	// TraceID is the inbound request's trace id (see trace.go); internal, never sent upstream.
	TraceID string
	// AnonMode >0 时，匿名请求（没带 cookie）发这个 mode 而不是 Mode。匿名和登录态下同一个 mode
	// 拿到的模型不一样（2026-11-30 实测）：匿名 mode 1 = 3.5 Flash-Lite；匿名 mode 6 = 网页的 Auto，
	// 按问题自己挑（"hi there" 6/6 回 4 Hydrogen，"Remember the code word … Reply only OK" 6/6 回 3.5 Flash-Lite）。
	// 免费登录号 mode 1 和 mode 6 都回过 4 Hydrogen（只用简单问题测过）。
	AnonMode int
	// VideoAspect is the inner[55] aspect code for video: 16 = 16:9 (default), 17 = 9:16.
	VideoAspect int
	// PinAccountID forces the request onto one cookie-pool account (no fallback to
	// others). Required to continue a conversation, which lives in that account.
	PinAccountID int64
	// Cont, when set, sends this request as the next turn of an existing Gemini
	// conversation (used for video extension: "reply to the video").
	Cont *ConvRef
}

// wireMode 返回实际发出去的 mode（inner[79] / 模型 header 下标 14）：匿名且配了 AnonMode 时用它。
func (mc ModelConfig) wireMode(signedIn bool) int {
	if !signedIn && mc.AnonMode > 0 {
		return mc.AnonMode
	}
	return mc.Mode
}

// ConvRef identifies the turn to continue: conversation id, the previous turn's
// response id and response-candidate id, and that turn's index (first turn = 0).
type ConvRef struct {
	CID, RID, RCID string
	Turn           int
}

// thinkWire returns the thinking-tier wire value (for header index 15 / inner[80]): an explicit
// ThinkWire takes priority, otherwise Thinking→extended(2), default normal(1). For existing models
// the values match the old normal/extended exactly.
func (mc ModelConfig) thinkWire() int {
	if mc.ThinkWire > 0 {
		return mc.ThinkWire
	}
	if mc.Thinking {
		return thinkingExtended
	}
	return thinkingNormal
}

// Only expose models that actually exist in the server-side list (batchexecute?rpcids=otAQ7b).
// The old gemini-3.5-flash / -thinking / -thinking-lite / gemini-auto / gemini-flash-lite aliases
// have been removed: they have no corresponding entry server-side, and keeping them only makes it
// look like there are five different models to choose from.
var Models = map[string]ModelConfig{
	// 匿名时：mode 1 固定回 3.5 Flash-Lite，mode 6 是 Auto（按问题在 4 Hydrogen 和 3.5 Flash-Lite 之间挑）。
	// 默认模型匿名走 Auto，至少有机会拿到 Hydrogen；flash-lite 匿名走 mode 1，名实相符。
	"gemini-3.6-flash":      {HexID: hexFlash36, Mode: 1, AnonMode: 6, Upstream: "3.6 Flash", UpstreamAliases: []string{"4 Hydrogen"}, Desc: "Default Flash route: 4 Hydrogen when signed in; anonymously the web app's Auto (4 Hydrogen or 3.5 Flash-Lite, picked per question)"},
	"gemini-3.5-flash-lite": {HexID: hexFlashLite, Mode: 6, AnonMode: 1, Upstream: "3.5 Flash-Lite", Desc: "Fastest, lightweight (anonymous; signed-in free accounts get 4 Hydrogen instead)"},
	// 3.1 Pro 的位置（mode 3）现在是 4 Neon（2026-11-19 Ultra 号实测回报 "4 Neon"）。名字留着兼容老配置，
	// 跟 gemini-4-neon 是同一条路由。11-16 那次 mode 3 在 Ultra 号上回报 3.5 Flash-Lite，当时清单里还没有 Neon。
	"gemini-3.1-pro": {HexID: hexPro31, Mode: 3, Upstream: "3.1 Pro", UpstreamAliases: []string{"4 Neon"}, Desc: "alias of gemini-4-neon (upstream replaced 3.1 Pro with 4 Neon); needs a signed-in PAID/Ultra Google account"},
	// 3.8 Flash：Google 把原 3.7 那个 hex 原地升级了（同 hex，服务端显示名从 3.7 变 3.8）。
	// 现在服务端回报 "4 Hydrogen"，登录号（含免费号）都拿得到。匿名没有稳定拿到它的 mode（mode 6 是 Auto）。
	// gemini-3.7-flash 保留为别名（同 hex）。
	"gemini-3.8-flash":  {HexID: hexFlash38, Mode: 1, Upstream: "3.8 Flash", UpstreamAliases: []string{"4 Hydrogen"}, Desc: "Legacy Flash route, now 4 Hydrogen; needs a signed-in Google account"},
	"gemini-3.7-flash":  {HexID: hexFlash38, Mode: 1, Upstream: "3.8 Flash", UpstreamAliases: []string{"4 Hydrogen"}, Desc: "alias of gemini-3.8-flash (same route, now 4 Hydrogen)"},
	"gemini-4-hydrogen": {HexID: hexHydrogen4, Mode: 1, Upstream: "4 Hydrogen", Desc: "4 Hydrogen; needs a signed-in Google account (free accounts work too)"},
	// 4 Argon（#35）：Mode=8 是真正的选择开关（见 hexArgon4 注释）。付费/Ultra 号专属，
	// 免费号发它会被静默换成别的模型（11-16 是 3.5 Flash-Lite，11-19 是 4 Hydrogen），所以 gate 成要 cookie（modelNeedsLogin）。
	// 2026-11-16 Ultra 号实测：mode 8 现在回报 "4 Carbon"（otAQ7b 里 hex 95a4… 显示名「4 Carbon」、
	// 代号 Carbon4p0）。Argon 这个名字留着兼容老配置，gemini-4-carbon 是同一条路由的新名字。
	"gemini-4-argon":  {HexID: hexArgon4, Mode: 8, Upstream: "4 Argon", UpstreamAliases: []string{"4 Carbon"}, Desc: "alias of gemini-4-carbon (upstream renamed 4 Argon to 4 Carbon); needs a signed-in PAID/Ultra Google account"},
	"gemini-4-carbon": {HexID: hexArgon4, Mode: 8, Upstream: "4 Carbon", UpstreamAliases: []string{"4 Argon"}, Desc: "4 Carbon (most complex work); needs a signed-in PAID/Ultra Google account (free accounts get switched to 4 Hydrogen)"},
	// 4 Neon（#84）：Mode=3 选中它，付费号专属。
	"gemini-4-neon": {HexID: hexNeon4, Mode: 3, Upstream: "4 Neon", UpstreamAliases: []string{"3.1 Pro"}, Desc: "4 Neon (deeper analysis); needs a signed-in PAID/Ultra Google account"},

	// Extended-thinking variants. inner[80]=2 is orthogonal to the model hex, all can enable it;
	// but it only works when signed in, so like 3.1 Pro it is not exposed without a cookie.
	"gemini-3.6-flash-thinking":      {HexID: hexFlash36, Mode: 1, Thinking: true, Upstream: "3.6 Flash", UpstreamAliases: []string{"4 Hydrogen"}, Desc: "3.6 Flash with extended thinking; needs a signed-in cookie"},
	"gemini-3.5-flash-lite-thinking": {HexID: hexFlashLite, Mode: 6, Thinking: true, Upstream: "3.5 Flash-Lite", Desc: "3.5 Flash-Lite with extended thinking; needs a signed-in cookie"},
	"gemini-3.1-pro-thinking":        {HexID: hexPro31, Mode: 3, Thinking: true, Upstream: "3.1 Pro", UpstreamAliases: []string{"4 Neon"}, Desc: "alias of gemini-4-neon-thinking; needs a signed-in PAID/Ultra account"},
	"gemini-3.8-flash-thinking":      {HexID: hexFlash38, Mode: 1, Thinking: true, Upstream: "3.8 Flash", UpstreamAliases: []string{"4 Hydrogen"}, Desc: "Legacy Flash route with extended thinking, now 4 Hydrogen; needs a signed-in Google account"},
	"gemini-3.7-flash-thinking":      {HexID: hexFlash38, Mode: 1, Thinking: true, Upstream: "3.8 Flash", UpstreamAliases: []string{"4 Hydrogen"}, Desc: "alias of gemini-3.8-flash-thinking"},
	// Extended thinking on the same route (think=2), not a separate Mode=5 Thinking model from some
	// accounts' lists. Tested: Ultra accounts report "4 Hydrogen High"; free accounts report plain
	// "4 Hydrogen" (no High tier).
	"gemini-4-hydrogen-thinking": {HexID: hexHydrogen4, Mode: 1, Thinking: true, Upstream: "4 Hydrogen", Desc: "4 Hydrogen with extended thinking (High tier on paid accounts; free accounts get the normal tier); needs a signed-in cookie"},
	// 4 Neon + 扩展思考：实测回报 "4 Neon High"，思考链走 [4][0][37][0][0]。
	"gemini-4-neon-thinking": {HexID: hexNeon4, Mode: 3, Thinking: true, Upstream: "4 Neon", UpstreamAliases: []string{"3.1 Pro"}, Desc: "4 Neon with extended thinking; currently answers at the normal tier (the request slot that stops Neon from hanging disables High); needs a signed-in PAID/Ultra account"},
	// 4 Argon + 扩展思考：Mode=8（选 Argon）+ inner[80]=2（上游现在把这档叫 "High"）。
	// 实测回报 "4 Argon High" 且带思考链（硬题 985 字符，走既有 [4][0][37][0][0] 路径，
	// 无需改抽取代码）→ 映射成 reasoning_content。付费/Ultra 专属。
	// 2026-11-16 起 mode 8 要带 inner[49]=40 才不挂，而它会关掉思考档：现在回报普通 "4 Carbon"
	// （见 streamGenerateOnce 里 mode 8 那段）。名字留着，等找到兼得的办法。
	"gemini-4-argon-thinking": {HexID: hexArgon4, Mode: 8, Thinking: true, Upstream: "4 Argon", UpstreamAliases: []string{"4 Carbon"}, Desc: "4 Carbon/Argon with extended thinking; currently answers at the normal tier (the request slot that stops mode 8 from hanging disables High); needs a signed-in PAID/Ultra account"},
	// Medium tier: think wire value 4 (High is 2). Medium-tier thinking happens server-side and emits
	// no thinking chain, so Thinking is not set (no reasoning_content expected); the login gate relies
	// on hexArgon4 + thinkWire.
	"gemini-4-argon-thinking-medium": {HexID: hexArgon4, Mode: 8, ThinkWire: thinkingMedium, Upstream: "4 Argon", UpstreamAliases: []string{"4 Carbon"}, Desc: "4 Argon at the Medium thinking tier (thinks server-side, no reasoning_content); needs a signed-in PAID/Ultra account"},

	// Media generation. Once inner[49] is set, the server switches backend models to produce images/
	// music; artifacts are fetched via hNvQHb + the download host and returned stuffed into content
	// as a base64 data URL. All require being signed in, not exposed without a cookie.
	"gemini-image": {HexID: hexFlash36, Mode: 1, Tool: toolImage, Desc: "Image generation (Nano Banana); returns a base64 data URL; needs a signed-in cookie"},
	"gemini-music": {HexID: hexFlash36, Mode: 1, Tool: toolMusic, Desc: "Music generation (Lyria, ~30s); returns a base64 data URL; needs a signed-in cookie"},
	"gemini-video": {HexID: hexFlash36, Mode: 1, Tool: toolVideo, Desc: "Video generation (Veo, async); returns a base64 data URL; needs a signed-in cookie (usually a paid account)"},
	// Canvas: generates an immersive interactive HTML document, returned inline (not binary, no
	// download needed). Requires being signed in.
	"gemini-canvas": {HexID: hexFlash36, Mode: 1, Tool: toolCanvas, Desc: "Canvas: generates an interactive HTML document (returned inline as a ```html block); needs a signed-in cookie"},
}

// fallbackDefaultModel is the one substituted in when the default model is retired.
const fallbackDefaultModel = "gemini-3.6-flash"

// hasCookie reports whether the cookie pool has any usable account. Decides whether 3.1 Pro
// appears in the model list.
func hasCookie() bool {
	_, enabled := accountCount()
	return enabled > 0
}

// modelNeedsLogin 判断一个模型是否必须登录态才真正生效。匿名请求这批会被服务端
// 静默换成别的模型、思考链消失、媒体工具变成一句 "Are you signed in?" 文本。是
// 「没 cookie 时排除哪些模型」和「#20 匿名优先要不要占一个 cookie 账号」共用的单一判据。
//
// 按 HexID + Thinking + Tool 判：Hydrogen 和付费档的 hex（Pro/Neon/Carbon）一律要登录，
// 其余登录模型都被 Thinking 或 Tool 覆盖。
func modelNeedsLogin(mc ModelConfig) bool {
	return mc.HexID == hexPro31 || mc.HexID == hexFlash38 || mc.HexID == hexArgon4 || mc.HexID == hexNeon4 || mc.Thinking || mc.ThinkWire > 0 || mc.Tool > 0
}

// anonFirstEligible reports whether, under the "anon-first" switch, this request can go anonymous
// (without taking a cookie account): switch on + no attachment + model does not need login.
// Attachments (image/video) referenced in a conversation require login (anonymous gets 1100 from
// upstream), so an attachment always forces picking an account. With the switch off it always
// returns false (keeps the old behavior: if the pool has an account, use it).
func anonFirstEligible(mc ModelConfig, hasAttachment bool) bool {
	return rtCfg().AnonFirst && !hasAttachment && !modelNeedsLogin(mc)
}

// applyMode8Slots：4 Argon（mode 8）按浏览器 processSession 抓包补齐槽位（protobuf 字段 N == inner[N-1]，
// 2026-11-09 实测）。不补的话付费号上请求会挂起没有回应。BotGuard 槽位 inner[3]/[4] 留空。
//
// 起作用的是 inner[49]=40（2026-11-16 Ultra 号，同一程序逐槽交替实测）：带它 15/15 成功，
// 只带另外 7 个槽 0/3，什么都不带 9/27。代价是它会关掉思考档——带它时 -thinking 回报普通
// "4 Carbon"，不带才回 "4 Carbon High"。两者怎么兼得要浏览器选 High 时的上行帧才能对，
// 现在先保证不挂。其余 7 个槽照抓包保留，单独测过无害。
func applyMode8Slots(inner []interface{}) {
	inner[6] = []interface{}{1}
	inner[30] = []interface{}{}
	inner[49] = 40
	inner[68] = 2
	inner[83] = 1
	inner[91] = 1
	inner[96] = 1
	inner[98] = 1
}

// applyNoHangSlots 给付费号容易挂起的 mode 补槽。signedIn 为真表示这次带登录 cookie，
// paid 为真表示查到这个号是付费档（jSf9Qc 档位 > 1，见 tier.go），tw 是思考档（header 下标 15）。
func applyNoHangSlots(inner []interface{}, mode int, signedIn, paid bool, tw int) {
	if mode == 8 {
		applyMode8Slots(inner)
	}
	// 付费号的 mode 1（4 Hydrogen）/ mode 6（付费号上是 Auto，实测也回报 4 Hydrogen）不带
	// botguard 时会时不时挂起（#118）。2026-12-02 Ultra 号新旧两版同窗交替各 5 次：不带 49
	// Hydrogen 一次拖到 48 秒、mode 6 一次 60 秒超时另两次 37 / 48 秒；带 40 全部 5-9 秒。
	// 看图请求不带 49 这轮 5/5 正常，但它走的也是 mode 1，一并补上。
	// 思考档不补：不带 49 的 Hydrogen High 这轮 5/5、11-30 3/3 都没挂，带了反而回报普通档。
	// 免费号不补：免费号不带 49 正常，补了只会让临时对话失效。档位查不到按免费号处理。
	if signedIn && paid && (mode == 1 || mode == 6) && tw == thinkingNormal {
		inner[49] = 40
	}
	// 4 Neon（mode 3）同理：付费号上不带 botguard（inner[3]/[4]）就挂，inner[49]=40 绕得过去。
	// 2026-11-30 Ultra 号同一程序交替：不带 49 普通 0/5、-thinking 0/3 全挂到超时；带 40 普通
	// 5/5、-thinking 3/3，但 -thinking 只回报普通 "4 Neon"（High 没了）。Neon 只有付费号能用，
	// 所以不用查档位。只在登录态发：匿名带 49=40 会 0.2 秒回空响应。
	if mode == 3 && signedIn {
		inner[49] = 40
	}
}

// temporaryChatEligible reports whether this request should use the web client's native "temporary
// chat" (inner[45]=1, #34).
//
// Conflicts with multi_turn: a temporary chat does not enter the conversation list, while multi_turn
// needs to recognize continuations from history and relies on the server keeping the conversation
// around -- with both on, the continuation half is lost. So when multi_turn is on, inner[45] is
// never sent, and multi_turn decides how the conversation is kept. The call site also requires a
// signed-in cookie: anonymous never lands on an account anyway, so sending inner[45] is an
// unverified, pointless deviation.
func temporaryChatEligible() bool {
	return rtCfg().TemporaryChat && !rtCfg().MultiTurn
}

// temporaryChatFor 在 temporaryChatEligible 之上再排除视频和音乐：这两种的产物下载链只在
// hNvQHb 会话历史里，而临时对话的会话 hNvQHb 只回一个空壳（2026-12-03 Ultra 号，#102：
// 视频开临时对话 3/3 取回失败、hNvQHb 约 266 字节无下载链，只去掉 inner[45] 那次取回 MP4；
// 音乐同样失败）。生图不受影响，链接在生成响应里。不留会话改由取回后的自动删会话兜底。
func temporaryChatFor(tool int) bool {
	return temporaryChatEligible() && tool != toolVideo && tool != toolMusic
}

// availableModels returns the models worth exposing under the current config.
//
// Without a cookie configured, exclude the models that need login: anonymous requests for them are
// silently downgraded to 3.5 Flash-Lite while the client thinks it got what it asked for. Rather
// than let that "succeed", just not offer them, so selection errors out up front. Retired models
// are excluded regardless of cookie.
func availableModels() map[string]ModelConfig {
	cookie := hasCookie()
	out := make(map[string]ModelConfig, len(Models))
	for k, v := range Models {
		if v.Retired != "" || (!cookie && modelNeedsLogin(v)) {
			continue
		}
		out[k] = v
	}
	return out
}

// resolveModel maps a model name to its config.
//
// A "name@think=N" suffix is stripped and ignored. Old versions wrote it into inner[17] as thinking
// depth, which was a misread: captures show inner[17] is the turn index within a conversation (first
// turn [[0]], second turn with a conversation id [[1]], incrementing per turn), unrelated to
// thinking depth. We open a new conversation every time, so it is always 0. The suffix is ignored
// rather than erroring, to avoid breaking clients already configured with this notation.
func resolveModel(modelName string) (string, ModelConfig, error) {
	if idx := strings.Index(modelName, "@think="); idx >= 0 {
		modelName = modelName[:idx]
	}
	mc, ok := availableModels()[modelName]
	if !ok {
		if full, exists := Models[modelName]; exists && full.Retired != "" {
			return "", ModelConfig{}, fmt.Errorf("%s is retired: %s", modelName, full.Retired)
		}
		if full, exists := Models[modelName]; exists && !hasCookie() {
			downgrade := "are silently downgraded to 3.5 Flash-Lite"
			if full.Tool > 0 {
				downgrade = "are silently downgraded to a plain \"Are you signed in?\" text reply"
			}
			return "", ModelConfig{}, fmt.Errorf(
				"%s is unavailable without a Google account cookie: anonymous requests for it "+
					"%s. Add a cookie in the admin panel (Cookie pool) or via --cookie-file to enable it",
				modelName, downgrade)
		}
		return "", ModelConfig{}, fmt.Errorf("unknown model: %s", modelName)
	}
	return modelName, mc, nil
}

// StreamResult holds raw body + per-request proxy + timing info.
type StreamResult struct {
	// Emitted is the text already sent via onDelta in streaming mode; empty when non-streaming.
	Emitted string
	Raw     string
	// Reasoning is the model's thinking chain (only 3.1 Pro produces it).
	// Upstream sends it every time; we used to take only the body and throw it away.
	Reasoning string
	// EmittedReasoning is the thinking chain already sent via onReasoning in streaming mode; empty
	// when non-streaming.
	EmittedReasoning string
	// UpstreamModel is the model display name the server self-reports in response frame [42].
	// Not necessarily the same as the requested model: gemini-3.1-pro is silently downgraded to
	// 3.5 Flash-Lite when anonymous, which you cannot detect from the request name alone, so this
	// field must always be recorded.
	UpstreamModel string
	ProxyID       int64
	ProxyName     string
	// Which cookie-pool account was used, 0 = anonymous. Failed requests must carry it too --
	// when debugging "adding a cookie caused widespread failures", the one thing you most need to
	// know is which account the failing request used.
	AccountID    int64
	AccountLabel string
	// Conversation ids of this turn (cid, rid, rcid), so a caller can continue it.
	ConvCID, ConvRID, ConvRCID string
	TTFBMs                     int64
	TotalMs                    int64
	// Artifacts are the raw artifact bytes fetched by media models (image/music generation); empty
	// for non-media models.
	Artifacts []MediaArtifact
	// MediaErr records why artifact fetch failed: generation itself returned 200, but the hNvQHb /
	// download step failed. The caller errors out based on it, rather than returning a "half-success"
	// with text but no image.
	MediaErr error
}

// RateLimitError indicates all IP slots have hit the rate limit.
// When the HTTP handler sees this error it returns 429 to the client.
type RateLimitError struct {
	Reason  string // "concurrent" / "rpm" / "rph"
	ProxyID int64  // 0 = direct slot full
	// Bound: strict_proxy_binding is on and the account's bound exit (ProxyID) is unusable; no other exit was substituted.
	Bound bool
}

func (e *RateLimitError) Error() string {
	if e.Bound {
		return fmt.Sprintf("account's bound proxy #%d unavailable (%s) and strict_proxy_binding is on", e.ProxyID, e.Reason)
	}
	if e.ProxyID == 0 {
		return "direct IP slot full: " + e.Reason + " limit reached (configure proxies to scale)"
	}
	return "all proxy slots full: " + e.Reason + " limit reached"
}

// acquireSlot picks a slot with capacity for this request.
// Priority: a proxy with capacity in the proxy pool → direct.
// All full returns *RateLimitError.
//
// A caller that gets (proxy, ok=true) must pair it with a deferred releaseSlot().
func acquireSlot(preferProxyID int64) (Proxy, bool, error) {
	// 1. Try the proxy pool first (if configured)
	proxyMu.RLock()
	hasProxies := len(proxyCache) > 0
	proxyMu.RUnlock()

	if hasProxies && preferProxyID > 0 && rtCfg().StrictProxyBinding {
		// 严格绑定：只认这个号绑的出口，满了/冷却中就报错让调用方换号，不换 IP。
		// 绑定已失效（代理删了或手动禁用）时往下照常轮询，调用方会重绑。
		if p, ok, reason, bound := pickBoundProxy(preferProxyID); bound {
			if ok {
				return p, true, nil
			}
			return Proxy{}, false, &RateLimitError{Reason: reason, ProxyID: preferProxyID, Bound: true}
		}
	}
	if hasProxies {
		if p, ok, reason := pickProxyPreferring(preferProxyID); ok {
			return p, true, nil
		} else if !rtCfg().FallbackDirect {
			if reason == "unavailable" {
				return Proxy{}, false, fmt.Errorf("proxy_unavailable: all configured proxies are disabled or in circuit-breaker cooldown")
			}
			return Proxy{}, false, &RateLimitError{Reason: reason, ProxyID: -1}
		}
		// The proxy pool has proxies but none is usable (rate-limited / all disabled / all in
		// circuit-breaker cooldown). By default we do **not** fall back to direct -- configuring a
		// proxy pool means you do not want upstream to see the local IP, and a quiet direct
		// connection throws that premise away while the logs show just a few ordinary requests,
		// making it hard to notice. Deployments that prioritize availability over hiding the IP can
		// turn on fallback_direct.
		if ok, reason := trySlotAcquire(0); ok {
			logf("[proxy] proxy pool has no available exit, falling back to direct this time (fallback_direct enabled)")
			return Proxy{}, true, nil
		} else {
			return Proxy{}, false, &RateLimitError{Reason: reason, ProxyID: 0}
		}
	}

	// 2. No proxy pool configured → use the direct slot (id=0)
	if ok, reason := trySlotAcquire(0); ok {
		return Proxy{}, true, nil // ProxyID=0 means direct
	} else {
		return Proxy{}, false, &RateLimitError{Reason: reason, ProxyID: 0}
	}
}

// How many cookies at most a single request tries. With a large pool, trying every one to the end
// drags failing requests out for a long time, and 3 tries all failing basically means a pool-wide
// problem, not hitting one bad account.
const maxCookieTries = 3

// releaseSlot releases the hold. proxyID=0 means direct.
func releaseSlot(proxyID int64) {
	slotRelease(proxyID)
}

// deltaTracker converts upstream's cumulative frames into increments.
//
// 上游每帧带的是**到目前为止的全文**，不是新增部分，所以要跟已发出的做前缀
// 比对。帧之间偶尔不满足前缀关系（模型改写、或 clean 掉的 artifact 落在边界
// 上），这时宁可跳过也不能发——发了就等于把重复内容推给客户端，而已发出的
// 内容收不回来。漏掉的部分由调用方在结束时用 remainingText 补齐。
//
// 已知的一种改写：上游吐 URL 途中先把半截包成 `[http://10.9](http://10.9)`，下一帧
// 再改成完整链接（#111）。半截链接一旦发出，之后每帧都对不上前缀，整段正文被丢掉。
// 所以帧尾还没稳定的 URL / 自动链接先扣住不发（trimUnstableTrailingLink），等后面的
// 字符到了再发；回复真以 URL 结尾的，由收尾的 remainingOf 补发。
type deltaTracker struct {
	emitted  string
	diverged bool // 已记过一次前缀失配，避免每帧刷日志
}

var (
	trailingAutoLinkRe = regexp.MustCompile(`\[https?://[^\s\]]+\]\(https?://[^\s)]+\)$`)
	trailingOpenLinkRe = regexp.MustCompile(`\[https?://[^\s\]]*(?:\]\([^)]*)?$`)
	trailingBareURLRe  = regexp.MustCompile(`https?://[^\s)\]>` + "`" + `"'<]+$`)
	// 帧尾半截的引用标记（[ / [cite / [cite: 1 …）：下一帧补全后会被 stripCiteMarkers 删掉，
	// 先发出去就跟已发正文对不上前缀了。
	trailingCiteRe = regexp.MustCompile(`\[(?:c(?:i(?:t(?:e(?:_[a-z]*|:[^\]\n]*)?)?)?)?)?$`)
)

// trimUnstableTrailingLink 去掉帧尾还没稳定的 URL / Markdown 自动链接片段（来自 #111）。
func trimUnstableTrailingLink(s string) string {
	for _, re := range []*regexp.Regexp{trailingAutoLinkRe, trailingOpenLinkRe, trailingBareURLRe, trailingCiteRe} {
		if loc := re.FindStringIndex(s); loc != nil {
			return s[:loc[0]]
		}
	}
	return s
}

// Push 吃进一帧的累积全文，返回相对上一次的增量；没有新增或无法安全 diff 时返回 ""。
// 前缀失配时不猜续发点（猜错会给客户端发重复或缺字的内容），只记一条日志：位置和长度
// 够判断是哪种改写，不含正文。
func (d *deltaTracker) Push(fullText string) string {
	safe := trimUnstableTrailingLink(cleanGeminiText(fullText))
	if len(safe) <= len(d.emitted) {
		return ""
	}
	if !strings.HasPrefix(safe, d.emitted) {
		if !d.diverged {
			d.diverged = true
			logf("[stream] 上游改写了已发出的正文，之后的增量无法安全转发：已发 %d 字节，新帧 %d 字节，公共前缀 %d 字节",
				len(d.emitted), len(safe), commonPrefixLen(safe, d.emitted))
		}
		return ""
	}
	delta := safe[len(d.emitted):]
	d.emitted = safe
	return delta
}

func commonPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// pinnedAccountError indicates the account specified by PinAccountID is unusable: Err nil means the
// account was deleted / disabled, otherwise the login state is invalid (Err is the XSRF-fetch
// error). The caller uses it to decide "switch to the next account", not by matching message text.
type pinnedAccountError struct {
	ID  int64
	Err error
}

func (e *pinnedAccountError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("account #%d is not available (deleted or disabled)", e.ID)
	}
	return fmt.Sprintf("pinned account #%d is not signed in: %v", e.ID, e.Err)
}

func (e *pinnedAccountError) Unwrap() error { return e.Err }

// streamGenerate POSTs to Gemini's StreamGenerate endpoint and returns raw body
// plus proxy/timing telemetry for the metrics layer.
// The 80-slot inner array is verbatim from the Python reference.
// onDelta non-nil enables true streaming: parse each frame upstream writes, prefix-diff against
// what was already emitted, and call back the new part immediately. Each upstream frame carries the
// cumulative full text, not an increment, so the diff must be done ourselves. Once content has been
// emitted there are no more retries -- a retry would send the client duplicate text.
func streamGenerate(prompt, latest string, mc ModelConfig,
	onDelta, onReasoning func(string)) (*StreamResult, error) {
	return streamGenerateWithFiles(prompt, latest, mc, nil, onDelta, onReasoning)
}

// fileRef is a reference to an already-uploaded attachment.
type fileRef struct {
	Ref  string // the path returned by upload, like /contrib_service/ttl_1d/…
	Name string // the file name shown to the model
	Kind int    // attachment type: 1=image, 3=text/generic file
	Mime string // content type, which the server uses to decide how to parse the attachment
}

// streamGenerateWithFiles is the same as above but can carry attachments.
//
// Attachments go in inner[0][3], shape [[[ref, 1], "filename"], …]. Attachments only work when
// signed in: anonymous can upload a file, but referencing it in a conversation gets 1100 from the
// server.
func streamGenerateWithFiles(prompt, latest string, mc ModelConfig, pending []pendingUpload,
	onDelta, onReasoning func(string)) (*StreamResult, error) {
	// strict_model account switch: a downgraded account is put on cooldown, excluded this time, and
	// the next account is tried. The cap is maxCookieTries, same as the XSRF account switch -- several
	// accounts in a row being downgraded means the pool is exhausted overall, not one bad account.
	exclude := map[int64]bool{}
	var res *StreamResult
	var err error
	for try := 0; try < maxCookieTries; try++ {
		next, nextErr := streamGenerateOnce(prompt, latest, mc, pending, onDelta, onReasoning, exclude)
		var exhausted *ModelDowngradedError
		if try > 0 && errors.As(nextErr, &exhausted) && exhausted.Reported == "" {
			// No account left to pick when switching: report the previous account's real downgrade
			// (with the self-reported model name), and fill in the unfreeze time.
			var last *ModelDowngradedError
			if errors.As(err, &last) {
				last.RetryAfter = exhausted.RetryAfter
			}
			return res, err
		}
		res, err = next, nextErr
		if !retryOnAnotherAccount(res, err, mc, exclude) {
			return res, err
		}
	}
	return res, err
}

func streamGenerateOnce(prompt, latest string, mc ModelConfig, pending []pendingUpload,
	onDelta, onReasoning func(string), exclude map[int64]bool) (*StreamResult, error) {
	var files []fileRef

	// Pick the account first, then pick the proxy by the exit it was last bound to -- one account
	// should go out from the same IP as consistently as possible, otherwise an account hopping across
	// dozens of exits looks to Google like account sharing.
	//
	// Picking the account before acquireSlot does not violate "XSRF must go through the real exit":
	// picking only reads the DB and sends no request; the one that actually sends is getXSRF below,
	// after the slot is acquired.
	// #20 anon-first: when login-only capabilities are not needed, do not occupy a cookie account;
	// go anonymous to save quota (see anonFirstEligible). With an attachment (image/video) anonymous
	// is not allowed -- the uploadBytes block below errors out directly because cookieStr=="".
	var acct *CookieAccount
	skip := exclude
	if mc.PinAccountID > 0 {
		a := accountByID(mc.PinAccountID)
		if a == nil || a.Status != "enabled" {
			return &StreamResult{}, &pinnedAccountError{ID: mc.PinAccountID}
		}
		acct = a
	} else if !anonFirstEligible(mc, len(pending) > 0) {
		a, s, err := pickAccountForModel(mc, exclude)
		if err != nil {
			return &StreamResult{}, err
		}
		acct, skip = a, s
	}
	preferProxy := int64(0)
	if acct != nil {
		preferProxy = acct.ProxyID
	}

	// On error, still carry back "which account / which exit was used", otherwise the failure record
	// is all blank. picked is filled only after the slot is acquired; the closure captures it, so
	// each later attrib carries the exit at that moment.
	var picked Proxy
	var cookieID int64
	var cookieLabel string
	attrib := func(err error) (*StreamResult, error) {
		return &StreamResult{
			AccountID: cookieID, AccountLabel: cookieLabel,
			ProxyID: picked.ID, ProxyName: picked.Name,
		}, err
	}

	// Acquire a slot through the rate limiter (proxy or direct). All slots full → 429 directly.
	p, slotOK, slotErr := acquireSlot(preferProxy)
	// strict_proxy_binding：这个号绑的出口用不上，就换一个号（它有自己的出口），不换 IP。
	// 换不到号就报绑定出口不可用（429），不能落到 pickAccountForModel 的「全池降级」那个错。
	var bindErr *RateLimitError
	if !slotOK && acct != nil && mc.PinAccountID == 0 && errors.As(slotErr, &bindErr) && bindErr.Bound {
		busy := map[int64]bool{}
		for id := range skip {
			busy[id] = true
		}
		for !slotOK && errors.As(slotErr, &bindErr) && bindErr.Bound {
			busy[acct.ID] = true
			next, ok := pickCookieAccountExcept(busy)
			if !ok {
				break
			}
			acct = next
			p, slotOK, slotErr = acquireSlot(acct.ProxyID)
		}
		skip = busy
	}
	if !slotOK {
		return attrib(slotErr)
	}
	picked = p
	defer releaseSlot(picked.ID) // picked.ID=0 means the direct slot

	// Empty picked.URL = the direct slot. Proxies have only the proxy-pool entry point, no other
	// fallback exit (the former "static proxy" field was merged into the pool, see
	// seedProxiesFromConfig).
	proxyURL := picked.URL
	pickedOK := picked.ID > 0 // whether a proxy-pool proxy was actually used

	// Fetch the XSRF token. One dead cookie should not fail the whole request: if the current
	// account can't get it, switch to the next, up to maxCookieTries. Without this, 1 bad account
	// out of 2 in the pool would fail about half the requests, and each failure looks like an
	// upstream problem, so the user just feels "the success rate is mysteriously low".
	//
	// The account switch does **not** switch the exit: the exit was chosen by the first account's
	// binding, and switching exits within the same request makes no sense.
	cookieStr, sapisid, xsrfToken := "", "", ""
	authUser := 0 // account index (/u/N) of the account finally used, 0 for anonymous
	var lastCookieErr error
	tried := map[int64]bool{}
	// Give each account only one "retry after rotation" chance, to avoid hitting
	// accounts.google.com repeatedly within one request.
	rotatedOnce := map[int64]bool{}
	for acct != nil && len(tried) < maxCookieTries {
		tried[acct.ID] = true
		// Record attribution first: even if this round fails it leaves a trace, so the panel shows
		// which account is going bad.
		cookieID, cookieLabel = acct.ID, accountDisplayName(acct)
		tok, err := getXSRF(acct.Cookie, acct.AuthUser, proxyURL)
		if err == nil {
			cookieStr, sapisid, xsrfToken = acct.Cookie, extractSAPISID(acct.Cookie), tok
			authUser = acct.AuthUser
			// Write the binding only when "not yet bound" or "the bound exit is gone".
			//
			// Never overwrite just because "this time it went through a different exit": the exit is
			// chosen by the **first account picked this time**, and picking switches (a newly added
			// account has last_used_at=0 and sorts first, and hitting a bad one switches away).
			// Overwriting the current account's binding with someone else's exit means every time a
			// bad account is hit, the good account's stickiness gets scattered once -- in testing
			// that is exactly how it scattered.
			if acct.ProxyID == 0 || !proxyUsableByID(acct.ProxyID) {
				bindAccountProxy(acct.ID, picked.ID)
			}
			break
		}
		// Failing to get SNlM0e basically means this cookie is already dead (the page treats us as
		// an anonymous user). Before switching accounts, give it one chance: force a rotation once
		// and refetch.
		//
		// Rotation re-issues __Secure-1PSIDTS (the ticket that expires in ~30 minutes) and merges
		// *SIDCC. An account whose ticket merely expired but whose persistent identity is still
		// valid can be recovered this way; if not, then switch accounts. Only one try, and only this
		// round.
		if !rotatedOnce[acct.ID] {
			rotatedOnce[acct.ID] = true
			if _, _, rerr := rotateAccount(*acct); rerr == nil {
				if fresh := accountByID(acct.ID); fresh != nil {
					if tok2, err2 := getXSRF(fresh.Cookie, fresh.AuthUser, proxyURL); err2 == nil {
						logf("[cookie] account #%d recovered after rotation", acct.ID)
						acct = fresh
						cookieStr, sapisid, xsrfToken = fresh.Cookie, extractSAPISID(fresh.Cookie), tok2
						authUser = fresh.AuthUser
						if fresh.ProxyID == 0 || !proxyUsableByID(fresh.ProxyID) {
							bindAccountProxy(fresh.ID, picked.ID)
						}
						break
					}
				}
			}
		}
		// Cannot be recovered: if it is the cookie's fault, record one failure so the panel shows
		// which account should be replaced; disconnections or a blocked exit are not recorded (see
		// xsrfErrBlamesCookie). Then switch to the next.
		if xsrfErrBlamesCookie(err) {
			markCookieByStatus(acct.ID, 401, err.Error())
		}
		lastCookieErr = err
		logf("[cookie] account #%d unavailable, switching to next: %v", acct.ID, err)
		if mc.PinAccountID > 0 {
			acct = nil // pinned: never switch to another account mid-conversation
			continue
		}
		next := map[int64]bool{}
		for id := range skip {
			next[id] = true
		}
		for id := range tried {
			next[id] = true
		}
		acct, _ = pickCookieAccountExcept(next) // 取不到时返回 nil，循环自然结束
		// 严格绑定：出口已经定了，绑在别的出口上的号不能借用这个出口。
		for acct != nil && strictBoundElsewhere(acct, picked.ID) {
			next[acct.ID] = true
			acct, _ = pickCookieAccountExcept(next)
		}
	}
	if lastCookieErr != nil && cookieStr == "" {
		if mc.PinAccountID > 0 {
			return attrib(&pinnedAccountError{ID: mc.PinAccountID, Err: lastCookieErr})
		}
		if !rtCfg().FallbackAnon {
			// Default to erroring rather than downgrading: when a cookie dies upstream does not
			// reject, it just treats you as anonymous, and a plain-text request still returns 200 --
			// so 3.1 Pro is silently downgraded to 3.5 Flash-Lite, the thinking chain disappears, and
			// the client has no way to tell. Better to fail explicitly than give a fake success.
			return attrib(fmt.Errorf("all %d accounts in the cookie pool are unavailable (last one: %w); "+
				"go to the panel \"Cookie Pool\" and use the \"Check\" button to inspect each one, or enable fallback_anon to fall back to anonymous",
				len(tried), lastCookieErr))
		}
		logf("[cookie] all %d accounts tried are unavailable, falling back to anonymous this time (capability degrades to anonymous tier)", len(tried))
		cookieID, cookieLabel = 0, ""
	}

	// The endpoint can only be built once the account and exit are settled:
	//   - the path needs /u/N to land on the Nth account, and the loop above may have switched
	//     accounts (the index changes with it)
	//   - currentBL may kick off a background fetch along the way, and that fetch must go through the
	//     same exit as the real request, otherwise even with a proxy pool it leaks once from the
	//     local IP
	reqid := time.Now().Unix() % 1000000
	endpoint := fmt.Sprintf(
		"%s/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate?bl=%s&hl=en&_reqid=%d&rt=c",
		geminiBase(authUser), currentBL(proxyURL), reqid,
	)

	// Attachment upload needs a cookie and must go through the same account and exit as the real
	// request, so it belongs here.
	if len(pending) > 0 {
		if cookieStr == "" {
			return attrib(fmt.Errorf("attachment input needs a Google account cookie: " +
				"anonymous uploads succeed but referencing them in a conversation is " +
				"rejected upstream. Add a cookie in the admin panel (Cookie pool)"))
		}
		nImg, nVid, nAudio, nFile := 0, 0, 0, 0
		for _, u := range pending {
			ref, uerr := uploadBytes(cookieStr, authUser, proxyURL, u.Data, u.Name, u.Mime)
			if uerr != nil {
				return attrib(fmt.Errorf("failed to upload attachment %s: %w", u.Name, uerr))
			}
			files = append(files, fileRef{Ref: ref, Name: u.Name, Kind: u.Kind, Mime: u.Mime})
			switch {
			case u.Kind == 1:
				nImg++
			case u.Kind == 2:
				nVid++
			case strings.HasPrefix(u.Mime, "audio/"):
				nAudio++
			default:
				nFile++
			}
		}
		logf("[attachments] uploaded %d images / %d videos / %d audio / %d files", nImg, nVid, nAudio, nFile)
	}

	// Convert an over-long prompt into a text attachment. Can only be done after the account and exit
	// are picked: uploading needs a cookie and must go through the same exit as the real request.
	budget := rtCfg().MaxPromptBytes
	if p, f, used, ferr := prepareContextFile(prompt, latest, budget, cookieStr, authUser, proxyURL); ferr != nil {
		return attrib(ferr)
	} else if used {
		prompt = p
		files = append(files, f...)
	}
	if budget > 0 && len(prompt) > budget {
		return attrib(&PromptTooLongError{
			Bytes: len(prompt), Budget: budget, HasCookie: cookieStr != "",
		})
	}

	inner := make([]interface{}, innerSlots)
	if len(files) > 0 {
		// Shape taken verbatim from the browser capture:
		//   [[[path, type, null, mime], "filename", null×6, [0]], …]
		// The type field is 1=image / 2=video / 3=generic file / 4=audio.
		refs := make([]interface{}, 0, len(files))
		for _, f := range files {
			kind := f.Kind
			if kind == 0 {
				kind = 3
			}
			mime := f.Mime
			if mime == "" {
				mime = "text/plain"
			}
			refs = append(refs, []interface{}{
				[]interface{}{f.Ref, kind, nil, mime}, f.Name,
				nil, nil, nil, nil, nil, nil,
				[]interface{}{0},
			})
		}
		inner[0] = []interface{}{prompt, 0, nil, refs, nil, nil, 0}
	} else {
		inner[0] = []interface{}{prompt, 0, nil, nil, nil, nil, 0}
	}
	inner[1] = []interface{}{"en"}
	inner[2] = []interface{}{"", "", "", nil, nil, nil, nil, nil, nil, ""}
	inner[6] = []interface{}{0}
	inner[7] = 1
	inner[10] = 1
	inner[11] = 0
	// Turn index within a conversation; we start a new conversation every time, so always 0.
	inner[17] = []interface{}{[]interface{}{0}}
	if mc.Cont != nil {
		// Continue an existing conversation: [cid, rid, rcid, null×6, tok26] + turn index
		// (same shape as conversation.go's multi-turn path).
		inner[2] = []interface{}{mc.Cont.CID, mc.Cont.RID, mc.Cont.RCID, nil, nil, nil, nil, nil, nil, ""}
		inner[17] = []interface{}{[]interface{}{mc.Cont.Turn}}
	}
	inner[18] = 0
	inner[27] = 1
	inner[30] = []interface{}{4}
	// In the captures the browser sends [1] in all three scenarios (with cookie / without cookie /
	// extended thinking). We originally wrote [2], a value copied in early days and since disproven
	// at the protocol level. The meaning is still unknown; anonymous accepts both values, but there
	// is no reason to keep deviating from the browser.
	inner[41] = []interface{}{1}
	// Temporary chat (#34): inner[45]=1 keeps this out of the account's conversation list and out of
	// training. Only sent with a signed-in cookie -- anonymous never lands on an account, so sending
	// it is pointless and unverified. When multi_turn is on, temporaryChatEligible is simply false
	// (the two conflict, see there). Not sent for video / music, see temporaryChatFor.
	tempChat := temporaryChatFor(mc.Tool) && cookieStr != ""
	if tempChat {
		inner[45] = 1
	}
	inner[53] = 0
	reqUUID := uuid.NewString()
	inner[59] = reqUUID
	inner[61] = []interface{}{}
	inner[68] = 1
	mode := mc.wireMode(cookieStr != "")
	inner[79] = mode
	tw := mc.thinkWire()
	inner[80] = tw
	inner[91] = 0
	inner[96] = 0
	if tw != thinkingNormal {
		inner[96] = 1
	}
	applyNoHangSlots(inner, mc.Mode, cookieStr != "",
		cookieStr != "" && paidAccount(cookieStr, sapisid, xsrfToken, proxyURL, authUser), tw)
	// 媒体工具开关。填了服务端就换后端模型出图/出乐（响应里带产物引用，字节要另取）。
	if mc.Tool > 0 {
		inner[49] = mc.Tool
	}
	// 带 49=40 时 inner[45] 临时对话不生效（2026-11-30 Ultra 号：49=40 成功 16 次，会话列表多出 16 条；
	// 不带 49 的成功请求一条没留），自动删会话不能再以「临时对话开着」为由跳过。
	tempChatHolds := tempChat && inner[49] != 40
	// 视频还要在 inner[55] 指定画幅比例：[[16]]=16:9，[[17]]=9:16（抓包）。
	if mc.Tool == toolVideo {
		aspect := 16
		if mc.VideoAspect == 17 {
			aspect = 17
		}
		inner[55] = []interface{}{[]interface{}{aspect}}
	}

	innerJSON, err := json.Marshal(inner)
	if err != nil {
		return nil, err
	}
	outer := []interface{}{nil, string(innerJSON)}
	outerJSON, err := json.Marshal(outer)
	if err != nil {
		return nil, err
	}

	// With a cookie, an extra form field at (the XSRF token) must be sent, otherwise upstream 400s
	// directly. Anonymous requests do not need it; getXSRF returns an empty string for an empty
	// cookie. See xsrf.go.
	buildBody := func(at string) string {
		form := url.Values{}
		form.Set("f.req", string(outerJSON))
		if at != "" {
			form.Set("at", at)
		}
		return form.Encode()
	}

	body := buildBody(xsrfToken)

	// 抓包里 header 下标 16 和 inner[59] 是两个不同的 uuid，各生成各的。
	modelHeader := buildModelHeader(mc.HexID, mode, mc.thinkWire(), uuid.NewString())
	sessionHeader := fmt.Sprintf(`["%s",1]`, reqUUID)

	geminiHeaders := buildGeminiHeaders(cookieStr, sapisid, mc.HexID)
	setAuthUserHeaders(geminiHeaders, authUser)
	geminiHeaders["x-goog-ext-525001261-jspb"] = modelHeader
	geminiHeaders["x-goog-ext-525005358-jspb"] = sessionHeader
	var lastErr error
	// The last HTTP status code obtained; 0 means it failed at the network layer with no response.
	// Cookie health only recognizes 401/403; other statuses are not the cookie's fault, see
	// markCookieByStatus.
	lastStatus := 0
	xsrfRetried := false // XSRF self-heal happens only once, to avoid an infinite loop
	t0 := time.Now()

	tracker := &deltaTracker{}
	rtracker := &deltaTracker{}
	strictCheck := strictLineCheck(mc, func() int64 { return cookieID })
	var lineCB func(string) error
	if onDelta != nil || onReasoning != nil || strictCheck != nil {
		lineCB = func(line string) error {
			if strictCheck != nil {
				if err := strictCheck(line); err != nil {
					return err
				}
			}
			// Intercept the failure reply before it is emitted to the client; break the read and go
			// through the retry below.
			if failureReplyInLine(line) {
				return errUpstreamFailureReply
			}
			// The thinking chain is pushed to completion before the body's turn, so handle it first,
			// then the client gets the right order.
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

	// New protocol (#43): same inner, only the transport layer changes; the returned raw is already
	// wrapped in the old format, so the checks below apply as-is.
	useWC := rtCfg().WebChannel
	wcReq := wcRequest{
		Inner: wcInnerWithoutPrompt(inner), Prompt: prompt,
		HexID: mc.HexID, Mode: mode, Think: mc.thinkWire(),
		Cookie: cookieStr, SAPISID: sapisid, AuthUser: authUser,
		SourceIP: mc.SourceIP, TraceID: mc.TraceID,
	}
	for attempt := 0; attempt < rtCfg().RetryAttempts; attempt++ {
		var statusCode int
		var raw []byte
		var ttfb int64
		var setCookie []string
		var err error
		if useWC {
			wcReq.Cookie = cookieStr
			statusCode, raw, ttfb, setCookie, err = doWebChannelRequest(wcReq, proxyURL, lineCB)
		} else {
			statusCode, raw, ttfb, setCookie, err = doGeminiRequest(endpoint, body, geminiHeaders, proxyURL, mc.SourceIP, mc.TraceID, lineCB)
		}
		if len(setCookie) > 0 && cookieID > 0 {
			if merged := mergeSetCookie(cookieStr, setCookie); merged != cookieStr {
				cookieStr = merged
				updateAccountCookie(cookieID, merged)
			}
		}
		// A downgrade is not the exit's or cookie's fault and should not be retried: sending the same
		// account again still gets downgraded.
		var mde *ModelDowngradedError
		if errors.As(err, &mde) {
			res, _ := attrib(nil)
			res.UpstreamModel = mde.Reported
			res.TotalMs = time.Since(t0).Milliseconds()
			// Carry the already-emitted part: the caller uses it to decide whether it can still
			// switch accounts and retry.
			res.Emitted, res.EmittedReasoning = tracker.emitted, rtracker.emitted
			return res, err
		}
		if err != nil {
			lastErr = err
			// 出错话术不记进代理健康度：匿名直连也一样出，跟出口无关，算进去会误熔断。
			// 空闲超时同理不记：首字节已经到了（出口通的），是上游开流后自己卡住，不是出口的锅。
			if pickedOK && !errors.Is(err, errUpstreamFailureReply) && !errors.Is(err, errIdleTimeout) {
				recordProxyResult(picked.ID, false, err.Error())
			}
			// Once content has been emitted to the client there can be no retry, otherwise it
			// duplicates (the thinking chain counts as emitted too).
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			if !retryAfterTimeout(err) {
				logf("upstream timeout, retry_on_timeout is off, not retrying: %v", err)
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				logf("retry %d/%d: %v", attempt+1, rtCfg().RetryAttempts, err)
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		if statusCode != 200 {
			// When the token expires, upstream returns 400 + xsrf. Invalidate the cache, refetch once,
			// and resend; this self-heal does not count against the retry budget, otherwise one
			// expiry would eat all the retries.
			if statusCode == 400 && isXSRFError(string(raw)) && cookieStr != "" && !xsrfRetried {
				xsrfRetried = true
				invalidateXSRF(cookieStr)
				if tok, e := getXSRF(cookieStr, authUser, proxyURL); e == nil {
					body = buildBody(tok)
					geminiHeaders = buildGeminiHeaders(cookieStr, sapisid, mc.HexID)
					setAuthUserHeaders(geminiHeaders, authUser)
					geminiHeaders["x-goog-ext-525001261-jspb"] = modelHeader
					geminiHeaders["x-goog-ext-525005358-jspb"] = sessionHeader
					attempt--
					continue
				}
			}
			lastErr = fmt.Errorf("upstream HTTP %d: %s", statusCode, truncate(string(raw), 200))
			lastStatus = statusCode
			if pickedOK {
				recordProxyResult(picked.ID, false, lastErr.Error())
			}
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		// HTTP 200 but not a single content frame -- a transient upstream rejection (the 1155 in the
		// response). It is not rate limiting: a clean IP firing 15 times 1s apart all pass, 10
		// concurrent from the same IP for 18 total all pass, an IP that has fired 60+ times still
		// succeeds afterward; there is no predictable threshold, and the same request sometimes
		// succeeds and sometimes fails. Resending once usually works, so it must be included in
		// retries -- otherwise one blip becomes a client-visible 502.
		//
		// The criterion is **whether there is a content frame**, not BardErrorInfo: a normal
		// response's end frame also carries an error code (1096 = conversation not persisted), and
		// judging by it would mark every normal response as failed.
		// Video: Gemini now acks with a keyed-object frame ({"7":["I'm generating your
		// video…",["video_generation",…]]}) that has no inner[4] text, so hasContentFrame
		// says "empty" — but the job is already queued upstream. Retrying here generates
		// one extra video per attempt (burning daily quota). Once a conversation id
		// exists, treat it as accepted and let fetchMediaArtifacts poll hNvQHb.
		if !hasContentFrame(string(raw)) && !videoAccepted(mc.Tool, string(raw)) {
			lastErr = fmt.Errorf("upstream returned no content frame (raw %d bytes)", len(raw))
			if pickedOK {
				// Count against proxy health: 1155 correlates strongly with exit quality (a clean
				// exit: 0 occurrences in 60+ tries, a dirty exit: ~9 a day), and hitting it
				// repeatedly means this exit should rest.
				recordProxyResult(picked.ID, false, lastErr.Error())
			}
			if tracker.emitted != "" || rtracker.emitted != "" {
				break
			}
			if attempt < rtCfg().RetryAttempts-1 {
				logf("retry %d/%d: empty response (no content frame, %d bytes)", attempt+1, rtCfg().RetryAttempts, len(raw))
				time.Sleep(time.Duration(rtCfg().RetryDelaySec) * time.Second)
			}
			continue
		}
		// Non-streaming has no lineCB, so the failure-reply check is done here. Retry is the same as
		// for an empty response: resending usually works.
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
		if pickedOK {
			recordProxyResult(picked.ID, true, "")
		}
		markCookieByStatus(cookieID, 200, "")
		result := &StreamResult{
			Emitted:          tracker.emitted,
			EmittedReasoning: rtracker.emitted,
			Raw:              string(raw),
			Reasoning:        extractReasoning(string(raw)),
			UpstreamModel:    extractUpstreamModel(string(raw)),
			ProxyID:          picked.ID,
			ProxyName:        picked.Name,
			AccountID:        cookieID,
			AccountLabel:     cookieLabel,
			TTFBMs:           ttfb,
			TotalMs:          time.Since(t0).Milliseconds(),
		}
		// 媒体模型：生成的产物字节不在这条响应里，要用同一套 cookie / 出口再走一遍
		// hNvQHb + 下载 host 取回。取不到就记 MediaErr，让上层报错而不是返回半成品。
		// 生图被拒时没有图可取，跳过取回（否则白轮询 hNvQHb 十几秒），由 mediaReply 返回正文。
		if (mc.Tool == toolImage && imageGenStarted(string(raw))) || mc.Tool == toolMusic || mc.Tool == toolVideo {
			mime := "image/png"
			switch mc.Tool {
			case toolMusic:
				mime = "audio/mpeg"
			case toolVideo:
				mime = "video/mp4"
			}
			cid, rid, _, _ := parseConvIDs(string(raw))
			if cid == "" {
				cid = extractConversationID(string(raw))
			}
			result.ConvCID, result.ConvRID = cid, rid
			arts, rcid, aerr := fetchMediaArtifacts(
				mc.Tool, string(raw), cid, rid,
				cookieStr, sapisid, xsrfToken, proxyURL, mime, authUser)
			result.ConvRCID = rcid
			if aerr != nil {
				logf("[media] failed to fetch artifacts: %v", aerr)
				result.MediaErr = aerr
			} else {
				result.Artifacts = arts
				logf("[media] fetched %d artifacts", len(arts))
			}
		}
		fetchUnrequestedMedia(mc, result, cookieStr, sapisid, xsrfToken, proxyURL, authUser)
		// #19 自动删会话：出完结果把 gemini.google.com 上留下的这条会话删掉，避免
		// 用户账号里堆一堆。只登录态能删（要 XSRF），异步 best-effort，不影响响应。
		//
		// 临时对话（#34）生效时跳过：那条压根没进会话列表，删它是多发一次 RPC 删空气。
		// 这正是临时对话比 create-then-delete 省的那一次出站请求。
		//
		// 开了临时对话却被 49=40 废掉、或因视频/音乐没发临时对话时也删：用户要的是「不留会话」，
		// 没开 auto_delete 也照删。这里在取回产物之后，删了不影响下载。
		if (rtCfg().AutoDeleteConversation || temporaryChatEligible()) && !tempChatHolds && cookieStr != "" && xsrfToken != "" {
			if cid := extractConversationID(string(raw)); cid != "" {
				go deleteConversation(cid, cookieStr, sapisid, xsrfToken, proxyURL, authUser)
			}
		}
		return result, nil
	}
	if lastErr != nil {
		markCookieByStatus(cookieID, lastStatus, lastErr.Error())
	}
	return attrib(lastErr)
}

// upstreamModelRe matches the server-self-reported model display name in a response frame (the
// frame's [42] position). Like ...,"fbb127bbb056c959",null,null,"3.6 Flash",true,...
var upstreamModelRe = regexp.MustCompile(`\\"[0-9a-f]{16}\\",null,null,\\"([^"\\]{1,40})\\"`)

// extractUpstreamModel returns the model name the server actually used, or "" if not found.
func extractUpstreamModel(raw string) string {
	m := upstreamModelRe.FindAllStringSubmatch(raw, -1)
	if len(m) == 0 {
		return ""
	}
	return m[len(m)-1][1]
}

// upstreamModelIDRe captures the 16-hex model build id that sits right before the display name
// in the same frame. It is a finer fingerprint of the exact served build than the display name.
var upstreamModelIDRe = regexp.MustCompile(`\\"([0-9a-f]{16})\\",null,null,\\"[^"\\]{1,40}\\"`)

// extractUpstreamModelID returns the 16-hex model build id the server reports, or "" if not found.
func extractUpstreamModelID(raw string) string {
	m := upstreamModelIDRe.FindAllStringSubmatch(raw, -1)
	if len(m) == 0 {
		return ""
	}
	return m[len(m)-1][1]
}

// buildModelHeader assembles x-goog-ext-525001261-jspb; the shape is taken slot by slot from the
// capture:
//
//	[1,null,null,null,"<hex>",null,null,0,[4,5,6,8],null,null,1,null,null,<mode>,<think>,"<uuid>"]
//	index               4                8                          14      15       16
//
// Index 14 shares inner[79]'s value and index 15 shares inner[80]'s value -- model and thinking
// mode are each stored once in the header and once in the payload. **The server honors the
// header**: setting only inner[80]=2 while leaving the header in minimal form gives a 0-character
// thinking chain for all three models in testing; this is the same rule as "the header overrides
// inner[79]" for model selection itself.
//
// Index 16 is **another** uuid, not the same value as inner[59] -- the one that shares inner[59]'s
// value is x-goog-ext-525005358-jspb. Both captures show this pattern, so do not take the shortcut
// of reusing the same one.
//
// When uuid is empty, fall back to the minimal form (the anonymous path does not need these slots,
// and sending a shorter chunk is simpler).
func buildModelHeader(hexID string, mode, think int, uuid string) string {
	if uuid == "" {
		return fmt.Sprintf(`[1,null,null,null,"%s"]`, hexID)
	}
	return fmt.Sprintf(
		`[1,null,null,null,"%s",null,null,0,[4,5,6,8],null,null,1,null,null,%d,%d,"%s"]`,
		hexID, mode, think, uuid)
}

// buildGeminiHeaders prepares the application-layer headers StreamGenerate requires.
// hexID decides which model the server uses; if empty, the server always falls back to
// 3.5 Flash-Lite.
func buildGeminiHeaders(cookieStr, sapisid, hexID string) map[string]string {
	h := map[string]string{
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Content-Type":    "application/x-www-form-urlencoded;charset=UTF-8",
		"Origin":          "https://gemini.google.com",
		"Referer":         "https://gemini.google.com/app",
		"X-Same-Domain":   "1",
		"X-Goog-AuthUser": "0",
		// The browser sends these two every time, with fixed values.
		"x-goog-ext-73010989-jspb": "[0]",
		"x-goog-ext-73010990-jspb": "[0,0,0]",
	}
	if hexID != "" {
		h["x-goog-ext-525001261-jspb"] = buildModelHeader(hexID, 0, 0, "")
	}
	if cookieStr != "" {
		h["Cookie"] = cookieStr
	}
	if sapisid != "" {
		h["Authorization"] = makeSAPISIDHash(sapisid)
	}
	return h
}

// setAuthUserHeaders aligns the request headers to account number authuser: Referer becomes
// /u/N/app, X-Goog-AuthUser is set to N. Account selection relies on the request path (see
// geminiBase); this header is ignored in testing, and setting it to N just keeps it from
// contradicting the path. For authuser=0, left unchanged.
func setAuthUserHeaders(h map[string]string, authuser int) {
	if authuser <= 0 {
		return
	}
	h["Referer"] = geminiBase(authuser) + "/app"
	h["X-Goog-AuthUser"] = strconv.Itoa(authuser)
}

// doGeminiRequest sends one request to endpoint. Non-empty proxyURL uses stdlib (supports
// socks5/http), empty uses tls-client (real chrome146 fingerprint). Returns
// (HTTP status, body bytes, err). The extra setCookie return value: the server refreshes SIDCC /
// __Secure-1PSIDCC / __Secure-3PSIDCC on almost every response, and the browser accepts them and
// sends them back. A client that keeps sending the old values is judged to be a stale session, and
// in testing the account dies in an hour or two -- so these must be accepted and written back to
// the account.
func doGeminiRequest(endpoint, body string, headers map[string]string, proxyURL, sourceIP, traceID string,
	onLine func(string) error) (int, []byte, int64, []string, error) {
	sendAt := time.Now()
	idle := time.Duration(rtCfg().StreamIdleTimeoutSec) * time.Second
	ctx := withTrace(withSourceIP(context.Background(), sourceIP), traceID)
	if proxyURL != "" {
		// Use stdlib's http.ProxyURL, known to work over socks5/socks5h.
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(body))
		if err != nil {
			return 0, nil, 0, nil, err
		}
		applyChromeHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		client := getStdlibClient(proxyURL)
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, 0, nil, err
		}
		defer resp.Body.Close()
		raw, ttfb, err := readBodyWithIdle(resp.Body, onLine, sendAt, idle)
		if err != nil {
			return resp.StatusCode, nil, ttfb, resp.Header.Values("Set-Cookie"), err
		}
		return resp.StatusCode, raw, ttfb, resp.Header.Values("Set-Cookie"), nil
	}

	// Direct → tls-client, preserving the real chrome146 TLS/HTTP2 fingerprint
	req, err := fhttp.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(body))
	if err != nil {
		return 0, nil, 0, nil, err
	}
	applyBrowserFHeaders(req)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := getTLSClient()
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, 0, nil, err
	}
	defer resp.Body.Close()
	raw, ttfb, err := readBodyWithIdle(resp.Body, onLine, sendAt, idle)
	if err != nil {
		return resp.StatusCode, nil, ttfb, resp.Header.Values("Set-Cookie"), err
	}
	return resp.StatusCode, raw, ttfb, resp.Header.Values("Set-Cookie"), nil
}

// readBody reads the entire response body and returns it as-is; when onLine is non-nil it calls
// back once per line read, so the upper layer can forward to the client before upstream finishes
// writing. If onLine returns an error, reading stops and that error is returned as-is (strict_model
// uses it to cut off on a downgrade, rather than waiting in vain for upstream to finish the whole
// generation).
//
// Always scan line by line (rather than taking the io.ReadAll shortcut when onLine==nil), because
// we need **the moment the first line arrives** as TTFB. With ReadAll it only returns after reading
// everything, so the measured "time to first byte" is actually the full time, always equal to the
// total.
//
// start must be the moment **before the request is sent**, passed in by the caller. Taking
// time.Now() inside this function would be wrong: by then client.Do has already returned, the
// response headers and even part of the body have arrived, and the measurement would always be 0.
func readBody(r io.Reader, onLine func(string) error, start time.Time) ([]byte, int64, error) {
	return readBodyActivity(r, onLine, start, nil)
}

// readBodyActivity 同 readBody，但每扫到一行先调一次 onActivity —— 空闲看门狗靠它
// 记"最后一次收到数据的时刻"。onActivity 为 nil 时跟 readBody 完全一样。
func readBodyActivity(r io.Reader, onLine func(string) error, start time.Time, onActivity func()) ([]byte, int64, error) {
	var buf bytes.Buffer
	sc := bufio.NewScanner(io.TeeReader(r, &buf))
	// A single frame can be large (responses of 400,000 bytes seen in testing), so the default 64KB
	// limit is not enough.
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var ttfb int64 = -1
	for sc.Scan() {
		if onActivity != nil {
			onActivity()
		}
		if ttfb < 0 {
			ttfb = time.Since(start).Milliseconds()
		}
		if onLine != nil {
			if err := onLine(sc.Text()); err != nil {
				return buf.Bytes(), ttfb, err
			}
		}
	}
	if ttfb < 0 {
		ttfb = time.Since(start).Milliseconds()
	}
	if err := sc.Err(); err != nil {
		return buf.Bytes(), ttfb, err
	}
	return buf.Bytes(), ttfb, nil
}

// readBodyWithIdle 在 readBody 外面套一个空闲超时看门狗（#81）。
//
// 为什么要：总超时（request_timeout_sec）是整条请求的 deadline。上游"首字节 2 秒就到、
// 之后 200 多秒一个 chunk 都不来"这种挂法落在它射程之外——首字节一到，整体 deadline
// 还远着，请求就那么挂着，客户端只能等到自己超时（#81 实测 254 秒、输出 0）。空闲看门狗
// 盯的是帧与帧之间隔了多久，超过 idle 就 Close 掉 body 打断阻塞的读取。
//
// 掐断后报 errIdleTimeout（瞬时错误、无条件重试）：空闲多半是上游抖动，重发通常就拿到
// 内容，跟空响应 1155 同一套路。idle<=0 时不装看门狗，退回普通 readBody。
//
// 只给老协议（StreamGenerate）用：新协议 processSession 的下行长轮询本来就约 60 秒空闲
// 一次、靠 AID 重连，空闲是正常的，装了会误杀。
func readBodyWithIdle(body io.ReadCloser, onLine func(string) error, start time.Time, idle time.Duration) ([]byte, int64, error) {
	if idle <= 0 {
		return readBody(body, onLine, start)
	}
	var mu sync.Mutex
	last := time.Now()
	fired := false
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := idle / 4
		if tick > time.Second {
			tick = time.Second
		}
		if tick < 50*time.Millisecond {
			tick = 50 * time.Millisecond
		}
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				mu.Lock()
				idleFor := now.Sub(last)
				mu.Unlock()
				if idleFor >= idle {
					mu.Lock()
					fired = true
					mu.Unlock()
					body.Close() // 打断阻塞在 Read 上的 Scan
					return
				}
			}
		}
	}()
	raw, ttfb, err := readBodyActivity(body, onLine, start, func() {
		mu.Lock()
		last = time.Now()
		mu.Unlock()
	})
	close(stop)
	<-done
	mu.Lock()
	f := fired
	mu.Unlock()
	if f {
		// 看门狗 Close 导致的读错误（"use of closed connection"之类）对上层没意义，
		// 统一报成空闲超时。
		return raw, ttfb, errIdleTimeout
	}
	return raw, ttfb, err
}

// reasoningInLine 从单个 wrb.fr 行里取出思考链。
//
// Its location is inner[4][0][37][0][0], two levels deeper than the body (inner[4][0][1][0]).
// Only 3.1 Pro produces it; 3.6 Flash / Flash-Lite are always empty.
//
// Timing (tested on a river-crossing puzzle): the thinking chain accumulates to 660 characters over
// the first 5 frames while the body is still empty; from the 6th frame the body starts growing and
// the thinking chain freezes and no longer changes. Both are **cumulative full text**, not
// increments, so the streaming side can directly reuse deltaTracker's prefix diff.
func reasoningInLine(line string) string {
	if !strings.Contains(line, `"wrb.fr"`) || len(line) < 200 {
		return ""
	}
	var arr []interface{}
	if err := json.Unmarshal([]byte(line), &arr); err != nil || len(arr) == 0 {
		return ""
	}
	first, ok := arr[0].([]interface{})
	if !ok || len(first) < 3 {
		return ""
	}
	innerStr, ok := first[2].(string)
	if !ok || len(innerStr) < 50 {
		return ""
	}
	var inner []interface{}
	if err := json.Unmarshal([]byte(innerStr), &inner); err != nil || len(inner) <= 4 {
		return ""
	}
	parts, ok := inner[4].([]interface{})
	if !ok || len(parts) == 0 {
		return ""
	}
	p0, ok := parts[0].([]interface{})
	if !ok || len(p0) <= 37 {
		return ""
	}
	lvl1, ok := p0[37].([]interface{})
	if !ok || len(lvl1) == 0 {
		return ""
	}
	lvl2, ok := lvl1[0].([]interface{})
	if !ok || len(lvl2) == 0 {
		return ""
	}
	s, _ := lvl2[0].(string)
	return s
}

// extractReasoning takes the longest thinking chain in the whole response.
// Longest rather than last: after the thinking chain freezes, later frames may be missing or
// truncated at that position.
//
// Must go through cleanGeminiText just like extractResponseText: the streaming side's deltaTracker
// pushes cleaned text, and without cleaning here the two prefixes do not match, so the final
// flush would resend the entire thinking chain (in testing the block order becomes R→C→R).
func extractReasoning(raw string) string {
	best := ""
	for _, line := range strings.Split(raw, "\n") {
		if r := reasoningInLine(line); len(r) > len(best) {
			best = r
		}
	}
	return cleanGeminiText(best)
}

// textsInLine extracts candidate reply texts from a single wrb.fr line.
// Each upstream frame carries the **cumulative full text**, not an increment, so when forwarding in
// streaming mode you must do the prefix diff yourself.
func textsInLine(line string) []string {
	if !strings.Contains(line, `"wrb.fr"`) || len(line) < 200 {
		return nil
	}
	var arr []interface{}
	if err := json.Unmarshal([]byte(line), &arr); err != nil || len(arr) == 0 {
		return nil
	}
	first, ok := arr[0].([]interface{})
	if !ok || len(first) < 3 {
		return nil
	}
	innerStr, ok := first[2].(string)
	if !ok || len(innerStr) < 50 {
		return nil
	}
	var inner []interface{}
	if err := json.Unmarshal([]byte(innerStr), &inner); err != nil || len(inner) <= 4 {
		return nil
	}
	parts, ok := inner[4].([]interface{})
	if !ok {
		return nil
	}
	var texts []string
	for _, p := range parts {
		pl, ok := p.([]interface{})
		if !ok || len(pl) < 2 {
			continue
		}
		tl, ok := pl[1].([]interface{})
		if !ok {
			continue
		}
		for _, t := range tl {
			if s, ok := t.(string); ok && s != "" {
				texts = append(texts, s)
			}
		}
	}
	return texts
}

// errUpstreamFailureReply is the upstream "failure reply": HTTP 200 with a body, but the body is a
// fixed sentence like "I seem to be encountering an error" / "Sorry, something went wrong", not a
// real model answer (#68).
var errUpstreamFailureReply = errors.New("upstream returned a failure reply (inner[31] set)")

// errUpstreamTimeout marks the new-protocol (processSession) timeout that waits out
// request_timeout_sec; the old protocol's timeout is reported by the http client and recognized via
// net.Error.Timeout() (see isUpstreamTimeout).
var errUpstreamTimeout = errors.New("upstream timeout")

// errIdleTimeout 标记上游开流后长时间不来 chunk、被空闲看门狗掐断（#81，见 readBodyWithIdle）。
// 故意不让 isUpstreamTimeout 认它：空闲是瞬时抖动（跟空响应 1155 同类，重发通常就好），
// 要无条件重试，而不是被 retry_on_timeout=关 一起挡掉（那是给"等满总超时多半还超时"用的）。
var errIdleTimeout = errors.New("upstream idle timeout (no chunk within stream_idle_timeout_sec)")

// isUpstreamTimeout 判断这次失败是不是上游超时（等满 request_timeout_sec 没收完）。
// 两种 http 客户端（stdlib、tls-client 的 fhttp）超时都返回 Timeout()=true 的错误，
// 连接建立超时也算在内：同一次重试仍走同一个出口，重发多半照样超时。
func isUpstreamTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errUpstreamTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// retryAfterTimeout reports whether to resend after a timeout (retry_on_timeout, #70). When upstream
// waits out request_timeout_sec without finishing, resending usually times out again; turning it
// off saves several rounds of waiting and errors out sooner.
func retryAfterTimeout(err error) bool {
	return rtCfg().RetryOnTimeout || !isUpstreamTimeout(err)
}

// failureReplyInLine reports whether this frame is an upstream failure reply.
//
// The criterion is inner[31] being truthy (true in the old protocol, 1 in the new-protocol JSPB).
// Tested (2026-11-05, anonymous + Ultra accounts, both protocols): 6/6 failure replies carry it,
// while 36 normal answers and 3 content-policy refusals ("I cannot …") do not. Not matched by text:
// there are at least 4 wordings, varying by language. This bit is present on the first content
// frame, so streaming can intercept it before emitting to the client.
func failureReplyInLine(line string) bool {
	if !strings.Contains(line, `"wrb.fr"`) || len(line) < 200 {
		return false
	}
	var arr []interface{}
	if err := json.Unmarshal([]byte(line), &arr); err != nil || len(arr) == 0 {
		return false
	}
	first, ok := arr[0].([]interface{})
	if !ok || len(first) < 3 {
		return false
	}
	innerStr, ok := first[2].(string)
	if !ok || len(innerStr) < 50 {
		return false
	}
	var inner []interface{}
	if err := json.Unmarshal([]byte(innerStr), &inner); err != nil || len(inner) <= 31 {
		return false
	}
	switch v := inner[31].(type) {
	case bool:
		return v
	case float64:
		return v != 0
	}
	return false
}

func hasFailureReply(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		if failureReplyInLine(line) {
			return true
		}
	}
	return false
}

// videoAccepted reports whether a video StreamGenerate response shows the job was
// queued upstream (a conversation was created), even without a text content frame.
func videoAccepted(tool int, raw string) bool {
	return tool == toolVideo && extractConversationID(raw) != ""
}

// hasContentFrame reports whether the response actually has a content frame.
//
// Deliberately does not reuse extractResponseText: that one first cleanGeminiText's away code
// artifacts, so a reply that is purely a code artifact looks empty to it, even though upstream
// clearly produced content normally. Here we only ask "is there a frame", judging whether the round
// trip succeeded, not whether the content is usable.
func hasContentFrame(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		if len(textsInLine(line)) > 0 || reasoningInLine(line) != "" {
			return true
		}
	}
	return false
}

// extractResponseText parses StreamGenerate's wrb.fr stream and returns the
// last non-empty text chunk (matches Python extract_response_text behavior).
func extractResponseText(raw string) string {
	var texts []string
	for _, line := range strings.Split(raw, "\n") {
		texts = append(texts, renderedTextsInLine(line, true)...)
	}
	for i := len(texts) - 1; i >= 0; i-- {
		if strings.TrimSpace(texts[i]) != "" {
			cleaned := cleanGeminiText(texts[i])
			if cleaned == "" {
				// The whole reply is a code-execution artifact (asking math/arithmetic makes the model
				// run code directly), stripped empty by cleaning. Do not return empty -- then
				// callGemini treats it as "no content frame" and reports 502, and the user sees a
				// failed call. Fallback: only remove the ?code_reference/stdout marker, keep the code
				// and result, and give it as a plain code block.
				cleaned = strings.TrimSpace(codeMarkerRe.ReplaceAllString(texts[i], "```$1"))
			}
			return cleaned
		}
	}
	return ""
}

var codeArtifactRe = regexp.MustCompile("(?s)```(?:python|javascript|text)\\?code_(?:reference|stdout)&code_event_index=\\d+\\n.*?```\\n?")

// codeMarkerRe matches only the code artifact's **opening fence marker**
// (```python?code_reference&code_event_index=N), used for the fallback when cleaning leaves it
// empty: downgrade the marker to a plain ```python, keeping the code/result instead of clearing the
// whole thing.
var codeMarkerRe = regexp.MustCompile("```(python|javascript|text)\\?code_(?:reference|stdout)&code_event_index=\\d+")

func cleanGeminiText(text string) string {
	return strings.TrimSpace(stripCiteMarkers(codeArtifactRe.ReplaceAllString(text, "")))
}

// citeMarkerAnyRe 是 citeMarkerRe 去掉行首锚点的版本，在正文里逐处删。
var citeMarkerAnyRe = regexp.MustCompile(`\[cite(?:_start|_end|:[^\]\n]*)\]`)

// stripCiteMarkers 删掉正文里的引用标记 [cite_start] / [cite_end] / [cite: N]（#125）。
// 网页端把它们渲染成来源角标或直接隐藏；读附件、读图的回答里常带，原样转发客户端看到的
// 是裸标记。代码围栏里的不动（那是模型写的代码内容）。
func stripCiteMarkers(text string) string {
	if !strings.Contains(text, "[cite") {
		return text
	}
	lines := strings.Split(text, "\n")
	inFence := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			lines[i] = citeMarkerAnyRe.ReplaceAllString(l, "")
		}
	}
	return strings.Join(lines, "\n")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ProbeResult is the connectivity diagnostic result returned by the admin test endpoint.
type ProbeResult struct {
	OK           bool   `json:"ok"`
	Status       string `json:"status"` // "success" / "blocked_sorry" / "rate_limited" / "upstream_error" / "network_error"
	HTTPCode     int    `json:"http_code"`
	TotalMs      int64  `json:"total_ms"`
	ProxyID      int64  `json:"proxy_id"`
	ProxyName    string `json:"proxy_name"`
	UseDirect    bool   `json:"use_direct"`
	ResponseText string `json:"response_text"` // truncated to 200 chars
	UpstreamSnip string `json:"upstream_snip"` // first 300 chars of the raw upstream response
	Diagnostic   string `json:"diagnostic"`    // human-readable diagnostic note
	Impersonate  string `json:"impersonate"`
}

// probeGemini calls Gemini StreamGenerate directly (bypassing rate limiting) and returns a detailed
// diagnostic. Does not write the db and does not consume a rate-limit slot.
func probeGemini(prompt, proxyURL string) ProbeResult {
	res := ProbeResult{Impersonate: rtCfg().Impersonate}

	inner := make([]interface{}, innerSlots)
	inner[0] = []interface{}{prompt, 0, nil, nil, nil, nil, 0}
	inner[1] = []interface{}{"en"}
	inner[2] = []interface{}{"", "", "", nil, nil, nil, nil, nil, nil, ""}
	inner[6] = []interface{}{0}
	inner[7] = 1
	inner[10] = 1
	inner[11] = 0
	inner[17] = []interface{}{[]interface{}{0}}
	inner[18] = 0
	inner[27] = 1
	inner[30] = []interface{}{4}
	// In the captures the browser sends [1] in all three scenarios (with cookie / without cookie /
	// extended thinking). We originally wrote [2], a value copied in early days and since disproven
	// at the protocol level. The meaning is still unknown; anonymous accepts both values, but there
	// is no reason to keep deviating from the browser.
	inner[41] = []interface{}{1}
	inner[53] = 0
	inner[59] = uuid.NewString()
	inner[61] = []interface{}{}
	inner[68] = 1
	probeModel := Models["gemini-3.6-flash"]
	inner[79] = probeModel.Mode

	innerJSON, _ := json.Marshal(inner)
	outer := []interface{}{nil, string(innerJSON)}
	outerJSON, _ := json.Marshal(outer)
	form := url.Values{}
	form.Set("f.req", string(outerJSON))
	body := form.Encode()

	reqid := time.Now().Unix() % 1000000
	endpoint := fmt.Sprintf(
		"https://gemini.google.com/_/BardChatUi/data/assistant.lamda.BardFrontendService/StreamGenerate?bl=%s&hl=en&_reqid=%d&rt=c",
		currentBL(proxyURL), reqid,
	)

	// probe is an out-of-band check and does not write back cookie health: its failure reasons are
	// unrelated to the cookie. But at must be carried -- otherwise, after a cookie is attached, the
	// connectivity probe would keep reporting 400 and falsely report a fault.
	cookieStr, sapisid := loadCookie()
	if tok, e := getXSRF(cookieStr, 0, proxyURL); e == nil && tok != "" {
		form.Set("at", tok)
		body = form.Encode()
	}
	headers := buildGeminiHeaders(cookieStr, sapisid, probeModel.HexID)

	// Reuse the main flow's client-selection rule: with a proxy use stdlib, without a proxy use
	// tls-client. But probe needs to see the 302's Location header, so it sends directly here instead
	// of using doGeminiRequest.
	var statusCode int
	var raw []byte
	var locHeader string
	var err error

	if proxyURL != "" {
		req, e := http.NewRequest("POST", endpoint, strings.NewReader(body))
		if e != nil {
			res.Status = "network_error"
			res.Diagnostic = "failed to build request: " + e.Error()
			return res
		}
		applyChromeHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		client := getStdlibClient(proxyURL)
		resp, e := client.Do(req)
		if e != nil {
			res.Status = "network_error"
			res.Diagnostic = "network-layer error (DNS/TCP/TLS failure): " + e.Error()
			return res
		}
		defer resp.Body.Close()
		statusCode = resp.StatusCode
		locHeader = resp.Header.Get("Location")
		raw, err = io.ReadAll(resp.Body)
	} else {
		req, e := fhttp.NewRequest("POST", endpoint, strings.NewReader(body))
		if e != nil {
			res.Status = "network_error"
			res.Diagnostic = "failed to build request: " + e.Error()
			return res
		}
		applyBrowserFHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		client := getTLSClient()
		resp, e := client.Do(req)
		if e != nil {
			res.Status = "network_error"
			res.Diagnostic = "network-layer error (DNS/TCP/TLS failure): " + e.Error()
			return res
		}
		defer resp.Body.Close()
		statusCode = resp.StatusCode
		locHeader = resp.Header.Get("Location")
		raw, err = io.ReadAll(resp.Body)
	}
	_ = err
	res.HTTPCode = statusCode
	res.UpstreamSnip = truncate(string(raw), 300)

	switch {
	case statusCode == 302:
		res.Status = "blocked_sorry"
		res.Diagnostic = "IP flagged by Google's abuse controls (redirected to sorry/index). " +
			"Usually clears in 6-24 hours, or recovers immediately with a different VPN/proxy IP. Location: " + truncate(locHeader, 200)
		return res
	case statusCode == 429:
		res.Status = "rate_limited"
		res.Diagnostic = "Google returned 429 rate-limiting directly. Also an IP-reputation issue, but a different abuse-control branch (plain SDK path)."
		return res
	case statusCode != 200:
		res.Status = "upstream_error"
		res.Diagnostic = fmt.Sprintf("upstream returned non-200 (HTTP %d), possibly a protocol change or transient failure.", statusCode)
		return res
	}

	text := extractResponseText(string(raw))
	if text == "" {
		res.Status = "upstream_error"
		res.Diagnostic = "upstream 200 but only an end frame, no content frame, usually the request was rejected server-side" +
			" (e.g. an unaccepted conversation id or tool toggle), not a frame-format change."
		return res
	}

	res.OK = true
	res.Status = "success"
	res.ResponseText = truncate(text, 200)
	res.Diagnostic = "call succeeded. See the fields above for latency / content."
	return res
}
