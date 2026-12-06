# Changelog

This project follows [Semantic Versioning](https://semver.org/).

## 4.42.0

### Added

- **HTTP Dump survives restarts.** Captures are persisted in the new `http_dumps` DB
  table, loaded into the ring on startup, and capped at the same 200 entries. IDs continue
  across restarts; **Clear buffer** deletes the persisted rows. The API list response now
  reports `persisted`. Restarting with a different `--db` starts with an empty dump, and the
  table carries the same sensitivity as the requests table (cookies/prompt text).

## 4.41.0

### Changed

- **Version & updates now points at the fork**, `TrueNix/gemini-web2api-go`, for the
  release check, Repository, Releases, Changelog, Issues and Star links. The original
  author is still credited on the About page.
- **Source updates without downloading a release binary.** `make build` and
  `make update BINARY=/path/to/gemini-web2api-go` rebuild from the current checkout,
  reusing the Go module cache and atomically replacing the binary. The update card shows
  the command alongside the per-platform release links.

## 4.40.0

### Added

- **Full-detail HTTP Dump exports.** CSV now includes the captured `headers`, raw
  `body`, form-decoded `body_decoded` (the actual prompt), and the complete `raw`
  request, alongside the metadata and both IP columns. HTML embeds the raw request
  plus a decoded-body block.
- **Default captured body raised to 256 KiB** (was 1 KiB), so normal prompts are no
  longer truncated in the dump or exports. `--debug-http-body` still controls the cap.
- The exit-IP display/filter is labelled **Exit IP** rather than "Egress IP (Google)";
  it is the local NAT or proxy exit address, not Google's address.

## 4.39.0

### Added

- **HTTP Dump exports.** The GUI can download the latest 200 entries as **CSV**, a
  self-contained **HTML** report, or **raw** text. CSV/HTML include both the caller
  (`source_ip`) and the public address Google sees (`egress_ip`); raw exports prefix each
  request with the same metadata without modifying the request block. CSV cells are
  formula-safe and HTML is escaped.

## 4.38.0

### Added

- **Research instrumentation (PR #2).** Per-request telemetry, optional content and
  caller logging, derived signals (`upstream_model_id`, `downgrade`, `refused`),
  `--tls-keylog` wire capture, proxy credentials from `${ENV}` placeholders, and the
  `scripts/` + `docs/SIGNALS.md` / `docs/DETECTION.md` tooling. Content and caller
  logging are on by default for research deployments; both are toggles in Settings.
- **HTTP Dump egress-IP badge.** The table shows the public address Google sees for each
  request (proxy exit or the host's NAT address) as a colour-coded chip, with a **Filter
  egress IP** box for reporting. The value is resolved in the background through the same
  direct/proxy path, cached for 5 minutes, and never added to the HTTP request itself.

## 4.37.0

### Added

- **HTTP Dump: source IP per request.** Each captured request now records the address
  that made the API call (with `X-Forwarded-For` / `X-Real-IP` honoured for display), shown
  as a **Source IP** column and in the detail modal, and exposed as `source_ip` in
  `/admin/api/httpdump`. The admin Chat page forwards its browser address so its requests
  show the real source as well.

## 4.36.0

### Added

- **HTTP Dump: URL-decoded view.** The detail modal now has Raw / URL-decoded tabs.
  Percent escapes in the request line and body are resolved, and `+` is shown as a space
  in form bodies, so `f.req`/`req0___data__` payloads are readable. The stored dump and the
  API stay raw.
- **Custom CA (Burp / mitmproxy).** Settings now accepts a PEM or DER certificate and
  adds it to the system roots for both upstream transports. Cached clients are rebuilt
  automatically, so an intercepting proxy can be trusted without a restart. Includes
  status, removal and an admin API (`GET/POST/DELETE /admin/api/ca`).
- **Chat page with model selection.** A new admin page sends prompts through the local
  `/v1/chat/completions` endpoint, streams replies, keeps the conversation for follow-ups
  and exposes the available models. The API key stays server-side; the browser only talks
  to the admin endpoint (`POST /admin/api/chat`).
- English docs: `docs/ADMIN_CHAT_AND_CA.md`, and the URL-decoded view is covered in
  `docs/DEBUG_HTTP.md`.

## 4.35.0

### Added

- **HTTP request dump / inspection.** Every upstream request (method, full URL, all
  headers, optional body preview) is captured on both transports (direct tls-client and
  proxied stdlib), kept in a 200-entry in-memory ring, and shown in the new **HTTP Dump**
  admin page. Entries can be viewed and copied as raw text; the page also has copy-all,
  clear buffer, auto-refresh and a live capture toggle. New API:
  `GET/DELETE /admin/api/httpdump` (list/detail/copy-all/clear). New flags:
  `--debug-http`, `--debug-http-file`, `--debug-http-secrets`, `--debug-http-body`.
  Capture is on by default; Cookie/Authorization values are redacted unless
  `--debug-http-secrets` is passed.
- English documentation for the feature: `docs/DEBUG_HTTP.md` and the
  "Debugging upstream requests" section in `README_EN.md`.

## 4.34.1

### 修复

- **回复里漏出 `[cite: N]` / `[cite_start]` / `[cite_end]` 标记（#125，感谢 @ai-obsessed）**：读附件、读图的回答里上游会插
  网页端的引用标记，以前原样转给客户端。现在代码块外的这类标记都删掉，流式输出也不会因此丢字或错位。
- **`<Steps>` 步骤卡片显示成裸标签（#126，感谢 @ai-obsessed）**：上游的步骤卡片有时写成 `<Steps>`，现在跟 `<Sequence>`
  一样渲染成带序号的步骤。
- **登录号多轮续接没带回复 id（#127，感谢 @ai-obsessed）**：开着 `multi_turn` 时，续接请求里本该带上一轮的回复 id（`rc_…`），
  以前一直取不到、发的是空值。现在能正确取到，登录号实测两轮续接正常。

## 4.34.0

### 新增

- **原生文件附件（#116，感谢 @weypro）**：Chat Completions 的 `file`、Responses 的 `input_file`、Gemini 格式的 `inlineData`
  都能传文档（PDF、Word、Excel、PowerPoint）、文本 / 代码、压缩包和音频，原样上传给 Gemini，不在本地提取或转码。
  需要登录账号。每个请求最多 10 个附件、解码后合计 50 MiB；请求体超过 80 MiB 回 413。
- **`strict_model` 降级时按账号额度冷却**：被降级后会查一次账号用量（网页 /usage 用的接口），额度确实用完的冷却到
  额度重置时间 + 1 分钟，不再一律冷却 `strict_model_cooldown_min`。额度没用完或查不到时仍按固定时长。思路来自 #100，
  感谢 @Shakya47。

### 修复

- **付费号的 4 Hydrogen 偶发挂起（思路来自 #118，感谢 @nerimoe）**：付费号上 Hydrogen 和 Auto 的普通档请求时不时挂到超时。
  现在付费号（按账号档位判断）请求这两种时补发 4.33.1 给 Neon 加的那个参数，同号交替实测改后 20/20、5-12 秒返回。
  思考档、免费号、匿名不补：思考档不补也不挂、补了会丢 High；免费号本来就正常。
- **开着 `temporary_chat` 时视频、音乐生成成功却取不回（#102）**：临时对话的会话查不到历史，而视频和音乐的文件只能从
  历史里取，于是一直报「hNvQHb 里没等到可下载的产物链接」。现在这两种请求不走临时对话，取回文件后自动删掉会话，
  仍然不留会话。同号交替实测：音乐走临时对话 0/3、不走 3/3。
- **生图被上游拒绝时返回 502（#107）**：Gemini 拒绝生图时回的是一句话（如「I can't generate …」），没有图，以前被当成
  下载失败返回 502、原话丢掉，还先空等 12 秒。现在原样返回这句话（200）；真的出了图却取不回时仍然 502。
- **流式输出偶尔只拿到开头一小段（#111，感谢 @MichaelZiYan）**：上游写到 URL 时会先把半截包成链接、下一帧再改写，
  之后的增量全被丢弃，客户端照常收到 stop。现在帧尾未写完的 URL 先扣住，写完再发。
- **工具调用 JSON 写坏时整轮 502（#121，感谢 @evangelineak、@aron-intframe）**：长上下文转附件后插进来的 `[cite: …]`
  标记、参数里的裸换行、`\'` `\$` 这类非法转义，都会让调用解析失败。现在严格解析失败后修一遍再解析，本来合法的
  JSON 不受影响；还是解析不了时，报错里写明围栏长度和 JSON 出错位置，面板单独归为 `bad_tool_output`。
- **工具调用参数里嵌了代码块时被截断（思路来自 #97，感谢 @georgelichen）**：参数里带 ```` ```mermaid ```` 之类的代码块、
  JSON 又写坏时，会截在内层代码块上，后半截漏成正文。现在按第一个能解析的位置切；没闭合的调用不再原样留在正文里。
- **Chrome 扩展漏同步非 Secure 的 `SID` / `HSID` / `APISID`（#120，感谢 @Koredake）**。

### 改进

- **XSRF token 提前在后台刷新（思路来自 #112，感谢 @MichaelZiYan）**：缓存满 15 分钟后，请求照常用旧 token，同时后台
  换新，不再到期时让一个请求多等 0.6-1.2 秒。
- **工具定义按紧凑 JSON 写进提示词（来自 #109，感谢 @q514168795）**：工具多时提示词更短，更不容易超过
  `max_prompt_bytes` 被转成附件。

## 4.33.1

### 修复

- **付费号请求 4 Neon 经常挂起**：付费号上网页会带一个按问题现算的校验 token，我们发不了，Neon 请求大多挂到超时。
  现在登录态请求 Neon 时多发一个请求参数（跟 4 Carbon 已经在用的同一个）绕过去。同号同时段交替实测：改后 8/8 成功、
  每次 11 秒内返回；改前 8 次里挂了 3 次。**代价：`gemini-4-neon-thinking` 目前只能拿到普通档、没有 High**，跟
  `gemini-4-argon-thinking` 一样。
- **开了 `multi_turn` 时 4 Carbon / 4 Neon 照样挂**：多轮续接的请求漏了上面那组参数，现在跟单轮一致。
- **4 Carbon / 4 Neon 开着临时对话也会在账号里留会话**：上面那个参数会让临时对话失效。现在这种情况下自动删掉这条会话，
  只要开了 `temporary_chat` 或 `auto_delete_conversation` 其中一个就会删。
- **匿名请求拿到的模型跟名字对不上**：匿名时同一个模型编号拿到的模型跟登录态不同，`gemini-3.6-flash` 匿名实际拿到
  3.5 Flash-Lite、`gemini-3.5-flash-lite` 匿名反而拿到 4 Hydrogen。现在匿名请求改发匿名下对应的编号：`gemini-3.6-flash`
  走网页的 Auto（按问题在 4 Hydrogen 和 3.5 Flash-Lite 之间挑），`gemini-3.5-flash-lite` 固定 3.5 Flash-Lite。
  `gemini-4-hydrogen` 仍然要登录。匿名多轮续接同样生效。

## 4.33.0

### 新增

- **浏览器扩展自动同步 cookie**（`extension/`，Firefox / Chrome / Edge）。每隔几分钟把浏览器里当前的 gemini.google.com
  cookie 推到服务端，`__Secure-1PSIDTS` 等关键项一变化 30 秒内再推一次；同一浏览器登了多个号时按账号序号分别同步。
  安装见 `extension/README.md`。
- **`POST /admin/api/cookies/sync`（#99，感谢 @wizd）**：按 `SAPISID + __Secure-1PSID` 加账号序号找到账号更新，找不到就新建；
  更新时清失败计数，被自动停用的号重新启用。
- **导入 Cookie 改成粘贴框（#99）**：认 Cookie-Editor / EditThisCookie 导出的 JSON 数组、Playwright `storageState`
  （按 domain 只留发往 gemini.google.com 的项）、`k=v` 整串和「复制为 cURL」整条命令（含 Windows 的 cmd 版），实时预览识别结果。
- **面板「系统日志」页（#95，感谢 @Shakya47）**：内存环形缓冲里的最近日志，可按级别筛选、复制；接口 `GET /admin/api/logs`。

### 修复

- **多轮续接取 XSRF 失败时不换号（#106）**：失效账号每次都被选中、请求间歇性 502，失败也不记到账号上。现在记一次鉴权失败
  （连续 3 次自动停用）并换下一个号。
- **保活返回 401/403 时不计入账号健康（#106）**：现在保活被拒时检测一次登录态，确实失效的计入失败，面板上不再一直显示正常。
- **文本模型被上游切去生图时判成降级（#105）**：`strict_model` 把 Nano Banana 出图当成降级重试，产生重复图片、最后返回 429。
  现在回报生图 / 音乐后端时不算降级，图片照常附在回复里返回。
- **端口被占时仍打印 Listening（#101）**：现在先绑定端口再打印，`Listening` 行可以当作就绪信号；端口显示实际绑定的端口。
- **系统日志级别把字节数、账号编号当成状态码**（如「1500 字节」「账号 #401」被标成 ERROR），`tail` 超过容量时退回 100。

### 文档

- 故障排查补了一条：开着代理软件 TUN 模式时 Go 自带的 DNS 解析会绕开代理，设 `GODEBUG=netdns=cgo` 改走系统解析（#96）。

## 4.32.0

### 新增

- **账号严格绑定出口（`strict_proxy_binding`，#80 #82）**，默认关。每个号第一次用到哪个代理就绑定哪个；原来绑定的代理
  满了（并发 / RPM / RPH）或在熔断冷却时，会换到别的出口并改绑，同一个号就在几个 IP 之间来回跳。打开后改成换号、不换出口，
  号都出不去就返回 429。代理被删除或手动禁用时仍会重新绑定。多轮续接、检测、视频配额都遵守同一规则。
- **面板可手动指定账号绑定的出口（#80）**。Cookie 池「编辑」里多了「绑定出口」下拉框（配了代理池时显示），可以选「自动」清掉绑定。
- **`multi_turn` 下 Responses 的工具调用也能续接（#93，感谢 @georgelichen）**。按最长的已知历史前缀续接，发送前缀之后的
  全部新增消息（例如工具结果加两条用户消息），不再只发最后一条。续接状态按模型、工具配置和调用方（API key、
  `prompt_cache_key`、`user`）隔离。

### 修复

- **`/v1/responses` 里单独出现的 `function_call` 条目被当成空的用户消息（#93）**。Codex 这类客户端按条目回放工具调用时，
  模型看到的是一条空消息；工具结果也没带上工具名。现在还原成带调用 ID 和参数的 assistant 工具调用。
- **不走代理直连时，请求头里 User-Agent 是 `Go-http-client/2.0`（#87，感谢 @Murat-1001）**，跟 Chrome 的 TLS 握手对不上。
  现在直连和代理两条路发的浏览器请求头一致。同时：
  - `Sec-Fetch-Site` 按目标地址判断（gemini 本站 `same-origin`，其它 google.com 子域 `same-site`，图片下载、上传、外部图片
    `cross-site`），原来一律 `same-origin`。
  - UA 和 `Sec-CH-UA` 的 Chrome 版本跟 TLS 指纹实际用的版本走：`impersonate` 设 `chrome_133` 就报 133，不支持的名字
    （如 `chrome_157`）握手落到 146，请求头也报 146。原来一律写 146。
  - 匿名多轮拿会话时请求 `/app` 改用打开网页的请求头，跟取 XSRF 那次一致。
- **视频任务接口的数据竞争**。创建、续写、查询视频任务时序列化任务没加锁，后台同时在改它的状态；`go test -race` 能复现，已修。

## 4.31.1

2026-11-20 前后起，**gemini.google.com 要求 cookie 里带 `OSID`**，缺了打开 Gemini 就被 302 到 Google 登录页
（`accounts.google.com/ServiceLogin?...&osid=1`），所有登录号同时失效、换号换代理都一样（#90）。实测同一份
Firefox 导出的 cookie：带 `OSID` 回 200 且有登录态，只去掉 `OSID` 就 302；`__Secure-OSID` 不是必需。

**升级后请检查 Cookie 池**：标了「缺 OSID」的账号要在已登录的 gemini.google.com 页面重新导出（F12 → 网络 →
任一发往 gemini.google.com 的请求 → 复制为 cURL，取 `Cookie:` 那一整行）。在 google.com 页面导出、或者只抄
面板逐项模式那七项，都会漏掉 `OSID`。

### 修复

- **面板逐项模式加上 `OSID`**；列表里缺它的账号标「缺 OSID」，关键项从 9 项变成 10 项。
- **导入缺 `OSID` 的 cookie 会先弹窗提醒**（可以「仍然导入」，不硬拦），日志里也记一条。
- **「检测」和请求报错直接点名缺 `OSID`**：跳登录页且 cookie 里没有 `OSID` 时，不再只说「被重定向到登录页」。
- 两份 README 的 cookie 导出说明改成推荐整串复制、必需项加 `OSID`，故障排查加一行。

## 4.31.0

上游把 3.1 Pro 的位置换成了新模型 **4 Neon**（网页上描述是「Deeper analysis」）。2026-11-19 付费号的模型选择器是
Auto（3.5 Flash-Lite）/ 4 Hydrogen / 4 Neon / 4 Carbon。

### 新增

- **`gemini-4-neon` / `gemini-4-neon-thinking`（#84）**。要付费 / Ultra 号的 cookie。实测普通档回报 `4 Neon`，思考版回报
  `4 Neon High` 并带 `reasoning_content`。Neon 不是 Argon 的继任者：Argon 改名成了 Carbon，`gemini-4-argon` 仍落到 4 Carbon。
- **`request_timeout_sec` 上限从 600 提到 1200 秒（#83）**。总超时不会被持续输出重置，Carbon 长思考 + 长输出能跑过 600 秒。
  卡住不出字的请求由 4.30.0 的 `stream_idle_timeout_sec` 掐断，放宽上限不会让它们白等。

### 修复

- **`gemini-3.1-pro` / `-thinking` 恢复可用，现在是 `gemini-4-neon` 的旧名称**。4.29.0 把它们当成已下线、直接返回 400，
  当时付费号请求 3.1 Pro 被换成 3.5 Flash-Lite、清单里也还没有 Neon；现在同一个位置上是 4 Neon，继续拦等于把 Neon 拦在门外。
  开着 `strict_model` 时 `3.1 Pro` 和 `4 Neon` 两个回报名互认。
- 文档更正：免费号请求 `gemini-4-carbon` 现在拿到的是 4 Hydrogen，不再是 3.5 Flash-Lite。

## 4.30.0

### 新增

- **流式空闲超时 `stream_idle_timeout_sec`（#81）**。上游开流后连续这么多秒一个 chunk 都不来，就掐断当瞬时错误重试。
  「上游超时」（`request_timeout_sec`）是整条请求的总时限，管不到「首字节两秒就到、之后两三分钟一个字不来」这种挂法——
  报告里实测这样挂了 254 秒、输出 0。新开关专补这个缺口：卡住的请求几十秒就换一次，而不是干等到总超时。掐断后无条件重试
  （跟空响应重发一个路子，不受「超时后重试」开关影响），所以它触发时首字节其实已经来过、出口是通的，不计进代理健康度。
  只老协议（StreamGenerate）生效——新协议 processSession 的下行长轮询本就约 60 秒空闲一次，装了会误杀。0=关（默认），建议 60。
  这是 #72（4.28.1 修的「零输出返 200」）在流式下的残留：非流式早已报错，流式一旦开了流（保活或首帧）状态码就锁 200，
  这版靠「早掐早重试」在还没吐内容时换一次拿到真结果。

## 4.29.0

In 2026-11 the upstream Gemini web app reshuffled its models, and this release follows suit. Measured: a paid account's model picker now lists only 3.5 Flash-Lite / 4 Hydrogen /
4 Carbon; a signed-in account (free accounts too) requesting the Flash route reports 4 Hydrogen; an anonymous request on the Flash route reports 3.5 Flash-Lite.

### Added

- **`gemini-4-hydrogen` / `gemini-4-hydrogen-thinking` (#74, #77, PR #76, @georgelichen)**. Same route as the former 3.8 Flash;
  upstream renamed it in place. **Free accounts work too**, only the free-account thinking variant has no High tier.
- **`gemini-4-carbon`**: upstream renamed 4 Argon to 4 Carbon; `gemini-4-argon` and its thinking variant still work, on the same route.

### Fixed

- **4 Carbon / 4 Argon requests hanging until timeout (PR #71, @plxzy)**. The request now includes several parameters the browser sends; one of them is what matters —
  on an Ultra account, measured 15/15 success with it and only 9/27 without. **Cost**: this parameter disables the thinking tier, so `gemini-4-argon-thinking` now answers at the
  normal tier. Not hanging comes first; a way to have both is still being worked on.
- **With `strict_model` on, every Argon and 3.6 Flash request was judged a downgrade**. After the upstream rename they report `4 Carbon` / `4 Hydrogen`,
  so now the pre- and post-rename names accept each other. An anonymous `gemini-3.6-flash` request gets 3.5 Flash-Lite, which is still judged a downgrade with `strict_model` on.

### Changed

- **`gemini-3.1-pro` / `gemini-3.1-pro-thinking` retired**. Upstream no longer offers 3.1 Pro: a free account's request hangs until timeout, a paid account's is switched to
  3.5 Flash-Lite. These are no longer sent upstream; they return a 400 explaining the reason and the alternatives (`gemini-4-hydrogen` / `gemini-4-carbon`) and no longer appear in
  the model list. If the default model was set to 3.1 Pro, it is switched to `gemini-3.6-flash` at startup with a log line; the rest of the settings stored in the panel are unaffected.
- **What `gemini-3.6-flash` actually gets has changed**: 3.5 Flash-Lite anonymously, 4 Hydrogen with a cookie. The name is unchanged so old configs don't break.
- Both READMEs' model tables rewritten per measurement.

## 4.28.1

### Fixed

- **A reply with only an unparseable tool_call block returned 200 + `content: null` (#72)**. When the model wrote broken tool-call JSON, or omitted the tool name,
  the body after removing that block was empty with no tool call, yet it still returned 200, so the client couldn't tell the request had failed. It now returns an error outright,
  consistent with how multi-turn continuation (`multi_turn`) already handled it.
- **"SIDCC keepalive failed: RotateCookies returned HTTP 429" appearing in the log (#73)**. This is Google rate-limiting the SIDCC keepalive;
  in the same round `__Secure-1PSIDTS` is still rotated as usual, and the account is fine. On a 429 it now pauses that account's SIDCC keepalive for the time the response gives (600 seconds in #73),
  and the log becomes a single line "rate-limited, no requests for N seconds" instead of reporting a failure every round.
- **When the new protocol (`web_channel`) connection failed, the error carried the full request URL**. The handshake URL contains the `SAPISIDHASH` authorization header and the API key,
  which would land in the log, the request record, and the error returned to the client. The error now keeps only the path, with the query string replaced by `<redacted>`.

## 4.28.0

### Added

- **"Retry after timeout" switch (`retry_on_timeout`, #70)**. When the upstream timeout elapses without the response finishing, it used to resend up to the retry count,
  so one request could wait at worst "timeout × retry attempts", which drags out to tens of minutes with very long input or on Argon. With it off, a timeout errors immediately; other failures are retried as usual.
  On by default, matching previous behavior.
- **Stream keepalive (`stream_keepalive_sec`, #70)**. While a streaming request waits for the upstream to produce tokens, a keepalive is sent after this many consecutive seconds of writing nothing,
  so an intermediate layer in front (nginx / Cloudflare / newapi) doesn't answer 504 on an idle connection. Default 0 (off), 15 recommended. Cost: once the stream is open, a later failure can only be reported
  inside the stream, with no 502/429 status code; requests that fail within seconds are unaffected. It does nothing for non-streaming requests.

### Fixed

- **The new `google-genai` SDK calling 404**. With a custom `base_url`, 3.x requests `/v1/models/{model}:generateContent`
  by default instead of `/v1beta`; both paths are now supported, and the README examples don't need to change.

## 4.27.1

### Fixed

- **Occasionally the answer was a fixed error phrase (#68)**. Upstream sometimes returns HTTP 200 with a body that is a canned sentence like "I seem to be encountering an error…",
  "Sorry, something went wrong…" or "I'm just a language model…", which used to be returned as a normal answer. This is a transient upstream failure,
  unrelated to the account, model, or old/new protocol; it is now detected and retried automatically, and in streaming it is caught before any token is emitted. Multi-turn continuation (`multi_turn`) is handled the same way.
- **Tool-call arguments becoming `null` (#69)**. When the model omitted `arguments`, put the parameters in `parameters` / `input` or flattened them at the top level,
  or wrote the parameters as a JSON string, it used to emit `"arguments": "null"` (the client errors "must be a JSON object" and aborts),
  or the whole call was dropped leaving only the body. Arguments are now always normalized into a JSON object, defaulting to `{}` when none can be found; a call with no tool name is no longer emitted.
  `functionCall.args` in the `/v1beta` native API is fixed along with it.
- **Answers with `<ElicitationsGroup>`, `<Sequence>`, `<Carousel>` and other tags mixed in**. Upstream recently started writing the web app's
  card components directly into the body, both anonymously and signed-in. These are now converted to Markdown: step cards become numbered sub-headings, video carousels become lists of video links,
  checklists become task lists, and follow-up suggestions become lists. Streaming is handled the same way, and tags inside code blocks are left alone.
- **An unopenable extra line `http://googleusercontent.com/image_generation_content/0_N` in image-generation replies**. This is the web page's image placeholder,
  now removed; the image is still attached at the end as before.

## 4.27.0

### Added

- **"Account index" for multiple signed-in accounts (#59)**. When several Google accounts are signed in to one browser, the exported cookie string can act as any of them,
  and which one is used is decided by the request URL; previously it always landed on the default account, so if the subscription was on another account paid models were silently downgraded to 3.5 Flash-Lite
  while "check" still said valid. Now each entry in the cookie pool can carry an "account index" (`/u/1/` in that account's Gemini address bar means 1),
  and conversations, image viewing, long-text attachment uploads, image/music/video artifact downloads, and conversation list/delete all land on that account. The same cookie string can be imported several times
  with its own index each time, acting as several accounts. The admin API `POST/PATCH /admin/api/cookies` gains an `authuser` field.
- **Full-size / upscaled image download (#62)**. New switch `image_upscale` (panel "Settings" → "Full-size image download", off by default).
  When on, generated images are fetched the way the web app's Download button does: on Ultra accounts the image is upscaled 2× in each dimension (1376×768 → 2752×1536),
  other accounts get the un-recompressed original file (same dimensions, about 0.8 MB, vs about 0.2 MB by default). If it can't be fetched, it falls back to the default image without regenerating.
- **New protocol processSession (#43)**. New switch `web_channel` (panel "Settings" → "New protocol (processSession)", off by default).
  When on, chats go through the WebChannel interface the current web app uses instead of the legacy StreamGenerate; the backend is the same, only the transport changes.
  The legacy interface still works and is kept as a fallback for when the new one breaks. Text (streaming/non-streaming), image viewing, image generation and anonymous use are tested; multi-turn continuation still uses the legacy interface;
  extended thinking does not take effect on the new protocol for now.

### Fixed

- **A good account auto-disabled on a network outage**. A network error (such as EOF) while fetching the login token was counted as an auth failure, and 3 in a row disabled the account.
  Now only genuine cookie problems (no signed-in session on the page, 401/403, a redirect to the sign-in page) count; network outages, Google blocks (redirects to `/sorry`),
  429 and 5xx do not.
- **Tool-call arguments truncated when they contained ``` (#65)**. Parameters for tools like file-writing often contain markdown code blocks, and it used to treat the first ```
  as the end of the fence: the whole call was dropped and the rest of the parameters emitted as body text. It now parses the whole call as JSON before looking for the closing fence, fixed in both streaming and non-streaming.
- **When every proxy in the pool tripped its breaker, it was reported as "RPH full" (PR #61, @Guuuu233)**. It now reports `proxy_unavailable` (HTTP 502),
  no longer misleading people into raising their quotas; genuine concurrency/rate limits still return 429.
- The panel's "check" no longer shows "cookie invalid: redirected to the sign-in page" when the exit is blocked by Google (redirect to `/sorry`).
- The video-quota page only shows `not signed in` when it really is a sign-in problem, and shows the raw error on a network outage or when a proxy is unavailable.

## 4.26.0

### Added

- **Panel "About" page and update check**. Shows the current / latest version, puts a notice in the top bar when a new version exists, and the "About" page gives the release notes,
  the Docker upgrade command, and per-platform binary download links. The browser queries GitHub directly, the server sends no requests; results are cached for 6 hours and
  automatic checking can be turned off on the "About" page. A GitHub entry is added to the top bar.

### Improved

- **Settings page layout**. Toggle-type options get their own row (toggle on the left, description on the right) instead of being crammed into the multi-column grid of input fields; checkboxes become
  toggle style; the conversation-related switches in "Request behavior" are split out into a "Conversation and account" group.

## 4.25.0

### Added

- **Google native Gemini API interface (#58)**. The same port adds `POST /v1beta/models/{model}:generateContent`,
  `:streamGenerateContent` (real streaming; `?alt=sse` returns SSE, without it a JSON array), `:countTokens`, and
  `GET /v1beta/models`. For clients that only speak the Google format: the `google-genai` SDK, the Google provider in gateways like Bifrost.
  - Supports function calling: `tools[].functionDeclarations`, `toolConfig.functionCallingConfig` (`AUTO` / `ANY` /
    `NONE`, `allowedFunctionNames`), and `functionCall` / `functionResponse` in the history; the model's calls come back as `functionCall`
    parts and the SDK's automatic function calling works. Underneath it is the same prompt-level implementation as the OpenAI endpoints.
  - With `thinkingConfig.includeThoughts`, the thought summary comes back as a `thought` part; image / music artifacts come back as `inlineData`;
    images and video as input via `inlineData` / http(s) `fileData` (needs a cookie).
  - The error body uses Google's `{"error":{code,message,status}}` shape, with the same status codes as the OpenAI endpoints.
  - Model names are this project's (`gemini-3.6-flash` etc.).
- **The API key also accepts the `x-goog-api-key` header and the `?key=` parameter** (how Google SDKs pass it); the existing `Authorization: Bearer` /
  `x-api-key` are unchanged.

## 4.24.1

### Fixed

- **Changing `request_timeout_sec` in the panel didn't take effect without a restart (#55)**. The HTTP client fixed and cached the timeout at creation,
  so after saving settings new requests still used the old timeout (e.g. the panel showed 180 but it still disconnected at the previous 20 seconds, logged as
  `Client.Timeout` / `context deadline exceeded`). It now takes effect immediately, matching the panel's description.

## 4.24.0

### Added

- **`strict_model`: don't treat a silent upstream downgrade as success (#41 / #45 / #56)**. When a paid model's (3.1 Pro / 4 Argon etc.)
  quota is used up or the account lacks access, Google doesn't error — it silently switches to 3.5 Flash-Lite and still returns 200. With the switch on, the server
  cuts off before the first token if its self-reported display name doesn't match the requested model, and retries on the next account in the pool; when the whole pool is downgraded it returns
  `429 insufficient_quota` (`code: model_downgraded`, with `Retry-After`). A downgraded account is cooled down per (account, model) for
  `strict_model_cooldown_min` minutes, without affecting its use of other models. Off by default, enable in panel "Settings".
  - Criterion: only the display name in the frame (whole-word prefix comparison, tolerating thinking-tier suffixes like `High` / `Extended`). The model hex in the frame is now
    always `cf41b0e0dd7d53e5` regardless of the requested model, and can no longer be used to decide.
- **`/v1/videos` image-to-video, portrait, extend (PR #50, @ape1121)**. `input_reference` start frame (data / http(s) URL,
  `{"image_url": …}`, or a multipart file); `size` `720x1280` / `aspect_ratio` `9:16`;
  `POST /v1/videos/{id}/extend` continues within the original conversation and returns the whole lengthened MP4 (needs `temporary_chat` and
  `auto_delete_conversation` both off, otherwise returns 409).
- **Auto-switch account when video quota runs out + `GET /admin/api/video-quota` (PR #51, @ape1121)**. An account whose quota is refused is cooled down until
  the reset time Google wrote in the refusal (1 hour if none was written), and the next account is used within the same task; when the whole pool is cooling down
  `POST /v1/videos` returns `429 video_quota_exhausted` + `Retry-After`. The stats endpoint reads each account's own conversation history,
  and all upstream requests go through the proxy pool and rate limiter.
- **MCP media tools (#54)**. `/mcp` adds `generate_image` (optional reference image), `generate_music`,
  `create_video_task` / `get_video_status`. Artifacts come back as MCP's native `image` / `audio` / embedded resource
  content, not base64 written into text; video returns only status by default, attaching the MP4 only with `include_video=true`.

### Fixed

- **One `/v1/videos` request generated 3 videos (#50 / #55)**. The acceptance response for a video submission has no content frame by design, and old code
  treated it as an empty response and retried 3 times. The acceptance frame now counts as a successful submission.
- **Video download picked an unplayable container (#50)**. It used to pick the largest of several download links; it now picks the real MP4.
- **About 6 minutes of idle waiting when the video quota ran out / was refused with text (#50)**. It now fails immediately, with an error carrying `video_quota_exhausted`
  or `video_refused: <Gemini's reply>`.

## 4.23.0

### Added

- **`gemini-4-argon-thinking-medium` — 4 Argon medium thinking (continues #35)**. The thinking tier is extended from a bool to an explicitly
  specified line value (low=1 / high=2 / medium=4, `ModelConfig.ThinkWire`). The medium tier completes server-side internally and the response carries no reasoning chain,
  so it doesn't map `reasoning_content`; the login gate is the same as Argon (paid / Ultra account cookie).
  - Criterion: in a 2026-10-19 processSession capture, selecting the medium tier sent 4 in the think slot (new-protocol field #81 = old `inner[80]`);
    existing models' values are byte-for-byte unchanged (argon=1 / argon-thinking=2 / flash=1, 2), and `buildModelHeader` output was checked one by one.

- **Browser-fingerprint experiment switch `firefox_fingerprint` (on top of PR #40)**. On → force a Firefox/Zen fingerprint (TLS profile
  Firefox_147 + Firefox UA + drop the Chromium-specific `Sec-CH-UA`); off → use `impersonate` (default Chrome).
  Only a direct connection gives a full Firefox fingerprint; through a proxy the TLS layer is still the Go standard library's (HTTP CONNECT tunnel limitation). The panel "Settings"
  can toggle it, off by default. Merges the application-layer header / UA alignment from #40.

- **Admin panel English i18n (PR #38)**. English fills in across the panel pages, dialogs, and backend error messages.

### Docs

- README / README_EN get a table of contents (anchor jumps for the top-level sub-headings), a "Can I use Gemini 4 Argon? How?" FAQ, 4 Argon added to the
  top-of-page definition sentence, a star prompt at the end of Quick start, and a Star History at the end.

## 4.22.0

### Added

- **`gemini-4-argon` / `gemini-4-argon-thinking` (issue #35 / #36)**. Hooks up the Gemini web app's
  "4 Argon" (otAQ7b manifest main hex `95a4c0abcba24364`, codename `Argon4p0`, desc "complex tasks").
  Exclusive to paid / Ultra accounts; a free account requesting it is silently downgraded to 3.5 Flash-Lite, so it is not exposed without a cookie,
  and it never runs anonymously. The `-thinking` variant carries `reasoning_content`.
  - Criterion: measured end-to-end on an Ultra account, what actually selects Argon is **MODE=8** (index 14 of `x-goog-ext-525001261-jspb`
    / `inner[79]`), not the hex — single-variable comparison: hex=Argon with mode=1 reports "3.8 Flash",
    hex=Argon with mode=8 reports "4 Argon", and hex=3.8Flash with mode=8 also reports "4 Argon" (mode decides,
    hex is ignored). The hex in issue #35 is right, but filling in only the hex without the right mode lands on 3.8 Flash.
  - `-thinking`: mode=8 + `inner[80]=2` (upstream displays this tier as `High`) measured reports "4 Argon High",
    with a 985-character reasoning chain on a hard question, using the existing `[4][0][37][0][0]` extraction path, so it maps to
    `reasoning_content` without code changes; in the same comparison 3.1 Pro also reports "3.1 Pro High" (upstream unified the extended-thinking suffix to
    `High`, only the display name changed, extraction unchanged).

## 4.21.0

### Added

- **Temporary chat `temporary_chat` (issue #34)**. When on, requests set `inner[45]=1` and go through the Gemini web app's
  native "Temporary Chat": the conversation never enters the account's conversation list and isn't used for model training, cleaner than #19's "auto-delete conversation"
  (`auto_delete_conversation`) — it's never created and never needs deleting, and it skips that `GzXR5e` delete request.
  Only meaningful for signed-in accounts (anonymous doesn't land in an account anyway); mutually exclusive with "server-side multi-turn", not in effect when `multi_turn` is on
  (a temporary chat leaves no list entry, while multi-turn relies on the server keeping the conversation). The panel "Settings" can toggle it, off by default.
  - Criterion: measured to confirm `inner[45]=1` is this switch — a signed-in account sent two, single variable, the one without it entered the conversation list
    (rpc MaZiqc) and the one with `inner[45]=1` did not (control arm present, experiment arm gone). The `inner[41]=[1]` set alongside it in the reference implementation
    is noise; we send `[1]` by default anyway.

## 4.20.2

### Fixed

- **bl auto-follow adapted to the upstream service rename**. In 2026-10 upstream renamed the bl service from `assistant-bard-web-server`
  to `gemini-web-uiserver` (currently `boq_gemini-web-uiserver_20261007.01_p0`). The validation regex used to pin the service name,
  so after the rename auto-follow would reject the newly fetched value as "the wrong shape" and fall back forever to the old bl in the config.
  It is relaxed to only validate the overall shape `boq_<service>_<date>.<version>_p<number>`, letting the service name change freely, and the fallback value is updated to
  the current one. Both the old and new bl are still usable in testing (the endpoint path didn't change), so deployments in use aren't affected; it only restores auto-follow to normal.

## 4.20.1

### Fixed

- **RPH gets its "0=unlimited" display, aligned with concurrency / RPM** (issue #32 #33). Concurrency and RPM both had
  0=unlimited (noted in the Settings hint, and ∞ shown after the usage on the overview's "distance to the ban red-line"), but RPH was missing both —
  the hint didn't say so, and the overview note line didn't list RPH, so you couldn't tell that 0 meant unlimited. Filled in. Display only; all three are already consistent in the backend.

## 4.20.0

### Added

- **Cookie pool invalid accounts flagged red** (issue #18). When an account's auth fails (`fail_count>0`, i.e. 401/403), the
  panel's status column flags it red "likely invalid", with a red row background and a left red bar, and the top summary shows "N likely invalid", so you can see at a glance which to re-export with
  Firefox. A manual "check" that finds it invalid turns it red immediately; it turns back to normal after a passing check or a successful use.
  (The embedded mini-browser also mentioned in #18 is not done — it conflicts with the single-binary design.)

## 4.19.0

### Added

- **Cookie auto-renewal** (issue #6, merging @s1oz's #25). The `RotateCookies` keepalive every 10 minutes used to go through
  the browser iframe path `[658, session_id]`, refreshing only `SIDCC` / `*PSIDCC`, and **couldn't rotate** `__Secure-1PSIDTS`
  — which is the short-lived ticket expiring in about 30 minutes, so a signed-in account looked like it died in half an hour and the keepalive button couldn't save it. Now it first uses a sentinel
  payload `[000,"-0000000000000000000"]` (carrying only the `__Secure-1PSID` + `__Secure-1PSIDTS` subset — carrying more returns 401) to mint a fresh `*PSIDTS`,
  then runs the original SIDCC keepalive; it refreshes once 15 seconds after import, and the same account isn't pinged twice within 60 seconds (to avoid 429).
- Measured (pure HTTP, no browser throughout): a static account that isn't refreshed dies in 20-30 minutes, with the sentinel it stays alive 3 hours continuously.
  **A cookie exported from Firefox can be renewed indefinitely**; Chrome's recent device-bound session (DBSC) returns 401 on rotation, and repeated 401s mean you should re-login in Firefox and re-export.

## 4.18.0

### Added

- **Anonymous-first switch `anon_first`** (issue #20). Off by default. When on, requests that don't need a signed-in session
  (plain text, no thinking, no tools, no image) go out anonymously without consuming a cookie account, to maximize account-quota savings;
  only 3.1 Pro / 3.8 Flash / extended thinking / image·music·video·canvas / file upload and the like pick an account.
  Enable it on the Settings page.

### Fixed

- **Concurrent cookie picking could select the same account**. Picking is two steps, "SELECT the least-recently-used account + UPDATE to mark it
  just used", and they weren't linked before: concurrent requests would SELECT the same account, each UPDATE it, and both use it at the same instant,
  breaking rotation. A lock makes the two steps atomic.

## 4.17.0

### Added

- **Add a "server-side multi-turn" (`multi_turn`) switch to the panel's Settings page** (issue #27). This runtime switch has always existed,
  but previously it could only be turned on by hand-writing `config.json` — it wasn't in the panel and no env var was read, which is especially awkward for docker/Synology-style deployments.
  Now the Settings page has a direct checkbox. When on, one continuous conversation reuses one gemini web session (recognizing continuation by the history prefix, sending only
  the latest message on a hit and keeping history server-side), instead of opening a new conversation for every message sent.

### Fixed

- **Fix `multi_turn` being silently reset to `false` after clicking "Save and apply" in the panel**. It was the only
  runtime field not listed in the panel config form, and saving goes through a whole-object deserialization, so a field the form doesn't carry is parsed to its zero value — meaning that once you saved in the panel,
  the `multi_turn` set in `config.json` was wiped too. Listing it in the form fixes it.

## 4.16.0

### Added

- **`gemini-3.8-flash` (+ `-thinking`)** (issue #26). Google upgraded the hex of the former 3.7 Flash
  (`56fdd199312815e2`) in place to 3.8 — same hex, the server's display name changed from `"3.7 Flash"` to `"3.8 Flash"`
  (confirmed in a paid account's HAR response frame). **Exclusive to paid Gemini accounts** (not a gradual rollout): free accounts are still downgraded to 3.5 Flash-Lite.
  `gemini-3.7-flash` / `gemini-3.7-flash-thinking` are kept as aliases (same hex), so old clients aren't affected.
## 4.15.0

### Added

- **`/v1/videos` endpoint** (issue #24). OpenAI(Sora)-shaped async video generation: `POST /v1/videos`
  {model, prompt} creates a task and returns `{id, status}` immediately; `GET /v1/videos/{id}` polls status;
  `GET /v1/videos/{id}/content` downloads the MP4 when done. Underneath it reuses the `gemini-video` generation chain (needs a signed-in Pro account).
  A video takes tens of seconds to a few minutes, so async suits it better than chat/completions' blocking style. The original `/v1/chat/completions` +
  `model=gemini-video` (returning a base64 data URL) is still available.

## 4.14.0

### Added

- **MySQL / PostgreSQL support** (issue #22). Set the `SQL_DSN` env var; unset still defaults to SQLite with nothing to change.
  `SQL_DSN=mysql://user:pass@host:3306/db` or `postgres://user:pass@host:5432/db?sslmode=disable`.
  Tables are created automatically and the three databases share one schema; dialect differences (`?`/`$N` placeholders, upsert, auto-increment primary keys, TEXT key columns,
  `IFNULL`/`COALESCE`) are all collected in `dbdialect.go`, so the ~70 queries in the business layer don't change. Verified end-to-end on a real mysql8 + pg16.

### Fixed

- SSE responses get `X-Accel-Buffering: no`, to prevent streaming from being buffered into a single delivery through a reverse proxy like nginx
  (a direct client is already streaming; only a deployment that "put its own reverse proxy in front" needs this). Note: Dify's one-shot output in issue #21 is not this cause —
  measured, Dify's squid (ssrf_proxy) passes streaming through, so that problem is on Dify's side.

## 4.13.0

### Added

- **Video input**. A client passing `video_url` / `input_video` (data URL) in content lets the model analyze
  video content, on the same upload path as image input (file-tuple type bit 2=video). Needs a cookie (anonymous references are refused upstream).
  Measured: sending a red→green→blue test clip and asking the three colors in order, the model answered "red, green, blue" — it really watched frame by frame.
- **Video generation** (`gemini-video`). `inner[49]=11` submits an async task, polling hNvQHb gets a
  `contribution.usercontent.google.com` download link, and the MP4 is fetched back (base64 data URL). Measured: "sunset
  ocean waves" produced a real 10-second 720p H.264+AAC video. **Needs a Pro/paid account** (self-reports 3.7 Flash); a free account refused by
  Google's video content policy gets an explicit error. Generation takes tens of seconds to a few minutes, so remember to configure a long timeout on the client.
- **Auto-delete conversation** (issue #19, config `auto_delete_conversation`, off by default). After producing a result it auto-deletes the conversation left on
  gemini.google.com (rpc GzXR5e), so accounts don't pile them up. Signed-in only; async best-effort, doesn't affect the response.

## 4.12.0

### Fixed

- **Tool-loop convergence for agentic clients** (continues #15). The command success result for clients like Codex is a chunk of
  wrapper text with "Process exited with code 0 / Output: (empty)"; commands like writing a file or setting a value have no
  stdout, and weak models (especially anonymous 3.6 Flash) read "no output" as "didn't work" and retry with a different phrasing over and over
  — measured, "write hello to a.txt" tried 26 commands in one task and didn't converge in 90 seconds (the file was actually written correctly the first time).
  Now the tool result is condensed into a clear one-line success/failure signal (✅ exit 0, explaining that no output is normal, don't rerun;
  ❌ exit N), and a termination clause is added to the instructions (stop when you see success, don't retry the same thing). Measured: the same task dropped from
  26-27 loops to 2-4 and gives a proper final answer. The termination clause alone without the clean signal doesn't work; the two go together.

## 4.11.0

### Fixed

- **Requests with tools "reading and answering off-topic"** (issue #15). Requests from agentic clients (Codex etc.) carry, in the middle,
  tens of KB of the client's own developer prompt, which contains native-tool-framework wording like "emit function calls to run terminal
  commands" that buries the ```tool_call``` format instruction we put at the very top — so the model answers "I have no tools / can't access the filesystem" or goes off-topic.
  Now `buildPrompt` anchors the tool format once more after all messages (right next to the user's question), including a behavioral example that makes clear the only execution channel is ```tool_call```,
  that it must not write a ```powershell code block for the user to see, and that it sends only one at a time; it also relaxes the fence regex to tolerate the inline variant the model emits (no newline).
  Measured: tools are called properly under the real Codex client, and plain conversation with tools present doesn't trigger them by mistake.
- **Pure code-artifact responses no longer return empty and cause a 502**. Asking math / arithmetic, the model runs code directly and the whole reply is only the code-execution
  artifact, which after stripping the `?code_reference/stdout` markers is empty and was reported as a 502 "no content frame". Now when it's empty after stripping, the code and result are kept and returned as a normal code block.

## 4.10.0

### Added

- **`gemini-canvas` (canvas)**. Generates an immersive interactive HTML document. Unlike image/music generation, the artifact is
  HTML and is **inlined in the response** (one ```html code block), with nothing to download separately. Needs a cookie, not exposed when none is configured.
  Measured: returns a complete `<!DOCTYPE html>…</html>` interactive web page (with scripts) that the client can extract and render.

## 4.9.0

### Added

- **Admin panel Chinese/English toggle** (issue #13). A language button is added to the top bar, defaulting to Chinese; one click switches to English
  (remembered in localStorage). About 190 strings cover navigation, KPIs, table headers, buttons, dropdowns, status badges,
  runtime config fields and hints, error categories, connectivity diagnostics, dialogs, and the deployment table. Interpolated sentences with numeric variables
  (like "about N more calls possible") stay in Chinese.

## 4.8.0

### Fixed

- **Image generation fetches the original** (issue #14). The plain gg-dl link downloads a ~500px (512×279) thumbnail by default;
  adding `=s0` to the end of the link fetches the original size at full resolution (measured 1408×768). The format is still PNG.
- **Media models no longer have their artifacts swallowed by the multi-turn path**. Since 4.5.0 the multi-turn gate was relaxed to requests with tools,
  which also put media models (image/music generation) into the multi-turn path, but multi-turn only handles text — so with `multi_turn` on,
  calling `gemini-image` / `gemini-music` returned only a placeholder sentence with no image/music. Now media models always
  go through the path that fetches the artifact, regardless of the `multi_turn` switch.

## 4.7.0

### Added

- **`gemini-3.7-flash` (including the `-thinking` variant)**. The Gemini web app rolled out 3.7 Flash gradually per account, and this hooks it in.
  Needs a cookie, and **the account must already be in the 3.7 rollout**, otherwise it's downgraded to 3.5 Flash-Lite (like 3.1 Pro —
  no cookie / not in the rollout gets no fake success).

  The hex uses 3.7's main hex `56fdd199312815e2` (it's that in the otAQ7b manifest of two independent rolled-out accounts, and a user with a
  3.7 account measured it reporting "3.7 Flash"). The compat list's `797f3d0293f288ad` was not used —
  that's a generic "current Flash" pointer, and an older-batch account sending it gets 3.6, passing off 3.6 as 3.7.

## 4.6.0

### Fixed

- **Streaming `tool_calls` gets its `index` field** (issue #10). Each tool_call in a streaming delta was missing
  `index`, which the OpenAI streaming spec requires the client to use to reassemble the split tool_call; without it some clients
  couldn't reassemble it. It's now added to each in order.

## 4.5.0

### Fixed

- **`/v1/responses` streaming gets the full item lifecycle events**. Previously it sent `response.created` and then pushed
  `output_text.delta` directly, skipping the `response.output_item.added` + `content_part.added` that declare the
  item first. A strict Responses client (Codex, zcode etc.) receiving the non-compliant event sequence errors midway
  ("OutputTextDelta without active item" / "Turn execution failed"), while the HTTP request itself returns 200 and chat mode is unaffected, so the panel looks fine and it's hard to pin down.
  Now the complete added → content_part → done lifecycle is filled in for both the message and function_call items.

### Added

- **Optional multi-turn (`multi_turn`, off by default)**. When on, it goes through Gemini's native conversation_id server-side continuation:
  the client resends the full history each turn, the server fingerprints "the history minus the last message" to recognize continuation, and on a hit sends only the last
  new message while history stays on Google's server, getting around the ~130,000-byte single-request wall. Works signed-in or anonymous (anonymous first turn
  does a local GET /app to get a session cookie as the conversation carrier, no account needed). Agentic clients with tools
  also use this.

  Measured: in a scenario of two turns at 110KB each where resending everything would hit the byte wall with a 400, continuation sends only the new message → 200, and a long conversation
  no longer hits the wall. Note that multi-turn **does not enlarge the model's context window** — earlier content past the window is still evicted (a recent-kept sliding window),
  so it solves "a long chat without hitting the single-request wall + keeping recent context", not "feeding a huge document".

## 4.4.0

### Added

- **Image / music generation**. Two new models `gemini-image` (Nano Banana) and `gemini-music`
  (Lyria, ~30 seconds), through `/v1/chat/completions`. The artifact bytes are put directly into the returned `content` as a **base64 data URL**
  (image `![]`, audio `[]`), not converted to an external link — an external link needs a cookie to download, which
  the client can't get. Both need a signed-in session, so they don't appear in `/v1/models` when no cookie is configured.

  The 403 on artifact download blocked this for a long time, with three root causes (capture + measured confirmation): the download host only accepts the 18 cookies in the
  `.google.com` domain (sending the whole string, including the accounts-host-specific ones, gets a 403); the image link redirects 302 cross-domain,
  and clients don't carry Cookie to the new domain by default (solved by following manually and resending per hop); the image response gives a
  `gg-dl` plain link, and a GET only returns a text/plain pointer, so the real image needs the `rd-gg-dl` prefix.

  The base64 is not counted in output tokens — one image is millions of characters, and billing it would mean charging users for binary.

  Measured: `gemini-image` → 512×279 PNG (106KB, decodable); `gemini-music` → 744KB valid MP3.

## 4.3.0

### Added

- **MCP server (web_search)**. Besides the OpenAI API, the same process and the same port now also mount an
  MCP server at `/mcp`, exposing the Gemini web app's web search as a `web_search` tool
  so MCP clients like Claude Desktop / Claude Code / Cursor can "use Gemini to search the web",
  returning a synthesized answer + source links.

  The transport is HTTP (Streamable HTTP), so once deployed as a server a remote client connects to the URL and it works, reusing the backend's
  account pool / proxy pool / rate limiting; search works anonymously, no cookie needed. It uses the same API key for auth
  (`Authorization: Bearer <key>`). Hand-written JSON-RPC 2.0, no third-party SDK.

  Client config is in the README's "MCP" section. `web_search(query)` returns the answer with a `Sources:`
  list appended at the end.

- **Parse web-search sources**. Previously it returned only the answer text, dropping the grounding sources; now it extracts each source's url / title / snippet from the response frame
  and strips the trailing `#:~:text=` fragment anchor from the URL. Currently used in MCP's
  `web_search`; the OpenAI API's responses are unaffected.

## 4.2.0

### Added

- **Extended thinking: all three models can enable it**. Adds `gemini-3.6-flash-thinking` /
  `gemini-3.5-flash-lite-thinking` / `gemini-3.1-pro-thinking`, with the server reporting a model name
  ending in `Extended`, and measured reasoning chains of 2467 / 1059 / 583 characters (vs 0 / 0 / 268 for the normal versions).
  Like 3.1 Pro, it's only exposed with a cookie attached — an anonymous request with this switch is silently ignored by the server
  (re-tested with full headers; it's not that we sent it wrong).

  It is the "extended thinking" switch in the web UI, orthogonal to the model, not three extra models.

  **The switch is in the model header, not the payload.** We used to send the minimal 5-element form
  `[1,null,null,null,"<hex>"]`, while the browser sends 18 elements, index 14 = the model MODE and
  index 15 = the thinking bit. Setting only `inner[80]=2` in the payload measured all three models' reasoning chains at 0 characters;
  adding the header is what makes it work — the same rule as model selection itself, "the header beats inner[79]".

  Supporting changes: `inner` is extended from 80 slots to 97 (the browser is 97-98 slots, and `inner[80]` doesn't even have a position in an
  80-length array); `x-goog-ext-525005358-jspb` and the fixed-value `x-goog-ext-73010989-jspb` / `-73010990-jspb` are added; and `inner[91]` / `inner[96]` are filled.
  After filling, a slot-by-slot comparison against the browser differs only by `[3,4]` — the botguard token and its paired nonce,
  which the server doesn't accept our computed values for, so they're deliberately not sent.

### Fixed

- **Dead accounts auto-disabled**: 3 consecutive auth failures (only 401/403 count) automatically flip it to disabled. Previously
  `fail_count` only accumulated without being acted on, and picking is `ORDER BY fail_count ASC` — bad accounts sort last,
  but when only bad accounts remain they're selected anyway, so every request first pays an XSRF round-trip for one before
  erroring. Disable doesn't delete: a cookie is user-imported data, the judgment can be wrong, so it's kept for the user to decide.
- **Verify identity before refreshing a cookie**: after merging Set-Cookie, if `SAPISID` or `__Secure-1PSID`
  changed, discard the whole thing without writing. Without the check, if upstream swaps the whole session in the response, account A's credentials would be silently
  written into account B's row — the panel still shows the original label while the session actually sent out is someone else's.
- **Save a cookie once before it dies**: when the XSRF token can't be fetched, force one rotation and refetch first, and only switch to the next account if that can't save it.
  Previously it switched accounts directly, which is giving up on an account that may just have a stale cookie.

## 4.1.1

### Fixed

- **The panel wouldn't open when reverse-proxied under a sub-path** (e.g. `example.com/gemini/admin`). All 30 addresses in `index.html`
  were absolute, the browser resolved them against the site root, and they all fell to `example.com/admin/api/…`, dropping the prefix.
  They're now relative.

  One pitfall worth spelling out: **making them relative alone isn't enough**. A relative address is resolved against the document URL's **directory**,
  and the directories of `/admin` and `/admin/` differ by one level — `api/stats` under `/gemini/admin/` resolves to
  `/gemini/admin/api/stats` (right), under `/gemini/admin` it resolves to `/gemini/api/stats`
  (wrong). So the server 301s `/admin` to `admin/`, normalizing the document URL to the trailing-slash form.
  The Location uses a **relative value** — written as `/admin/` the browser would jump to the site root and drop the prefix again.

  The reverse proxy needs no extra configuration; forwarding `/prefix/` to this service's `/` is enough.

## 4.1.0

### ⚠️ Breaking changes

- **Proxy and cookie each have only one entry point left**: proxies only via the "Proxy pool" page, cookies only via
  the "Cookie pool" page. The "static proxy" input on the "Settings" page, the single-cookie input on the cookie card,
  and the `/admin/api/cookie` endpoint are all removed.

  Why not "one more simple option" but a mandatory removal: both single-instance paths take the "ID=0" branch,
  so they share the same rate-limit slot as a direct connection, and the health-writeback function returns early on `id<=0`, skipping entirely.
  The result is fail_count stuck at 0, last_ok_at stuck empty, no rotation, no breaker cooldown, and the panel can't even
  tell whether traffic went through the proxy or direct (measured: before the migration a request through the static proxy was recorded in the requests table
  as `proxy_id=0`, indistinguishable from a real direct connection). Putting one in the pool is stricter everywhere, which is better.

  **The upgrade migrates automatically without touching your original values**: the static proxy and single cookie stored in kv are moved into the corresponding pools on first
  startup, with the original values kept as-is (so rolling back to 4.0.0 still works). The migration only records "migrated"
  **after a successful insert into the pool**, leaving it to retry on the next startup if it fails — 4.0.0 did zero validation on the static-proxy field,
  so the stored value might be a scheme-less `1.2.3.4:8080`, and clearing the value before inserting would make it vanish into thin air.

- **`--proxy` / `--cookie-file` become declarative follow**: a changed value replaces the corresponding entry in the pool,
  rather than adding another. When the value is unchanged the pool isn't touched at all, and your add/edit/delete/disable in the panel are authoritative.
  Deployments that rotate `cookie.txt` especially need to note this change — deduplicating by value would pile dead cookies into the pool
  again and again, and they'd still be enabled and still take part in rotation.

- **`--proxy` / `--cookie-file` / `config.json` downgraded to seed parameters**. They're no longer a "second
  configuration layer", only importing their values into the pool at startup (deduplicated by URL / cookie content), with the pool authoritative afterward.
  Change them and restart to take effect. The old semantics of `--proxy` was "a fallback when the proxy pool is empty", and moreover **once you'd saved settings in the panel
  once, kv had a complete record and `--proxy` would never take effect again** — changing compose would turn out to have no effect. That pitfall is gone now.

### Added

- **Over-long requests no longer let upstream eat the line you just asked**. The upstream single-request cap is about **130,000 UTF-8 bytes**,
  and over it the tail is **silently truncated without error**; since we concatenate the prompt in order with the newest message at the end,
  what's cut off is exactly what the user just asked, the model sees only the preceding system preamble, and answers with a generic opening line
  that neither answers the question nor calls a tool. It looks like "the model got dumb" or "poor tool support".

  There are now two cases:

  - **With a cookie**: an over-long conversation is auto-converted to a `message.txt` attachment and sent up, leaving only a
    short instruction in the request body, and that wall is bypassed. **But the attachment has a cap too** — the content the model can see totals
    about 160,000 bytes, and anything past that is uploaded but not read. So this path raises the usable length from 130K to
    about 160K, a limited improvement, and a genuinely long conversation still needs the client to compact it.
    (On an upload failure it **doesn't silently fall back to inline**: that would have upstream cut off the latest question, and the client would get an
    off-topic 200 without seeing the problem — better to error explicitly.)
  - **Without a cookie**: it returns 400 + `context_length_exceeded` directly, with the error noting that importing a cookie
    gives a longer cap. Anonymous can upload the file, but referencing it in the conversation is refused by the
    server, so there's no other way anonymously.

  **It doesn't drop history itself**: that's still silently dropping data, just in a different place, with the client thinking the whole thing was sent while
  the model forgot something. `context_length_exceeded` is a signal OpenAI-compatible clients recognize,
  and an agentic client receiving it will compact the context and retry, far smarter than us blindly dropping segments.

  The cap `max_prompt_bytes` defaults to 128000, changeable in the panel, 0 = disable the check.
  **The unit is UTF-8 bytes, not tokens**: measured, the upstream wall is byte-based, language-independent — Chinese and English
  aligned to the same byte count, 3 tries each, about 129,950 bytes passed 3/3 each, 135,990 bytes 1/3,
  while the token counts of the same batch of requests differ by 1.9×. Setting a threshold by token means the same number is too loose for English
  and caps Chinese at around a third of the real capacity.

- **Image input (with a cookie)**: `image_url` in `/v1/chat/completions` and `input_image` in `/v1/responses`
  now really reach the model. Supports `data:` URLs and http(s) links (the latter is downloaded first and then sent — giving the link to upstream directly doesn't work,
  it only accepts attachments in its own storage), up to 12MB per image. A remote image goes through the same exit as the conversation, otherwise it's one more exposed IP. Anonymous is unsupported, for the same reason as above.

- **Cookie auto-renewal**. Upstream refreshes `SIDCC` /
  `__Secure-1PSIDCC` / `__Secure-3PSIDCC` via `Set-Cookie` on nearly every response, and a browser takes them and stays alive; we used to only send, never receive,
  so our stored copy stayed at the old value from import time. Now every request merges the refreshed items
  back into the account, matching browser behavior.

  **But this didn't extend account lifespan**: for cookies from the same source, one with renewal+keepalive lived 86 minutes and one with
  neither lived 114 minutes (n=3, and both shared one session with a real browser, likely both sides
  rotating SIDCC and colliding). So this only claims "matches browser behavior", not "accounts live longer"
  — why an account dies in an hour or two is still unclear.

- **Session keepalive**. The browser hits `accounts.google.com/RotateCookies` every 10 minutes, with the
  interval specified by the server in the page (the 600 seconds in the response body `[["identity.hfcr",600],…]`).
  This call **also** returns Set-Cookie, refreshing the same group of three as the item above (9 of 12 in one capture, 14 of 15
  in another), so it also has to be merged back into the account. Nowhere in the whole capture did any response reset
  `__Secure-1PSIDTS`. A failure is **not counted in cookie health**: it hits
  `accounts.google.com`, which is a separate matter from whether a conversation works, and flagging an account bad on a network blip would sink it
  in picking, hurting availability instead.

- **Add a "check" button to the cookie pool**, one click tells you whether the account is still usable without spending a real conversation to try.
  It distinguishes "signed-in and valid" from "expired/invalid" — upstream doesn't refuse the latter, it just treats you as anonymous, and you can't tell them apart just by request success.

- **Change the import-cookie dialog to two input modes**, defaulting to "paste the whole string": paste the browser-copied
  `name=value; name=value; …` directly, which is also closest to what a real browser sends out.
  Switch to the other tab to fill items one by one.

- **Switch to the next account when a cookie is invalid**, instead of taking the whole request down with it. Previously once the picked account went bad, this request
  failed outright, with no chance for other good accounts in the pool — a bigger pool only made it easier to step on a bad one.

- **Each cookie account sticks to its own exit**. Previously the cookie pool and proxy pool rotated independently, and one
  Google account would send requests from dozens of different IPs, which to Google is the classic signature of account sharing.
  Now an account binds to the first exit it uses and stays there, switching only when that exit becomes unusable.

- **Request records carry which cookie account was used** (failed records too), so the panel shows directly which account
  is having trouble, no guessing by timestamp. One without a cookie shows "anonymous".

- **Real streaming fills in the last two paths**: `/v1/responses` now pushes `response.output_text.delta`,
  and `/v1/chat/completions` with `tools` also sends as it goes. Previously both collected everything before sending, because the
  ```` ```tool_call ```` fence needs the full text to parse. Now the body passes through an incremental gate that only releases the part
  **certain not to be inside a fence** — a half-open fence at the tail (`` `` `` or `` ```tool_c ``)
  is also held to wait for the next frame, since sending it first and then finding it's a fence would be too late. Measured: streaming and non-streaming results are byte-for-byte identical.
- **Proxy breaker changed to a cooldown scheme**: after 5 consecutive failures trip the breaker, it rests 120 minutes by default and returns to the pool automatically, with the duration changeable in the
  "Settings" page, 0 = revert to the old permanent removal. The 120 comes from measurement — an exit blocked by Google
  recovers automatically in 106-121 minutes. Previously a tripped breaker meant permanent removal, so there was never a success to clear the count,
  only a manual reset.
- **Two downgrade switches, both off by default** (keeping the old behavior; turning them on is a deliberate choice):
  - `fallback_direct`: fall back to a direct connection when not a single exit in the proxy pool is usable. Off returns 429 and the host IP
    is never exposed to upstream; on logs a line noting this request went direct.
  - `fallback_anon`: downgrade to anonymous and keep going when a cookie is invalid. Off errors outright — after a cookie goes invalid
    upstream doesn't refuse, it just treats you as an anonymous user, `3.1 Pro` is silently downgraded to `3.5 Flash-Lite`,
    the reasoning chain disappears, and the client can't tell at all, so by default it's better to fail explicitly.
- **The `bl` version number auto-follows upstream**: fetched from the `/app` page every 6 hours, and if the shape doesn't match or it can't be fetched
  it keeps using the value pinned in the config. Can be turned off on the "Settings" page.

### Fixed

- **The container won't start, reporting `unable to open database file (14)`**. The image runs as nonroot (uid 65532),
  and a bind mount overrides the owner of `/data` inside the image with the host directory's owner; when the host directory doesn't
  exist, Docker creates it automatically owned by root, so it can't be written. The compose default is changed to a named volume,
  with the bind mount kept as a comment noting you must `sudo chown -R 65532:65532 ./data` first. The error message is also
  changed to print the current uid, the directory, and both solutions together — 14 is SQLITE_CANTOPEN, and no one would guess it's a permission issue just from the text.

- **`HTTP_PROXY` / `ALL_PROXY` were set but had no effect and no notice**. This program deliberately doesn't read these environment
  variables (a stray export on the host would quietly change the exit IP while the panel still shows direct), but "not reading"
  and "staying silent" are two different things. Now it detects them at startup and, when the proxy pool is empty, prints an explanatory line.

- **Occasionally bypassing the proxy and going direct**. `loadProxies`' `Scan` error went to `continue`, `rows.Err()`
  wasn't checked at all, and an interrupted iteration was taken as a normal read-to-end, so the proxy list was overwritten by a half-finished result or even an empty list; and
  "whether a proxy pool is configured" is judged exactly by this list's length, so an empty one falls back to direct and exposes the deployer's real IP
  to upstream, with only a few ordinary requests in the log. The trigger is that each request re-reads the whole proxy table on finish,
  colliding on the WAL with its own just-issued UPDATE as SQLITE_BUSY. Now a failed read keeps the previous pool,
  and the result writeback only changes the one in-memory entry, no longer re-reading the whole table.
- **Empty responses not retried**. Upstream occasionally returns HTTP 200 with not a single content frame (a transient refusal), and old code
  only retried on non-200 or network errors, turning a self-healing blip into a client-visible 502.
  The criterion is **whether there's a content frame**, not `BardErrorInfo` — a normal response's end frame also carries an error code.
- **`inner[41]` inconsistent with the browser**: we sent `[2]`, while the browser's captures in all three scenarios were `[1]`.
  This value was copied early on and has been disproven at the protocol layer.

### Docs corrections

- **"Slowing down doesn't help" is wrong**. The old basis was that on residential exits the burst arm 103-177 and the slow arm 81-166
  overlapped almost completely. The observation was right, the attribution was wrong — residential exits degrade over long runs (8 pre-screened clean exits
  running the slow pace, 6 exceeded a 40% failure rate partway), and the degradation's variance swamped pacing. After switching to a static IP to remove that confound:
  the same IP burst was blocked at **188**, and changed to **10 per minute it ran 800 in a row across 110 minutes
  without a single block**. So `per_ip_rph=80` is a conservative floor for the burst case, and a low-rate run can raise it a lot.
- **Recovery time after a block** filled in from "untested" to a measured **106-121 minutes**.
- The "about 85" lingering in the panel and code comments is all replaced with the measured range.

## 4.0.0

### ⚠️ Breaking changes

- **Remove 5 old model aliases**: `gemini-3.5-flash`, `gemini-3.5-flash-thinking`,
  `gemini-3.5-flash-thinking-lite`, `gemini-auto`, `gemini-flash-lite` now return
  **400** when passed. They have no corresponding entry on the server, actually all landed on the same backend, and keeping them only made people think there were
  five models to choose from. Now only the three really present in the server list are exposed: `gemini-3.6-flash`,
  `gemini-3.5-flash-lite`, `gemini-3.1-pro`.
  **Check your client's configured model name before upgrading.**

  No database migration needed; the table statements are all `IF NOT EXISTS`, so an old database works directly.

### Added

- **Cookie pool**: import multiple signed-in Google accounts, with requests auto-rotating least-recently-used first, falling back to the single cookie on the "Settings"
  page only when the pool is empty. The list shows redacted summaries only (cookie count / whether the key items are complete /
  last 4 of SAPISID / failure count), and the full cookie never leaves the machine.
- **Reasoning chain (`reasoning_content`)**: `gemini-3.1-pro`'s reasoning before each answer is now
  exposed. Non-streaming puts it in `message.reasoning_content`, streaming pushes it as `delta.reasoning_content`,
  and the whole reasoning block is pushed before any body starts (matching the upstream order). Tokens are listed separately in
  `usage.reasoning_tokens` and **not counted in `completion_tokens`** — clients collapse and hide it by default,
  so counting it would mean charging users for output they don't see.
- **Admin panel redesign**: switched to a light theme in the Gemini design language, with fixed-height lists filling the viewport + pagination,
  errors categorized by "what to do", and the top-of-page star changed to "distance to the ban red-line".
- **Multi-arch container images**: auto-built and pushed to ghcr on a push to main or a tag.

### Fixed

- **A valid cookie caused all requests to 400**. A request with a cookie must additionally carry an XSRF token
  (form field `at`), and we only sent `f.req`. An anonymous request doesn't require this field, so the flaw stayed hidden for a long time —
  attach a **valid** cookie and the cookie feature was 100% unusable; while attaching an **expired**
  cookie happened to "work" (treated as anonymous), covering the problem up. Now it automatically fetches the token from the Gemini page,
  caches it per cookie, and refetches it on expiry.
- **The cookie pool's health was never written back**. `markAccountResult` was dead code, `fail_count`
  stuck at 0 and `last_ok_at` stuck empty, while the panel showed both columns — giving ops a fake report of "always
  all healthy". Now it's written back when a request finishes, and **only 401/403 counts as the cookie's fault**:
  network errors, proxy failures, and Google blocks (302) don't count, otherwise residential proxies' high failure rate would turn
  this number into proxy noise and record the good cookie as the one with the most failures.
- Several panel display flaws: the trend chart growing infinitely tall, the login card stretched full height, buttons overflowing the card, and clicking the current
  page re-rendering the whole page.
- The Settings page compressed from 2234px to 1075px: 12 config items grouped into four by semantics, auto multi-column within a group.

### Docs corrections (all old conclusions overturned by measurement)

- **`gemini-3.1-pro` with a valid cookie really does work**. The old docs said "a free account even signed in only
  gets 3.6 Flash" — that observation was under the condition of a missing XSRF token, when a request with a cookie couldn't be sent at all.
  After filling it in, 6 tries in a row all reported `3.1 Pro`, each with a reasoning chain.
- **The single-IP cap** changed from "about 85" to a measured range of **80–180**, and it's spelled out that it's mainly determined by **connection
  strategy and exit quality**, not by request speed: at the same concurrency 10, a reused connection pool reached 172/177,
  while a fresh connection each time only 106/109.
- **Through a proxy, what Google sees is our own TLS fingerprint**, not the exit node's (JA3 measured:
  stdlib direct and through-a-proxy are the same fingerprint, and switching to tls-client through the same proxy differs). The code comment originally had it backwards.
  But measured, this doesn't affect the blocking threshold, so the implementation wasn't changed because of it.

## 3.0.0

Single-binary OpenAI-compatible reverse proxy + Chinese admin panel.
