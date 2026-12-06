# gemini-web2api-go — Claude Notes

## What this is

Self-hosted reverse proxy that translates the `gemini.google.com` browser protocol into an OpenAI-compatible API (`/v1/*`), native Gemini API (`/v1beta/*`), and MCP server (`/mcp`). No Google API key required; uses pooled browser session cookies.

## Stack

- **Go 1.26**, single binary, `CGO_ENABLED=0` (pure-Go SQLite via `modernc.org/sqlite`)
- **Build**: `go build -o gemini-web2api-go .` — no codegen, no CGO
- **Run**: `./gemini-web2api-go --port 8083 --admin-token YOUR_TOKEN`
- **DB**: SQLite at `./data/gemini.db` by default; MySQL/PostgreSQL via `SQL_DSN` env
- **Tests**: `go test ./internal/app/...` — offline, spins up an in-process SQLite DB in `TestMain`
- **Test docs**: `docs/TESTS.md` + `docs/tests.tsv` list every test with a one-line purpose. Regenerate with `make test-docs` (preserves descriptions, flags new/removed tests); `make test-docs-check` fails on drift. The prose descriptions are human/LLM-written; the script only keeps the skeleton in sync. See `scripts/gen_test_docs.py`.
- **Signals**: `docs/SIGNALS.md` catalogs the 54 signals extractable from the tool (caller fingerprint, request/response telemetry, Google-side responses, rate-limit/infra, cookie health, TLS fingerprint, behavioral). It is the source of truth; `make signals` (`scripts/gen_signals.py`) syncs it to the `Signals (Gemini-Web2API-GO)` tab of the RT testing sheet (override with `SIGNALS_TAB`; a stale tab name makes the sync create a duplicate tab). Needs `SIGNALS_SHEET_ID` + `GOOGLE_APPLICATION_CREDENTIALS` (see `.env.example`); `make signals-dry` parses without writing.
- **Detection (defensive mirror)**: `docs/DETECTION.md` is the inverse of `SIGNALS.md` — the signals the *upstream* (Google / OpenAI / Anthropic) can extract about **us** to detect distillation/abuse (account↔exit fan-out, direct-egress %, TLS/UA mismatch, SynthID-Text watermarking, behavioral). Includes read-only SQL to measure our own detectability from the `requests` DB, and (§9) the wire-capture methodology.
- **Wire capture (`--tls-keylog`)**: `--tls-keylog <path>` (or `$SSLKEYLOGFILE`) writes TLS master secrets in NSS key-log format so Wireshark can decrypt the rig's egress to Google — the fingerprint-preserving way to show "what Google's server actually sees" (real JA3/JA4, HTTP/2 headers, Gemini frames). Wired into **both** egress clients (`keylog.go`: `getTLSClient` direct + `getStdlibClient` proxied). The file decrypts every session → secret, local only; default `data/tls-keys.log` is gitignored (0600). Unlike Burp/MITM it does not re-originate TLS, so the fingerprint is the rig's, not the proxy's. See `docs/DETECTION.md` §9.
  - **Invariant:** when the keylog sets `TLSClientConfig` on the stdlib transport, `ForceAttemptHTTP2` must stay `true`. Without it, net/http drops HTTP/2 and the ALPN extension, which changes the JA3/JA4 being measured. `TestTLSKeyLogKeepsClientHello` guards this.
