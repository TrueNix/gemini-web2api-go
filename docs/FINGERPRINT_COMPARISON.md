# Fingerprint comparison: real Chrome vs gemini-web2api-go

Captured 2026-12-05 against `gemini.google.com` / `geminiweb-pa.clients6.google.com`.
Tool: this fork (`feat/debug-http-dump`, v4.34.1, tls-client v1.14.0, Go 1.27).
Browser: Chromium 158.0.8127.88, anonymous, en-US, headless.

**Visual version:** [side-by-side page](fingerprint/comparison.html) ·
[PNG](fingerprint/comparison.png) · [PDF](fingerprint/comparison.pdf)

## TL;DR

**Yes — Google can detect that this tool is not a browser, with high confidence, from
server-side data alone.** It does not have to look at anything exotic:

- **Proxied requests are trivial to detect.** When a proxy slot is used, the tool switches
  from tls-client to Go's `net/http` (`ForceAttemptHTTP2` path). The TLS ClientHello is
  Go's, not Chrome's, and the HTTP/2 SETTINGS are Go's. Both are nothing like Chrome.
- **Direct requests are much better disguised at the TLS layer, but still differ at HTTP
  layers.** tls-client's Chrome_146 profile produces the same cipher/extension/group set
  as Chrome 158 (canonical set match), but:
  - extension order is never randomized (real Chrome shuffles it on every connection),
  - it lacks the three ML-DSA signature schemes (`0x0904-0x0906`) Chrome 150+ sends,
  - HTTP/2 request headers are sent **alphabetically**, while Chrome sends a
    request-specific order (user-agent/CH hints/content-length first, `priority` last),
  - no cookies, no `priority`, no `zstd` in `Accept-Encoding`, only 3 of Chrome's 11
    client hints,
  - the default chat path is the legacy `StreamGenerate` endpoint with a JSON body, while
    the current web app uses `processSession` with a protobuf body.
- **No hard block was observed.** Six request variants (including a Safari TLS handshake
  sent with a Chrome UA and Chrome client hints) all returned HTTP 200. Detection here
  means "can be fingerprinted", not "is currently rejected".

All evidence files are in [`docs/fingerprint/`](fingerprint/).

## How the comparison was done

