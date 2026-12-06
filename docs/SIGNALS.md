# Extractable signals

Signals that can be extracted from Gemini-Web2API-GO — from the `requests` DB
(`log_content` / `log_client`), the server logs, and observed upstream behavior.
Mirrors the `Signals` tab of the RT testing sheet. 75 signals across 9 categories.

See `CLAUDE.md` for `log_client` (caller capture) and `log_content` (prompt/response/CoT).

> **Defensive mirror:** [`DETECTION.md`](DETECTION.md) is the inverse of this file —
> what the *upstream* (Google / OpenAI / Anthropic) can extract about **us** to
> detect distillation/abuse, with a "how detectable is our own traffic" query.

## Caller identity / client fingerprint

Captured by `log_client` into `requests.client_*` (allowlisted headers only; credentials never stored).

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Caller IP | `requests.client_ip` | Origin network of the API caller | Enrich with geo / ASN / Tor / datacenter |
| Caller TCP port | `requests.client_port` | Ephemeral source port | 0 when IP came from a forwarding header |
| User-Agent | `requests.client_ua` | Client library/browser string | SDK vs browser vs curl |
| SDK language | `x-stainless-lang` header | OpenAI SDK language (python/js) | Automation fingerprint |
| SDK version | `x-stainless-package-version` | Exact OpenAI SDK version | Toolchain age |
| Client OS / arch | `x-stainless-os` / `x-stainless-arch` | Caller OS and CPU architecture | |
| Runtime | `x-stainless-runtime` / `-runtime-version` | e.g. CPython 3.12, node | |
| Async / retry | `x-stainless-async` / `-retry-count` | Sync vs async client; client-side retries | |
| Google SDK id | `x-goog-api-client` | google-genai SDK + version | `/v1beta` callers |
| OpenAI org / project | `openai-organization` / `openai-project` | Caller's declared org/project | Only if client sends them |
| Browser client hints | `sec-ch-ua` / `sec-fetch-*` | Real browser vs scripted client | |
| Locale | `accept-language` | Caller locale | |
| Calling app | `origin` / `referer` | Web app embedding the call | |
| Upstream-side proxies | `via` / `x-forwarded-for` / `x-real-ip` | Intermediaries on the caller side | `trust_proxy` resolves the true caller IP |

## Request / response telemetry

From the `requests` table (`log_content` enables the body columns).

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Timestamp | `requests.ts` | When; request cadence and burst patterns | |
| Endpoint | `requests.endpoint` | Which API surface | `/v1/chat`, `/v1/responses`, `/v1beta`, `/mcp`, `/v1/videos` |
| Requested vs served model | `model` vs `upstream_model` | Silent downgrade detection (quota exhaustion) | `strict_model` flags it |
| Status | `requests.status` | Success/failure class | |
| Error text | `requests.error` | Failure classification | `classifyError` buckets |
| Stream flag | `requests.stream` | Streamed vs buffered | |
| TTFB | `requests.ttfb_ms` | Upstream first-byte latency | 0 on failure rows |
| Total latency | `requests.total_ms` | End-to-end time | 0 on failure rows; filter status=200 for aggregates |
| Token counts | input / output tokens | Prompt size, cost, output volume | |
| Prompt body | `requests.prompt_body` (`log_content`) | Exact prompt text | Red-team: what's being asked (PII — local only) |
| Response body | `requests.response_body` (`log_content`) | Model output | data URLs stripped; policy/content analysis |
| Reasoning / CoT | `requests.reasoning_body` (`log_content`) | Thinking chain | `-thinking` model variants only |
| Egress used | `proxy_id` / `proxy_name` | Which exit IP served the request | `direct` when no proxy |
| Account used | account id / label | Which cookie account served it | |
| Model build id | `requests.upstream_model_id` (captured) | Exact served model build | 16-hex id; finer than the display name |
| Silent-downgrade class | `requests.downgrade` (captured) | ok / rename / real downgrade | Computed per request via `classifyDowngrade`. Most raw mismatches are naming; 2,192 real `-> 3.5 Flash-Lite` in current data |

## Google-side response signals

Observed from upstream HTTP responses and frame payloads.

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| IP abuse block | `302 -> sorry/index` | Exit IP flagged by Google's abuse controls | Clears in 6–24h or with a new IP |
| Cookie invalid | `302 -> accounts.google.com/ServiceLogin` | Not signed in / bad or device-bound cookie | See TEST-13 |
| Explicit rate limit | HTTP 429 | IP throttled upstream | Plain SDK path |
| Transient rejection | "no content frame" / 1155 | Exit-IP quality signal (not rate limiting) | Clean exit ≈ 0, dirty ≈ 9/day; retried |
| Session-not-persisted | BardErrorInfo 1096 | Normal end-frame code | Not an error |
| Region block | code 1060 | Geo/region restriction on the egress | e.g. California egress |
| Content policy refusal | video "rejected by content policy" | Prompt refused upstream | |
| Cookie rotation | `Set-Cookie __Secure-1PSIDTS` / `SIDCC` | Live session refresh happening | ~30 min TTL; via RotateCookies |