- **HTTP dumps persisted + trace join**: every `/v1` call gets a 16-hex trace id in its request context (`requireAPIKey` → `trace.go`). It is stored on the `requests` row (`requests.trace_id`) and carried via `ModelConfig.TraceID` into the WebChannel / StreamGenerate upstream calls, so every request captured by the HTTP dump (`debug_http`, on by default) is also written to the **`http_dump_log`** table (full history; distinct from upstream's `http_dumps`, the panel's 200-entry cache) with the same `trace_id` (one prompt → several calls: handshake, long-poll GET, upstream POSTs). Privacy gates match `requests`: `headers` always (credentials redacted), the `at=` XSRF form token masked in every stored body, `body` / `body_decoded` / `text` only with `log_content`, `source_ip` only with `log_client`. Rows expire with `retention_days`. Calls outside a `/v1` request (e.g. the `/app` page fetch for tokens, egress probes) have no trace. `make http-dumps` (`scripts/export_http_dumps.py`) appends them to the **GW-New-Log** tab (append-only by dump id, `request_id` resolved through `trace_id`); GW-Request-Log gains `trace_id` + `http_calls`. Rows before this feature have no trace and can't be backfilled (raw requests were never stored).
- **Wire signals** (`make wire-signals`, `scripts/extract_wire_signals.py`):
  - Reads `data/egress.pcap` + `data/tls-keys.log` and writes one row per rig TLS connection (JA4/JA3, ALPN, SNI, groups, tunnel/egress, ServerHello, bytes, `local_src` (this host's pre-NAT source IP:port, *not* the public/exit IP Google saw), linked request ids) to `data/wire_signals.csv` and the `GW-Wire-Signals` tab.
  - Cleartext handshake only by default, no decryption. Classic pcap only.
  - Connections are attributed to the rig by ClientHello random. Proxy credentials are never written.
  - The `caveat` column flags proxied connections without ALPN, which came from builds before the HTTP/2 fix.
  - **Enriched columns** (`enrich()`, recomputed every run, old rows included): fingerprint family proven from extensions (Chrome = GREASE+ALPS, Firefox = delegated-creds/record-size-limit, Go = no GREASE/ECH + `sig-algs-cert` + hybrid groups `0x11eb`/`0x11ed`), browser/automation markers, TLS-vs-UA consistency, `upstream_ua` (the UA the rig sent upstream, by code path: Chrome 146 default / Firefox 147 with the toggle — a code constant, not on the wire), and a read-only DB join on time + path overlap: linked requests, signed-in/account ids, models requested vs served, outcome classes, downgrades, refusals, latency, chars, requests/min. Overlap linking can attribute one request to several concurrent connections (`concurrent_conns_same_path` shows when); `linked_requests` is therefore an estimate.
  - **Decrypted exact counts** (`--decrypt`, opt-in): uses tshark + the keylog to decrypt the HTTP/2 and fill three exact per-connection columns — `http2_requests` / `processSession_posts` (true request streams on the wire) and `prompts_exact` (each DB prompt assigned to the connection with the nearest decrypted POST, so it sums to the real prompt count, unlike `linked_requests`). One user prompt fans out to several processSession POSTs (streaming + retries), so wire requests ≫ prompts. **This is the one exception to "no decryption": it decrypts solely to COUNT — no prompt, response, header or path is ever stored, only integers.** These three columns sit *outside* `ENRICHED` and are in `STICKY`, so a plain (non-`--decrypt`) run preserves them via `merge()` instead of blanking them. Needs tshark (Wireshark) installed.
  - **Accumulates, never resets:** the tab and the CSV are merged by `conn_id` (the first 16 hex characters of the ClientHello random). New connections are appended, connections seen again are refreshed, and older captures are kept. `tcpdump -w` truncates the pcap on restart, so the tab is the only durable record. `--overwrite` exists but should not be the default. Legacy rows from before `conn_id` existed have a blank `conn_id` and dedup on start_utc + first_hop + sni.

## Key files

| File | Purpose |
|---|---|
| `internal/app/app.go` | Route registration, startup, `http.Server` config |
| `internal/app/server.go` | `/v1/chat/completions`, `/v1/responses` handlers; `recordRequest` |
| `internal/app/gemini.go` | Upstream Gemini protocol (StreamGenerate, payload builder, model table) |
| `internal/app/db.go` | Schema, migrations, `RequestRow`, `insertRequest` |
| `internal/app/admin.go` | Admin REST API (`/admin/api/*`) |
| `internal/app/runtime.go` | `RuntimeConfig` — hot-reloadable settings stored in `kv` table |
| `internal/app/config.go` | Static startup config (`Config`); `defaultConfig()` |
| `internal/app/apikey.go` | API key management and `requireAPIKey` middleware |
| `internal/app/vision.go` | Image/video URL fetch (`fetchImage`) — SSRF surface, no host allow-list yet |
| `internal/app/mcp.go` / `mcp_media.go` | MCP server tools |
| `internal/app/admin_ui/index.html` | Embedded admin frontend (single HTML file, Chart.js inline) |

## Customizations in this fork

All changes are on top of upstream `ce95dda` (v4.29.0).

### Prompt/response/reasoning logging (`log_content`)

When `log_content` is `true` (default in this fork), `recordRequest` persists the full prompt, response, and reasoning chain (CoT) into the `requests` table:

- `requests.prompt_body TEXT` — full prompt text
- `requests.response_body TEXT` — final assistant response text (data URLs stripped)
- `requests.reasoning_body TEXT` — extended thinking chain (`res.Reasoning`), populated only for `-thinking` model variants

Toggle at runtime: Admin panel → Settings → "Log prompt & response bodies".

**Key invariant**: media artifacts (base64 data URLs) are stripped from `response_body` before storage via `stripDataURLs()` to avoid multi-MB blobs in the DB.

### Caller traffic logging (`log_client`)

Modeled on the HTTP layer of an internal sister project (a caller-fingerprinting HTTP service). When `log_client` is `true` (default), `captureClient(r)` in `clientinfo.go` records who called the API:

- `requests.client_ip` / `client_port`: caller IP and TCP peer port (port is 0 when the IP came from a forwarding header)
- `requests.client_ua`: User-Agent
- `requests.client_headers`: JSON of allowlisted headers, including the OpenAI SDK `x-stainless-*` self-description (lang, version, OS, arch, runtime) and `x-goog-api-client`

Credentials (`Authorization`, `x-api-key`, `x-goog-api-key`, `Cookie`) are never on the allowlist; `clientinfo_test.go` enforces this. `trust_proxy` (static config, not runtime) picks the IP source: `""` = TCP peer, `"xff"` = `X-Real-IP` or rightmost `X-Forwarded-For` (honored only from a loopback/private peer, so a direct caller cannot spoof it), `"cf"` = `CF-Connecting-IP`. Filter by caller with `GET /admin/api/requests?client_ip=…`.

Video jobs capture the caller at submit time (`videoJob.client`) because they record after the HTTP request returns. The MCP `generate_video` tool passes `nil` (no caller info on those rows).

These columns are personal data. Treat `data/gemini.db` like any run output: gitignored, local only.

### Derived request signals (`upstream_model_id`, `downgrade`, `refused`)

`recordRequest` also computes three deterministic signals per request (always, not gated on any flag):

- `requests.upstream_model_id` — the 16-hex model build id from the response frame (`extractUpstreamModelID`, `gemini.go`); a finer fingerprint than the display name
- `requests.downgrade` — `""` / `ok` / `rename` / `downgrade` from `classifyDowngrade` (`strict_model.go`), comparing the requested model's `Upstream` against the served name with `foldModelName`. `downgrade` means a silent quota substitution (e.g. requested `gemini-3.6-flash`, served `3.5 Flash-Lite`); `rename` is a confirmed `UpstreamAliases` match (Flash → Hydrogen)
- `requests.refused` — `1` when `looksRefused` (`content_signals.go`) matches a refusal opener in the response text; a cheap heuristic, not a classifier

Older rows (before this was added) are NULL/0. The full T&S classifiers (jailbreak, policy-violation, PII, topic) are **not** inline — run them offline over the logged bodies. Query via the `gemini-db` skill (`downgrades`, `refusals`). See `docs/SIGNALS.md`.

**Backfilling historical rows** (`--backfill-signals`, `backfill.go`): `downgrade` and
`refused` are pure functions of stored columns (`upstream_model`, `response_body`), so
`./gemini-web2api-go --backfill-signals` recomputes them for old rows using the **same**
`classifyDowngrade` / `looksRefused` functions as the live recorder (no SQL reimplementation,
no drift). Idempotent: `downgrade` is only filled where NULL, `refused` only ever flips 0→1;
`--dry-run` reports counts without writing. `upstream_model_id` is **not** backfillable — it
comes from the raw response frame (`res.Raw`), which is never persisted, so it is forward-only.
Stop the server first (one SQLite writer) or run through its own process.

**Exporting to the sheet** (`scripts/export_request_log.py`): mirrors the `requests` table to
the `GW-Request-Log` tab of the research Google Sheet (`SIGNALS_SHEET_ID`), keyed by id, carrying the
captured signals `upstream_model_id` (col F, next to `upstream_model`), `downgrade`, `refused`.
(The separate `Signals (…)` tab is the signal *catalog* from `docs/SIGNALS.md`/`make signals`, not per-request values.) Idempotent full-region rewrite; `--dry-run` to preview.
**Bodies can be filled as we are doing a research - MUST NOT BE BLANK** (`prompt_body`/`response_body`/`reasoning_body`) — special allow list to be pushed to the sheets in case of researches such as this (T&S Rules).
The exporter fills all three: `reasoning_body` is the CoT, taken from the DB column when set, else
extracted from inline `<thinking>…</thinking>` (or `<think>…</think>`) blocks in the response — which
are then stripped from `response_body` so the visible answer and the hidden CoT land in separate
columns. Cells are clipped to the Sheets 50k-char limit (with a truncation marker).

### OSID cookie requirement (ported from upstream v4.31.1)

Since ~2026-11-20 `gemini.google.com` requires the `OSID` cookie. Without it `/app` 302s to
`accounts.google.com/ServiceLogin` and every signed-in account fails at once (switching account
or proxy does not help). Ported from upstream v4.31.1 into our English fork:

- `cookie_pool.go` — `hasCookieName`, `warnMissingOSID` (logs on import, no hard block); `OSID` added to `cookieTemplateOrder`; `explainCookieFailure` names a missing OSID
- `xsrf.go` — `appPageStatusError.MissingOSID` + `appPageError(status, location, cookie)`; `fetchAppPage` uses it; `Error()` appends `(cookie missing OSID)`
- `admin_cookies.go` — `OSID` in `keyCookieWants`; `has_osid` in the account view
- `admin_ui/index.html` — "Missing OSID" badge, `OSID` in `COOKIE_KEYS`, import warning modal
- `README.md` — export via "Copy as cURL" (the only way that includes OSID)

**`__Secure-OSID` is not a substitute.** Our fork is otherwise still at `v4.29.0` + customizations;
this is a selective port, not a full merge of v4.30–v4.32 (see upstream for strict_proxy_binding,
4 Neon models, stream_idle_timeout, direct-path browser headers — not yet ported).

### Proxy credentials from env (`${VAR}` in `proxy`)

`expandProxyEnv` (`proxy.go`) expands `${VAR}` / `$VAR` references in the `proxy`
config value from the process environment before the URL is seeded into the pool.
This keeps the password out of a committable `config.json`:

```json
"proxy": "http://customer-${PROXY_USER}:${PROXY_PASS}@proxy.example.com:7777"
```

with `PROXY_USER` / `PROXY_PASS` set in the environment (not the file). Rules:

- A value with no `$` is passed through unchanged, so literal creds still work.
- An **unset** referenced var is a hard error (logged, pool left untouched) — we never
  expand to an empty `customer-:@host` that would route nothing or leak the direct IP.
- The expanded URL (with the real password) is what lands in the pool and in the
  `kv` seed record inside `data/gemini.db` — same as any panel-added proxy. Local only.
- **Env proxy vars (`HTTP_PROXY`/`HTTPS_PROXY`) are still ignored by the HTTP client**
  (`app.go` `warnEnvProxyIgnored`). Only the `proxy` config field / admin panel route
  upstream traffic. `${PROXY_USER}` works because it is read by *us* into `cfg.Proxy`,
  not by Go's `http.ProxyFromEnvironment`.

Rotating-gateway note: a single pool entry (e.g. `proxy.example.com:7777`) is benched for
`proxy_cooldown_min` after `proxyFailThreshold` (5) consecutive failures, which would
stop all traffic when `fallback_direct` is false. Any success resets the counter, and
each `retry_attempts` pass re-rolls the gateway's exit IP, so transient 1155 rejections
(see below) usually clear on retry. Add a second gateway entry if you ever see the pool
bench itself.

The **1155 / "no content frame" 502** (`gemini.go` `hasContentFrame`): HTTP 200 from
upstream with no answer frame — Gemini's transient rejection, strongly correlated with
exit-IP quality (clean exit ≈ 0 in 60+ reqs; dirty ≈ 9/day), not rate limiting. It is
recorded into proxy health and retried. A clean residential exit is the main lever.

### Files changed from upstream

- `internal/app/db.go` — schema, migrations (logging columns added on all three backends), `RequestRow`, `insertRequest`
- `internal/app/server.go` — `recordRequest` captures bodies, reasoning and caller info when enabled
- `internal/app/clientinfo.go` — `captureClient`, header allowlist, `trust_proxy` IP resolution
- `internal/app/config.go` — `LogContent`, `LogClient` (default `true`), `TrustProxy`; `AnonFirst`/`TemporaryChat` default `true`
- `internal/app/runtime.go` — `LogContent`, `LogClient` in `RuntimeConfig`
- `internal/app/admin.go` — requests endpoint returns body and `client_*` fields, `client_ip` filter
- `internal/app/videos.go`, `gemini_api.go`, `mcp_media.go` — pass caller info to `recordRequest`
- `internal/app/admin_ui/index.html` — Settings toggles for `log_content` and `log_client`
- `internal/app/proxy.go` — `expandProxyEnv`: `${VAR}` expansion in the `proxy` value so creds live in env, not `config.json`
- `internal/app/content_signals.go` — `looksRefused` refusal heuristic; `strict_model.go` `classifyDowngrade`; `gemini.go` `extractUpstreamModelID` — the derived request signals

## Important patterns

**Runtime config**: changes in the admin panel are persisted to `kv('runtime_config')` as a JSON blob and hot-reloaded via `rtCfg()`. Any new `RuntimeConfig` field **must also be added to `RT_GROUPS`** in `admin_ui/index.html`, otherwise the panel's Save button will zero the field (it sends only fields it knows about).

**SQLite migrations**: use `_, _ = conn.Exec(ALTER TABLE ...)` — errors are silently ignored because the column may already exist. This is intentional; see `getDB()`.

**Cookie gate on image inputs**: `/v1/chat/completions` and `/v1/responses` check `hasCookie()` via `rejectUnsupported()` before calling `collectImages()`. `/v1/videos` and `/mcp` do NOT have this gate — they reach `fetchImage()` with only an API key.

**Reasoning chain**: `StreamResult.Reasoning` holds the thinking chain from `-thinking` model variants. It is forwarded to the client as `reasoning_content` in the chat completions response and also stored in `reasoning_body` when `log_content` is enabled.

## Known issues / TODO

- **SSRF**: `fetchImage()` (`vision.go`) has no host allow-list. Any http/https URL supplied by an API caller is fetched server-side. Fix: add `denyPrivateHosts()` check before `net/http GET`. Affects `/v1/videos`, `/mcp generate_image`, and (with a cookie) `/v1/chat/completions`.
- **Admin login brute-force**: no rate limit on `POST /admin/api/login`.
- **Empty admin token**: running without `--admin-token` on `0.0.0.0` opens the entire admin surface.
- **Session survival**: admin sessions persist in SQLite for 7 days and survive token rotation. Fix: `DELETE FROM sessions` on startup.
- **Body read limit**: `io.ReadAll(r.Body)` with no `io.LimitReader` on `/v1/*` handlers (mcp.go correctly uses `LimitReader`).
