# Provider-side detection signals (distillation / abuse)

The defensive mirror of [`SIGNALS.md`](SIGNALS.md). That file catalogs what *this
tool* can extract from `gemini.google.com`. This file catalogs what *Google*
(and OpenAI / Anthropic, by analogy) can extract about **us** — the signals an
upstream abuse or model-protection team uses to detect that an account is being
used to harvest model outputs for **distillation** (training a student model on a
teacher's responses).

Purpose is the same as the rest of the rig: understand the threat surface to
build detection for it. For a T&S researcher this doc answers two questions —
*which of our behaviors are detectable from the provider side*, and *how
detectable is the traffic we've already generated* (see
[§8, measured](#8-measuring-our-own-detectability-run-it-yourself)).

> **The core asymmetry.** Distillation detection is **probabilistic and
> account-graph-centric, not single-request**. No single query looks like theft;
> detection comes from *aggregation* across requests, accounts, egress IPs, and
> output content over time. OpenAI states it uses "request-level and account-level
> signals" plus "layered heuristics"
> ([OpenAI](https://openai.com/index/combatting-adversarial-distillation/));
> Anthropic describes "classifiers and behavioral fingerprinting" over API traffic
> ([Anthropic](https://www.anthropic.com/news/detecting-and-preventing-distillation-attacks)).
> So the defensive lens is: *which aggregate patterns does a harvesting rig
> produce that honest traffic does not?*

Legend for the **This rig** column: 🔴 trips loudly · 🟠 partial / mitigable ·
🟢 low exposure · ⚪ not applicable.

---

## 1. Account & identity-graph signals

The highest-signal category for a cookie-pool harvester, because one Google
account is deliberately spread across many egress points.

| Signal | How the provider computes it | This rig |
|---|---|---|
| **Exit-IP fan-out per account** | distinct exit IPs seen for one account in a window. A USPTO account-sharing patent uses a literal threshold (~12 IPs) ([patent](https://image-ppubs.uspto.gov/dirsearch-public/print/downloadPdf/11082426)) | 🔴 Our cookie-pool × proxy-pool design *is* this signature. `pickProxyPreferring`'s own comment flags it. Measured: `phone-cookie-2` egressed from **12 gateway entries**, `lark-1` from **8** — and each gateway is a *rotating* residential gateway, so the true distinct-exit count per account is far higher (see §8). |
| **Geo / ASN dispersion per account** | distinct countries / regions / ASNs an account logs in from | 🟠 Trips when exits span regions; the paused `exit_ip` feature (sticky sessions + ip-api ASN probe) is what would let us *pin* one account to one geo and measure this. |
| **Identity / payment graph** | shared device, recovery email, phone, billing linking a cluster of accounts | 🟢 Low — cookie accounts, no payments on the rig. But the account *creation* fingerprint still links them. |
| **Coordinated account behavior** | accounts that sample the same prompt space in lockstep | 🟠 Trips if the account pool runs the same eval batch on a schedule. |
| **Concurrent same-account sessions** | one account answering from two IPs at the same instant (physically impossible for a human) | 🔴 Pooled concurrency can do exactly this. |

## 2. Network / egress signals

| Signal | Mechanism | This rig |
|---|---|---|
| **Datacenter vs residential vs hosting ASN** | IP intelligence on the exit (`is_hosting` / `is_proxy` flags, as ip-api returns) | 🔴 **Direct egress is the worst case** — measured **70.7%** of our traffic went direct (home/DC IP straight to Google). This is the exact field the `exit_ip` feature captures, so we'd be *measuring the signal Google scores us on*. |
| **Known-proxy-pool membership** | commercial residential-proxy ranges are themselves fingerprinted and sold-list-tracked | 🟠 Commercial rotating residential proxy exits may already sit on provider suspicion lists. |
| **Residential-proxy rotation cadence** | an IP that serves one "user" for ~30s then never again | 🔴 A rotating gateway produces this pattern unless sticky sessions pin the exit. |
| **1155 / "no content frame" correlation** | upstream already rejects dirty exits (our [`hasContentFrame`](../internal/app/gemini.go) 502s) | 🟠 These rejections are Google's *visible* exit-quality signal; the invisible one is the account-level score they feed. |

## 3. Session / client-fingerprint signals — *most relevant, because we scrape the web app, not the API*

| Signal | Mechanism | This rig |
|---|---|---|
| **TLS (JA3 / JA4) ↔ User-Agent consistency** | the handshake must match the claimed browser | 🔴 **Known gap.** Over a proxy, Google sees **Go stdlib's JA3** (see [`client.go`](../internal/app/client.go) `getStdlibClient`), while our headers claim Chrome 146. That UA/JA3 mismatch is a classic automation tell. The direct path uses tls-client (`chrome_146`) and is closer, but the proxied path — where we most want cover — is the leaky one. |
| **`Sec-Fetch-*` / header-order coherence** | real Chrome emits a specific header set and order | 🟠 The upstream **v4.32 direct-path browser-header fix is not yet ported** (see `CLAUDE.md`), so the direct path can leak a `Go-http-client` UA and wrong `Sec-Fetch-Site`. |
| **Cookie / session coherence (OSID)** | device-bound session tokens, session continuity | 🟠 We port `OSID` (required since ~2026-11-20), but a session that never matches a real browser's telemetry is still anomalous. |
| **Missing client-side telemetry** | the web app expects beacons / timing the automation never sends | 🔴 Browser-protocol scrapers omit these by construction. |

## 4. Behavioral / query-pattern signals

| Signal | Mechanism | This rig |
|---|---|---|
| **Query diversity / input-space coverage** | honest users repeat similar asks; extractors **sample broadly to cover the space** — the defining distillation footprint. Targeted by query-stream detectors (PRADA, SEAT) and a 2026 benign-calibrated detector ([arXiv 2606.05725](https://arxiv.org/pdf/2606.05725)) | 🔴 Eval-batch harvesting (uniform templates across a topic grid) is the textbook pattern. |
| **Timing regularity** | humans pause; schedulers are uniform | 🟠 Our retry/scheduler cadence is machine-regular. |
| **Output-token profile** | sustained high *output*-token pull with low input ("I want your outputs, not a conversation") | 🟠 Visible in our `output_tokens` column; a harvesting workload skews high. |
| **API-to-product usage ratio** | lots of generation, no corresponding product interaction | 🔴 The rig does pure generation. |

## 5. Content & output signals — *survive even if §1–4 are perfected*

| Signal | Mechanism | This rig |
|---|---|---|
| **Output watermarking (SynthID-Text)** | a statistical watermark detectable with the provider's secret key | 🔴 **Biggest invisible exposure.** Per ETH Zürich, SynthID-Text appears in the **Gemini app/web experience** and was *not* found in the 1.5 *API* ([ETH SRI](https://www.sri.inf.ethz.ch/blog/probingsynthid), [Nature](https://www.nature.com/articles/s41586-024-08025-4)). **We harvest the web app**, so our collected outputs may carry this watermark — a student trained on them can inherit "watermark basins" ([arXiv 2610.37266](https://arxiv.org/pdf/2610.37266)). Nothing in the rig detects or strips it. |
| **Stylometric similarity** | post-hoc provenance on the *trained student*; OpenAI reportedly found DeepSeek ~74.2% style-similar to ChatGPT ([summary](https://arapackelaw.com/intellectual-property/chinese-deepseek-distillation/)) | ⚪ Acts on the student model, not our traffic. |
| **CoT-trace harvesting** | eliciting reasoning to build reasoning-distillation data is itself flagged; providers now rewrite / bind traces ([Anthropic](https://www.anthropic.com/news/detecting-and-preventing-distillation-attacks), [arXiv 2602.15143](https://arxiv.org/html/2602.15143v2)) | 🟠 Relevant now that we capture `<thinking>` CoT into `reasoning_body`. |
| **Canary / honeypot responses** | providers seed traceable outputs; a student reproducing them proves training-on-outputs ([arXiv 2606.15810](https://arxiv.org/pdf/2606.15810)) | 🟠 Undetectable from our side by design. |

## 6. Academic extraction-detection methods (for reference)

Defensive techniques the literature proposes, which a provider may deploy:

- **Query-stream monitors** — PRADA, SEAT: flag accounts whose query distribution
  looks like systematic sampling rather than use.
- **Logit-layer extraction detection** — Carlini et al., *Stealing Part of a
  Production Language Model* ([arXiv 2403.06634](https://arxiv.org/pdf/2403.06634))
  — relevant to API logit access, less so to our web-protocol text-only harvest.
- **Honeypots / knowledge canaries** — seeded facts that surface in a distilled
  student ([arXiv 2606.15810](https://arxiv.org/pdf/2606.15810)).
- **Output perturbation** — CAP / MISLEADER: subtly degrade outputs to poison a
  student while staying useful to a human.

## 7. Enforcement posture (2025–2026)

- **OpenAI** — Nov 2026 policy explicitly bans distilling competing models and
  requires gateway approval; blocked DeepSeek-linked accounts after Microsoft
  flagged large data pulls; enforces against the whole account network
  ([the-decoder](https://the-decoder.com/microsoft-and-openai-say-they-blocked-suspicious-accounts-possibly-linked-to-deepseek-last-fall/)).
- **Anthropic** — classifiers + behavioral fingerprinting; cites Moonshot
  reasoning-trace extraction attempts.
- **Google** — states it has methods to identify models *derived from Gemini*
  (provenance on the student side), consistent with the SynthID-Text vector above.

---

## 8. Measuring our own detectability (run it yourself)

The account↔exit fan-out (§1) and the direct-egress share (§2) are both
computable from the current `requests` DB. These queries are the defensive
counterpart to the `gemini-db` skill's `downgrades` / `refusals` — read-only,
idempotent, safe to re-run.

**Direct-egress exposure** (§2 — datacenter/home IP straight to Google):

```sql
SELECT CASE WHEN proxy_id IS NULL OR proxy_id='' THEN 'direct (home/DC IP)'
            ELSE 'proxied' END AS egress,
       COUNT(*) reqs,
       ROUND(100.0*COUNT(*)/(SELECT COUNT(*) FROM requests),1) pct
FROM requests GROUP BY egress;
```

**Account → exit-gateway fan-out** (§1 — the account-sharing signature):

```sql
SELECT account_label, COUNT(*) reqs,
       COUNT(DISTINCT proxy_id) gateways
FROM requests
WHERE account_label IS NOT NULL AND account_label!=''
GROUP BY account_id HAVING gateways > 1
ORDER BY gateways DESC;
```

### Measured snapshot (current `data/gemini.db`, 8,081 requests)

| Metric | Value | Reading |
|---|---|---|
| Requests / accounts / gateway entries | 8,081 / 13 / 25 | small pool, so fan-out is understated |
| **Direct egress** | **70.7%** (5,710 rows) | majority went out on a home/DC IP — the loudest §2 signal |
| Proxied egress | 29.3% (2,371 rows) | |
| Top account fan-out | `phone-cookie-2` → **12 gateways**, `lark-1` → **8** | one cookie, many exits = §1 account-sharing signature |

> **Caveat — the DB understates true exit fan-out.** `proxy_id` identifies the
> *gateway entry*, not the exit IP. Each rotating-gateway entry assigns a fresh
> residential exit per request, so `phone-cookie-2`'s "12 gateways" is really
> *many more* distinct exit IPs from Google's vantage point. Capturing the actual
> exit (the paused `exit_ip` + sticky-session feature) is what would let us
> measure this signal as the provider sees it, instead of a lower bound.

## 9. Capturing the wire — how to measure what Google actually sees

The client deliverable is "show Google what leaves the rig and what their server
receives." That splits into two layers, and **the tool you pick decides whether
the measurement is honest**, because any MITM proxy substitutes its own TLS
fingerprint for the rig's.

| Goal | Tool | Fidelity | Covers |
|---|---|---|---|
| **Layer 1 — what Google's TLS stack sees** (JA3/JA4 ClientHello, HTTP/2 headers, timing) | **`--tls-keylog` + Wireshark** (built-in) | **real fingerprint preserved** | both legs |
| **Layer 2 — content, interactive replay** (decrypted Gemini frames, Repeater) | **Burp in the proxy pool** | fingerprint **replaced** by Burp's | proxied leg |
| Force a *non-rig* process into a capture proxy | Proxifier (macOS) / iptables (Linux) | n/a (router only) | — |

### Primary: `--tls-keylog` (fingerprint-preserving, both legs)

```bash
./gemini-web2api-go --tls-keylog data/tls-keys.log --port 8083 --admin-token …
# then in Wireshark: Preferences → Protocols → TLS → (Pre)-Master-Secret log filename
#   = data/tls-keys.log, and capture on the egress interface.
```

The flag taps the TLS master secret **inside** the rig's own clients
(`keylog.go`, wired into both `getTLSClient` and `getStdlibClient`). Wireshark
then decrypts the rig's egress to `gemini.google.com` and you read, on the wire:
the **actual ClientHello** (so you can compute the JA3/JA4 Google fingerprints),
the HTTP/2 headers, and the Gemini browser-protocol frames — **with the real
fingerprint intact**. This is the only method that can truthfully answer "what
does Google's server see," because it does not re-originate TLS.

It captures **both** legs: the direct path (tls-client Chrome_146 — the
convincing 70.7% majority) and the proxied path (Go stdlib — the Go-JA3-under-a-
Chrome-UA mismatch of §3). Also honors the ecosystem-standard `$SSLKEYLOGFILE`.
The key-log file decrypts every session, so it is a secret: the default
`data/tls-keys.log` is gitignored (mode 0600), local only.

### Turning the capture into signals (phase 1)

`make wire-signals` (`scripts/extract_wire_signals.py`) reads `data/egress.pcap` +
`data/tls-keys.log` and writes one row per rig TLS connection to
`data/wire_signals.csv` and the `GW-Wire-Signals` sheet tab. It uses only the
cleartext handshake, so no decryption is needed:
- JA4 and JA3
- ALPN offer, TLS versions, groups and key shares, extension order
- SNI
- direct vs SOCKS5/CONNECT tunnel, and the matching proxy-pool entry
- the ServerHello
- bytes and duration
- the overlapping `requests` ids

A connection counts as the rig's only if its ClientHello random is in the keylog.
Proxy credentials are never written out. Field definitions are in
`SIGNALS.md` → "Egress wire signals". Use a classic pcap (tcpdump `-w`); pcapng is
not supported.

**First capture (2026-11-30, 71 rig connections):**
- **Direct** connections offered `h2,http/1.1` with browser JA4s:
  - `t13d1717h2_5b57614c22b0_…` (Firefox_147 profile, `firefox_fingerprint` on)
  - `t13d1517h2_8daaf6152771_…` (Chrome profile)
- **Proxied** connections offered **no ALPN at all**. That was not the rig's normal
  fingerprint. The keylog caused it: net/http turns HTTP/2 off once a
  `TLSClientConfig` is set. Builds before the fix made these rows, and the sheet
  flags them in a `caveat` column.
- **The fix** sets `ForceAttemptHTTP2` with the keylog.
  `TestTLSKeyLogKeepsClientHello` locks it in by checking that the proxied
  ClientHello is identical with the keylog on and off.
- **Next step:** restart on a fixed build and re-capture before citing any
  proxied fingerprint.

### Secondary: Burp in the proxy pool (content + Repeater, *not* fingerprint)

Add Burp's listener as a proxy-pool entry and set **Burp's upstream proxy to the
account's residential exit**, so the chain is `rig → Burp → residential exit →
Google`. The residential exit still sets the **IP**, so the IP-bound Google
session survives (critical — Google ties a signed-in session to its egress IP;
leaving the exit triggers `ServiceLogin`). No repo change — the pool already
accepts any HTTP proxy as a hop.

Use this for reading/replaying content interactively. **Do not** source any
fingerprint claim from it: Burp re-originates TLS, so Google sees **Burp's Java
JA4**, not the rig's — and the token timing is buffered. Burp answers "what is
being sent," `--tls-keylog` answers "what Google sees." (The rig already logs the
OpenAI-layer bodies via `log_content`; Burp adds the raw Gemini wire frames + Repeater.)

### Proxifier — not needed for this rig

Proxifier (macOS/Windows only) forces a stubborn app that ignores proxy settings
into a capture proxy. **This rig doesn't need it**: it honors its own proxy pool,
and `--tls-keylog` now captures the direct path in-process with better fidelity
than any router+MITM could. Reach for Proxifier only to capture a *different*
process you can't modify (a third-party client in the lab). On Linux the
equivalent is `iptables -t nat … REDIRECT` + a transparent mitmproxy.

## Highest-leverage takeaways for this rig

1. **Direct egress (70.7%) is the single loudest signal** — a home/DC IP on a
   signed-in Google account doing pure generation. Routing everything through
   clean residential exits is the top lever.
2. **One-account-many-exits (§1) is structural**, not a bug — it is how the pool
   works, and it is the textbook account-sharing/distillation footprint.
3. **TLS/UA mismatch on the proxied path (§3)** compounds §1/§2 and is a code-level
   gap (`getStdlibClient` JA3 ≠ Chrome UA; v4.32 header fix unported).
4. **SynthID-Text (§5) is the quiet, unavoidable one** — a watermark in the
   web-app outputs we collect that we cannot see or reliably strip. For a
   distillation threat model it is arguably the most important signal, and nothing
   in the rig addresses it.

---

*Sources inline above. This is defensive research documentation; it describes
detection signals so they can be studied, not evaded.*