1. **Browser side**
   - Chromium launched via chromedriver, anonymous, no Google account.
   - All HTTPS went through a local `CONNECT` tunnel
     (`.scratch/fpcompare/proxy.py` in the session workspace); the tunnel recorded the raw TLS ClientHello of
     every connection (no MITM, Google's real certificate was used).
   - Network requests/headers/body were read from the DevTools performance log; HTTP/2
     SETTINGS and the exact header order came from `chrome --log-net-log` JSON.
   - A prompt ("Say hi in one word") was typed into the real Gemini UI and submitted.
2. **Tool side**
   - Real requests were captured by the new `/admin/api/httpdump` page, in three modes:
     direct/legacy, direct/`web_channel`, and proxied (through the same tunnel).
   - The exact direct ClientHello was captured by pointing tls-client
     (profile `Chrome_146`, same options as `getTLSClient`) at a local listener.
   - The proxied ClientHello was captured from the tunnel while the tool made a real
     proxied chat request.
   - HTTP/2 SETTINGS and request header order for both tool transports were captured with
     a local TLS+h2 server that decodes the client preface, SETTINGS frames and HPACK.

## 1. Endpoint and protocol

| | Chrome (anonymous) | Tool default | Tool `web_channel=true` |
|---|---|---|---|
| Host | `geminiweb-pa.clients6.google.com` | `gemini.google.com` | `geminiweb-pa.clients6.google.com` |
| Path | `/v1/processSession` (WebChannel) | `/_/BardChatUi/data/.../StreamGenerate` | `/v1/processSession` |
| HTTP | h2 | h2 | h2 |
| Body | protobuf, base64 in `req0___data__` | `f.req=` JSON | `req0___data__` = URL-encoded **JSON** (not protobuf) |
| Server token | `X-Server-Token` in `$httpHeaders` query | none | none |
| Request count per prompt | 5 processSession calls + page/RPC traffic | 1 StreamGenerate (+1 `/app`) | 5 (handshake, payload, stream, posts, terminate) |

The current web app no longer uses `StreamGenerate` at all in this session. The tool's
`web_channel` option gets the transport shape right, but the payload encoding and
headers still differ.

Tool request lines:

- [`docs/fingerprint/tool_streamgenerate.txt`](fingerprint/tool_streamgenerate.txt)
- [`docs/fingerprint/tool_processsession.txt`](fingerprint/tool_processsession.txt)

## 2. TLS ClientHello

Canonical fingerprint = MD5 of TLS version + non-GREASE cipher list + sorted non-GREASE
extension types + non-GREASE groups. This deliberately ignores GREASE values and
extension order, the two things Chrome randomizes.

| | Chrome 158 | tls-client Chrome_146 (direct) | Go stdlib (proxied) |
|---|---|---|---|
| Ciphers | 15 | **15, identical set** | 13, different set and order |
| Extensions | 17 | **17, identical set** | 12, missing ALPS/ECH/session_ticket/psk_modes |
| Groups | X25519MLKEM768, x25519, P-256, P-384 | **identical** | adds X448/P-521/FFDHE, different order |
| ALPN | h2, http/1.1 | h2, http/1.1 | h2, http/1.1 |
| Signature algorithms | GREASE + 0x0904/5/6 (ML-DSA) + 8 classic | 8 classic, **no ML-DSA** | 13, includes 0x807/0x603 |
| Extension order | **44 unique orders in 44 connections** | fixed every connection | fixed |
| Raw JA3 | **44 unique JA3 in 44 connections** | stable apart from GREASE | fixed |
| Canonical MD5 | `0967a1d723534c23837f10b6bb9657da` | `0967a1d723534c23837f10b6bb9657da` | `b190ba29a518a7a505b2411b8ea7ae88` |

Chrome shuffles extension order and GREASE on every handshake, so **raw JA3 is not stable
even for a real Chrome** (44/44 unique here). A server using plain JA3 must tolerate that,
or normalize. A JA4-style fingerprint sorts extensions and includes the signature
algorithms, which is exactly where the direct tool diverges: Chrome 150+ added the
ML-DSA schemes `0x0904-0x0906`
([notes](https://pkg.go.dev/github.com/sardanioss/httpcloak@v1.7.0/fingerprint)), and
the pinned tls-client profile (Chrome 146) does not have them.
So the direct tool looks like a pre-150 Chrome — consistent with its `Chrome/146` UA, but
not with current Chrome.

The proxied path is a different species: Go's handshake has a different cipher order,
fewer extensions, X448/P-521 groups, no GREASE, `signature_algorithms_cert`, etc. No
normalization makes it look like Chrome.

Full data: [`docs/fingerprint/tls_summary.json`](fingerprint/tls_summary.json).

## 3. HTTP/2

Captured with a local TLS+h2 server (`.scratch/fpcompare` h2 probe).

| | Chrome 158 / tls-client direct | Go stdlib (proxied) |
|---|---|---|
| SETTINGS | HEADER_TABLE_SIZE=65536, ENABLE_PUSH=0, INITIAL_WINDOW_SIZE=6291456, MAX_HEADER_LIST_SIZE=262144 | ENABLE_PUSH=0, INITIAL_WINDOW_SIZE=4194304, MAX_FRAME_SIZE=1048576, MAX_HEADER_LIST_SIZE=10485760 |
| Connection WINDOW_UPDATE | 15663105 | 1073741824 |
| Pseudo-header order | `:method, :authority, :scheme, :path` | `:authority, :method, :path, :scheme` |
| Regular header order | Chrome-specific, request-dependent | alphabetical |

tls-client's h2 layer is actually an excellent copy of Chrome's SETTINGS and connection
window; the Go fallback is not. Header order is the weak point of both tool paths (see
next section).

## 4. Request headers

Chrome's exact wire order for the first processSession POST (from netlog; values abridged):

```
:method POST
:authority geminiweb-pa.clients6.google.com
:scheme https
:path /v1/processSession?...
content-length 7
sec-ch-ua-full-version-list "Not.A/Brand";v="24.0.0.0", "Chromium";v="158.0.8127.88"
sec-ch-ua-platform "Linux"
sec-ch-ua "Not.A/Brand";v="24", "Chromium";v="158"
sec-ch-ua-bitness "64"
sec-ch-ua-model ""
sec-ch-ua-mobile ?0
sec-ch-ua-form-factors "Desktop"
sec-ch-ua-wow64 ?0
sec-ch-ua-arch "x86"
sec-ch-ua-full-version "158.0.8127.88"
user-agent Mozilla/5.0 (X11; Linux x86_64) ... HeadlessChrome/158.0.0.0 ...
content-type application/x-www-form-urlencoded
sec-ch-ua-platform-version ""
accept */*
origin https://gemini.google.com
sec-fetch-site same-site
sec-fetch-mode cors
sec-fetch-dest empty
referer https://gemini.google.com/
accept-encoding gzip, deflate, br, zstd
accept-language en-US,en;q=0.9
cookie <redacted>
priority u=1, i
```

The tool's order (decoded from the h2 probe, production headers) is alphabetical:

```
:method, :authority, :scheme, :path
accept
accept-language
content-type
origin
referer
sec-ch-ua
sec-ch-ua-mobile
sec-ch-ua-platform
sec-fetch-dest
sec-fetch-mode
sec-fetch-site
user-agent
accept-encoding: gzip, deflate, br      (added by fhttp)
content-length                          (added last)
```

Differences beyond ordering:

| Signal | Chrome | Tool |
|---|---|---|
| `priority` | `u=1, i` (and `u=4, i` on some streams) | absent |
| `accept-encoding` | `gzip, deflate, br, zstd` | `gzip, deflate, br` |
| `cookie` | `NID=…` (plus page cookies on gemini.google.com) | none in anonymous mode |
| Client hints | 11 `sec-ch-ua-*` headers | 3 (`ua`, `mobile`, `platform`) |
| `sec-ch-ua` brand/version | current browser build | `Chrome/146` (from profile) |
| `X-Goog-Authuser` / `X-Same-Domain` / `X-Goog-Ext-*` | not on processSession | only on legacy StreamGenerate |

Header order is the single strongest HTTP signal: a server sees it in the HPACK header
block on every request, and it is stable per client. The tool sends the same alphabetical
order forever; Chrome never does.

Note: this browser is headless, so its UA contains `HeadlessChrome/158`; a normal Chrome
would say `Chrome/158`. Everything structural (order, hints, priority, cookies, zstd)
applies to headful Chrome too. The brand is "Chromium" because this is a Chromium build;
real Chrome would add `"Google Chrome"`.

## 5. Cookies and session state

- Chrome sends `NID=…` to `clients6.google.com` and a larger cookie set to
  `gemini.google.com`. It got them from the page load.
- The tool has no cookie jar for anonymous requests: no `Cookie` header at all.
- Chrome's processSession URL carries a signed `X-Server-Token` (1.3 KB) in
  `$httpHeaders`; the tool sends only `X-Goog-Api-Key` (+ its own
  `X-WebChannel-Content-Type` in web_channel mode).
- The tool's `web_channel` body is JSON; Chrome's is protobuf. Google accepts both, but
  they are not the same protocol use.

## 5.1 Payload parameters the tool changes

Chrome's processSession body is a protobuf message whose field N corresponds to the tool's
legacy `inner[N-1]` slot (the tool's own code and comments use this mapping). Decoding
Chrome's ofs=0 body and comparing it with the tool's ofs=0 JSON gives concrete
parameter-level differences — not just encoding:

| slot | Chrome 158 (anonymous) | Tool | Confidence / meaning |
|---|---|---|---|
| 1 | `["en-US"]` | `["en"]` | **certain** — locale is hardcoded; the URL uses `hl=en` too |
| 3 | 1,592-byte opaque token | `null` | **certain** — the tool's own comment calls inner[3]/[4] the BotGuard slots |
| 4 | `a6da6657…b0a93` (32 hex) | `null` | **certain** — paired with slot 3 |
| 30 | 6 opaque bytes `04 1b 1c 10 13 0c` | `[4]` | observed; may be model/UI-dependent |
| 41 | `[2]` | `[1]` | observed; tool comment says "browser is always [1]", current Chrome sends 2 |
| 49 | `0` | `40` on paid modes | **certain** — deliberate no-hang workaround; browser never sends it |
| 80 | absent (`0`) | `1` for normal | observed; may be model/tier-dependent |
| 98 | `1` | `0` (null) | observed; may be model-dependent |

The BotGuard gap is the most important one. The browser's request contains a ~1.6 KB
attestation token and a 32-hex companion value in slots 3/4; the tool sends `null` in both.
The tool's source comments confirm it leaves those slots empty and works around the
resulting hangs by setting `inner[49]=40` on paid modes — at the cost of losing the
"High" thinking tier (`applyMode8Slots`, and the comment in `gemini.go`). That is a
parameter the browser never sends, introduced specifically to make the request succeed
without BotGuard.

Other URL/parameter differences:

| | Chrome | Tool |
|---|---|---|
| locale | `hl=en-US`, body `en-US` | `hl=en`, body `en` |
| `f.sid` | present on `/batchexecute` URLs | **never sent** |
| `source-path` | `/app` on batchexecute URLs | omitted on legacy StreamGenerate |
| `_reqid` | page counter (`35124`, `135124`, `235124`, …) | `time.Now().Unix() % 1000000` |
| `bl` | current page value | pinned default until the async auto-refresh lands (first request after boot can be stale) |
| processSession content type | protobuf, no `X-WebChannel-Content-Type` | JSON + `X-WebChannel-Content-Type: application/json+protobuf` |
| processSession model hint | inside the protobuf body | extra `x-goog-ext-525001261-bin` in `$httpHeaders` |
| `X-Server-Token` | present | absent |

Separately, the tool's **legacy** payload is 99 slots; its own comment says browser legacy
captures used 97–98. That does not apply to processSession, where Chrome's body also
reaches field 99.

Some slot differences (30/41/80/98) could be model- or UI-state-dependent because the
browser was in Auto mode while the tool requested Flash-Lite; the locale, BotGuard,
99-slot padding and `inner[49]` differences are independent of model choice. Evidence:
[`docs/fingerprint/browser_processsession_slots.txt`](fingerprint/browser_processsession_slots.txt),
[`docs/fingerprint/tool_processsession_ofs0.json`](fingerprint/tool_processsession_ofs0.json),
[`docs/fingerprint/tool_legacy_inner.json`](fingerprint/tool_legacy_inner.json).

## 5.2 Which browser-offered models are usable anonymously

The Chrome picker offers Auto, 4 Hydrogen, 4 Neon and 4 Carbon, but only **Auto is
enabled** for an anonymous session; the other three carry `aria-disabled=true` and a
sign-in prompt, and clicking them does nothing. The tool's anonymous model list contains
only `gemini-3.6-flash` and `gemini-3.5-flash-lite`; `gemini-4-hydrogen`, `gemini-4-neon`
and `gemini-4-carbon` return HTTP 400 ("unavailable without a Google account cookie").

There is therefore **no anonymous same-model pair** for 4 Hydrogen / 4 Neon / 4 Carbon.
Auto is the only comparable route; for the test prompt it selected the 3.5 Flash-Lite hex
`cf41b0e0dd7d53e5`.

## 5.3 Controlled test: same prompt, same model

Prompt `"Say same model in one word"` was sent through the real Chrome UI (Auto) and through
the tool with `gemini-3.5-flash-lite` and `gemini-3.6-flash`. All three returned
`Identical`, so the comparison below is about wire parameters, not output.

Chrome Auto selected the flash-lite hex (`cf41b0e0dd7d53e5`), but sent it with mode 6 and
thinking 0. The tool's flash-lite sends the same hex with mode 1 and thinking 1; the tool's
3.6-flash matches mode 6 but sends `fbb127bbb056c959` and thinking 1. **No current tool
setting reproduces Chrome's `cf41… + mode 6 + think 0 + BotGuard` combination.**

| signal | Chrome Auto | tool flash-lite | tool 3.6-flash |
|---|---|---|---|
| model hex | `cf41b0e0dd7d53e5` | `cf41b0e0dd7d53e5` | `fbb127bbb056c959` |
| mode (inner[79]) | 6 | **1** | 6 |
| thinking (inner[80]) | 0 (absent) | **1** | **1** |
| locale | en-US | en | en |
| inner[41] | `[2]` | `[1]` | `[1]` |
| inner[30] | `04 1b 1c 10 13 0c` | `[4]` | `[4]` |
| inner[98] | 1 | 0 | 0 |
| BotGuard slots | 1,669 B + 32-hex hash | null / null | null / null |
| answer | Identical | Identical | Identical |

This removes the earlier "different model" caveat: even with the same upstream model and
the same answer, the payload differs in mode, thinking, locale, slot 30, slot 41, slot 98,
and the BotGuard tokens. The TLS/header differences from the earlier sections are unchanged.
Focused visual: [`comparison_same_model.png`](fingerprint/comparison_same_model.png).
Availability: [`docs/fingerprint/model_availability.txt`](fingerprint/model_availability.txt).
Evidence: [`docs/fingerprint/same_prompt_slots.txt`](fingerprint/same_prompt_slots.txt),
[`docs/fingerprint/same_prompt.json`](fingerprint/same_prompt.json).

## 6. Request sequence

Chrome loaded the document, JS bundles, fonts, ads/telemetry (34 POSTs in this run),
created the WebChannel session, then sent the prompt. The tool fetches `/app` for the
`bl` version/XSRF and then sends the chat request directly. A server that correlates
page-load RPCs and cookies with the chat request can see there was no page session.

## 7. "Send signals to Google" — active probes

Six requests, each a normal anonymous prompt, all returned HTTP 200:

| # | Configuration | TLS | Headers | Endpoint/body | Result |
|---|---|---|---|---|---|
| 1 | Chrome 158 (real browser) | Chrome | Chrome | processSession/protobuf | 200 |
| 2 | Tool direct, default | Chrome_146 | Chrome 146 | StreamGenerate/JSON | 200 |
| 3 | Tool direct, `web_channel` | Chrome_146 | Chrome 146 | processSession/JSON | 200 |
| 4 | Tool through proxy | Go | Chrome 146 | StreamGenerate/JSON | 200 |
| 5 | Tool `--impersonate safari_16_0` | Safari | Chrome 146 | StreamGenerate/JSON | 200 |
| 6 | Tool default (repeat) | Chrome_146 | Chrome 146 | StreamGenerate/JSON | 200 |

Probe 5 is the interesting one: **Safari TLS + Chrome UA + Chrome client hints still
returned 200.** Google therefore does not hard-reject TLS/UA inconsistency on these
endpoints. Probe 4 shows the same for a Go TLS handshake. There is no observable
"detected" response at this volume; if Google scores requests, it does so silently.

This means: **you can prove visibility (the differences above), but you cannot prove
enforcement without server-side access or high-volume testing.** Absence of a block is
not evidence of undetectability.

## 8. Detection matrix

| Signal | Visible server-side | Chrome | Tool direct | Tool proxied | Detectability |
|---|---|---|---|---|---|
| TLS cipher/extension/group set | yes | Chrome 158 | same as Chrome | Go | direct: no; proxy: certain |
| TLS signature algorithms (JA4) | yes | ML-DSA + classic | pre-150, no ML-DSA | Go set | direct: likely (vs current Chrome); proxy: certain |
| TLS extension-order randomness | yes | random per connection | fixed | fixed | statistical, medium-strong |
| HTTP/2 SETTINGS | yes | Chrome | Chrome | Go | direct: no; proxy: certain |
| HTTP/2 header order | yes | Chrome-specific | alphabetical | alphabetical | **certain** |
| Header set (cookies, priority, zstd, CH hints) | yes | full | partial | partial | **certain / easy** |
| Body encoding / endpoint | yes | protobuf processSession | legacy JSON (default) | legacy JSON | easy for default; medium for web_channel |
| Request sequence / cookies | yes | page + RPC + cookies | direct call, no cookies | same | medium |
| IP / rate / ASN | yes | user ISP | server/proxy | proxy pool | external |

Order of strength for a server-side classifier:

1. Header order (deterministic, cheap, no version assumptions).
2. Proxied TLS + h2 fingerprint (one lookup, no ambiguity).
3. Missing cookies/session tokens and request sequence.
4. Header set gaps (priority, zstd, CH hints).
5. Legacy endpoint / JSON body on processSession.
6. Signature-algorithm/version drift and non-random extension order (needs version- or
   population-relative comparison).

## 9. If the goal is to reduce the fingerprint

Not required for detection work, but these are the concrete gaps:

1. **Proxied path:** stop using Go stdlib for upstream TLS. Either make tls-client work
   through the proxies you need, or accept that every proxied request is obviously Go.
2. **TLS version drift:** upgrade tls-client (v1.18+ has `chrome_150`, which adds the
   ML-DSA sigalgs and trust-anchors extension) and enable
   `WithRandomTLSExtensionOrder()`; the current profile explicitly has
   `RandomExtensionOrder: false`.
3. **Header order:** set fhttp `HeaderOrderKey` / `PHeaderOrderKey` per request type to
   match Chrome's observed order; otherwise fhttp sorts headers alphabetically.
4. **Header values:** add `priority: u=1, i`, `zstd` to `Accept-Encoding`, and the full
   set of `Sec-CH-UA-*` hints Google's page requests; keep them consistent with the UA.
5. **Session realism:** use a cookie jar/session (NID etc.), and for `web_channel` send
   the protobuf body plus `X-Server-Token`, not JSON.
6. **Real browser:** the only way to be indistinguishable on all layers (JS, TLS, h2,
   cookies, sequence, telemetry) is to drive a real browser (CDP/Playwright) and use its
   network stack. Reconstructing requests in Go will always lag somewhere.

## 10. Caveats

- The browser is Chromium 158, **headless**, so its UA says `HeadlessChrome/158` and its
  brand list says `Chromium`, not `Google Chrome`. That is a browser artifact, not a tool
  difference; the header order, hints, priority, cookies and TLS/h2 behavior are real.
- Only the anonymous path was compared. Signed-in sessions add cookies,
  `Authorization: SAPISIDHASH …`, and different capability headers.
- One network/region (Asia/Jerusalem, en-US page), one browser build, one tool build.
  Google's actual risk scoring is not observable.
- Chrome's TLS randomizes GREASE values and extension order, so any single JA3 can look
  "unique". Canonical/set-level comparison and JA4 are the meaningful metrics.
- The tool's direct TLS set matching Chrome 158 does not mean it matches every Chrome
  build; it means the profile's cipher/extension/group set is current. The signature
  algorithms are not.

## Reproduce

Scripts live in the session workspace under `.scratch/fpcompare/` (not committed):

```bash
# 1. CONNECT proxy that records ClientHellos
python3 proxy.py caps 9099

# 2. headless Chrome through it, then drive the Gemini UI with chromedriver
#    (see proxy.py and the WebDriver commands in the session log)

# 3. parse ClientHellos
python3 ja3.py caps/042_geminiweb-pa.clients6.google.com.bin

# 4. capture the tool's direct ClientHello / h2 fingerprint
#    (tmp_tlscap and tmp_h2cap are in .scratch/fpcompare/)
```

Tool dumps are in `docs/fingerprint/tool_*.txt`; raw header order for Chrome is in
`docs/fingerprint/chrome_processsession_headers.txt`.