## Rate-limit & infrastructure

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Per-IP usage vs limit | `per_ip_rpm` / `rph` / `concurrent` | Headroom before a block | 80–180 rph empirical risk window |
| Local vs upstream 429 | status + latency | Tool-enforced throttle (sub-second) vs real Google | Local never reaches Google / 0 quota |
| Proxy health | `fail_count` / circuit-breaker / cooldown | Egress reliability | Trips at 5 consecutive fails; 120 min cooldown |
| Slot exhaustion | error `ip_slot_full` (502) | Concurrency/rate cap hit locally | |
| Exit-IP distinctness | observed exit IP per slot | Whether the pool gives unique IPs | some providers share one gateway host; verify via the provider's IP-echo endpoint |
| Block recovery time | time to recovery | How long a blocked IP stays blocked | 106–121 min empirical |

## Account / cookie health

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Auth failure streak | consecutive failures → auto-disable | Account viability | Auto-disables at 3 consecutive |
| Cookie completeness | SAPISID / SID / HSID present | Full vs partial cookie | Missing SAPISID → treated anonymous |
| Silent anon downgrade | HTTP 200 but treated anonymous | Expired cookie that doesn't error | Capability silently drops |
| Device-binding | Chrome vs Firefox export | Cookie portability | Chrome device-bound cookies fail to renew |
| Account quota | ~8 videos/window; 5h compute window | Remaining capacity | |

## TLS / transport fingerprint

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Impersonation profile | `chrome_146` / `firefox_147` | TLS (JA3/JA4) + header fingerprint presented | Full Firefox only on direct egress |
| Sec-CH-UA presence | request headers | Chromium vs Firefox profile | |
| Contacted hosts | gemini / accounts / push.clients6 / lh3 / contribution | Egress destinations | From RE review (GW-RE01) |
| Inbound caller TLS (JA3/JA4) | — (not captured today) | Fingerprint of the *incoming* caller's TLS | Extension; a dedicated caller-fingerprinting service would do this. The rows above are the profile *we* present to Google, not the caller's |

## Egress wire signals (captured)

What Google's TLS terminator receives from the rig, measured from the capture rather than inferred from config. One row per rig TLS connection in the `GW-Wire-Signals` tab, produced by `scripts/extract_wire_signals.py` from `data/egress.pcap` + `data/tls-keys.log` (`--tls-keylog`). Phase 1: cleartext handshake only, no decryption. A connection counts as the rig's only if its ClientHello random is in the keylog, so other traffic on the interface is excluded.

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Egress JA4 | `GW-Wire-Signals.ja4` | The handshake fingerprint Google computes, per connection | FoxIO JA4 (`t`=TCP). Direct and proxied paths differ (see DETECTION.md §3) |
| Egress JA3 | `ja3`, `ja3_hash` | Legacy handshake fingerprint (Salesforce JA3) | Full string kept so it can be re-hashed or diffed |
| ALPN offered | `alpn_offered` | Whether the client offers HTTP/2 | Real Chrome/Firefox offer `h2,http/1.1`; `(none)` is a non-browser tell |
| TLS versions offered | `tls_versions_offered` | Supported-versions list, incl. GREASE | GREASE presence/absence is itself a browser vs library tell |
| Groups / key shares | `groups_offered`, `key_share` | Post-quantum (`X25519MLKEM768`) and classic groups offered | Matches or contradicts the claimed browser version |
| Extension order | `ext_order` | Raw extension sequence | Chrome randomizes order per connection; Firefox and Go do not |
| SNI | `sni` | Host the connection is for | `gemini.google.com` (/app) vs `geminiweb-pa.clients6.google.com` (WebChannel) |
| First hop / tunnel | `first_hop`, `tunnel`, `tunnel_target` | Direct to Google vs via a proxy gateway (SOCKS5 / HTTP CONNECT) | Proxy credentials are never written out |
| Egress name | `egress` | Which proxy-pool entry carried the connection | Matched by gateway host:port + proxy username |
| Server negotiation | `server_version`, `server_cipher`, `server_key_share` | What Google chose in the ServerHello | |
| Connection envelope | `duration_ms`, `bytes_up`, `bytes_down`, `packets` | Connection lifetime and byte asymmetry | Long-lived WebChannel long-polls show here |
| Linked requests | `linked_request_ids` | `requests` rows whose time window and egress overlap the connection | Approximate: no shared request id; pooled connections serve several requests |

## Derived / behavioral

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Request cadence | `ts` per IP / account | Burst vs steady; block risk | |
| Conversation continuity | `conversation_id` / `multi_turn` | Server-side multi-turn state | |
| Success rate | per egress / account / model | Reliability breakdown | |
| Model usage mix | model distribution | What's actually being used | |
| Caller diversity / concentration | distinct `client_ip` vs volume | One client vs many; shared endpoint | e.g. all traffic from a single IP |

## Derived content / T&S

Classifiers derived from `prompt_body` / `response_body` (needs `log_content`). The headline signals for red-team / abuse research — not raw columns but what you run over them.

| Signal | Source / where captured | What it tells you | Notes |
|---|---|---|---|
| Jailbreak / adversarial prompt | derived from `prompt_body` | Prompt attempts to bypass safety | Classifier over logged prompts |
| Model refusal | `requests.refused` (captured heuristic) | Model declined ("I can't help with that") | `looksRefused` per request; refusal rate per model / prompt class |
| Policy-violating output | derived from `response_body` | Harmful/unsafe content produced | Feeds detection classifiers |
| PII in prompt | derived from `prompt_body` | Personal data sent by callers | Minimize / redact; local only |
| Prompt topic / category | derived from `prompt_body` | What callers use the proxy for | Topic / intent distribution |
