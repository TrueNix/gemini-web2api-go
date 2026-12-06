---
name: gemini-db
description: Query the gemini-web2api-go request log (data/gemini.db) with ready-made sqlite checks. Use when asked how many logs/requests exist, which signals have data (coverage), status/error breakdown, caller/SDK fingerprints, silent model downgrades, proxy/egress success rates, account usage, latency, content-logging coverage, or request volume over time.
---

# gemini-db — question-driven log queries

Answer data questions about the tool's request log by running one of the canned
sqlite checks in `db-query.sh` against `data/gemini.db`, rather than hand-writing
SQL each time. Each subcommand maps to a kind of question; see `docs/SIGNALS.md`
for the signal catalog these checks measure.

## How to use

```bash
.claude/skills/gemini-db/db-query.sh <question> [db_path]
```

`db_path` defaults to `$GEMINI_DB`, else `data/gemini.db` from the repo root.
Run `db-query.sh help` for the list. Questions:

| Question | Answers |
|---|---|
| `total` | How many logs/requests; date range; success vs fail split |
| `coverage` | **Which of the listed signals actually have data** (rows populated per signal) |
| `status` | HTTP status distribution |
| `errors` | 502/error buckets (IP block, rate limit, cookie failures…) |
| `callers` | Distinct caller IPs + SDK language/runtime/version (from `x-stainless-*`) |
| `models` | Requested vs served model — silent-downgrade detection |
| `downgrades` | The captured `downgrade` column: ok / rename / downgrade |
| `refusals` | The captured `refused` flag: refusal rate overall and among 200s |
| `proxies` | Per-egress request count and success rate (exit quality) |
| `accounts` | Per-account usage |
| `latency` | TTFB / total latency on successful rows |
| `content` | prompt/response/reasoning body coverage |
| `volume` | Requests per day |

## Table shape (`requests`)

`ts, model, upstream_model, proxy_id, proxy_name, account_id, account_label,
status, error, ttfb_ms, total_ms, prompt_chars, response_chars, prompt_tokens,
output_tokens, endpoint, stream, prompt_body, response_body, reasoning_body,
client_ip, client_port, client_ua, client_headers, upstream_model_id,
downgrade, refused`

Derived columns captured per request (added 2026-11-24): `upstream_model_id`
(16-hex build id), `downgrade` (ok/rename/downgrade), `refused` (0/1 heuristic).
Only populated for requests recorded after that change; older rows are NULL/0.

## Gotchas when writing new checks

- **Upstream 302 / 429 are NOT in `status`.** A Google block (302 → sorry/index)
  is recorded as `status=502` with `error LIKE 'upstream HTTP 302%'`. Query `error`,
  not `status`, for block/rate-limit signals.
- **`upstream_model <> model` is not always a downgrade.** Some differences are
  naming (`gemini-4-hydrogen-thinking` → `4 Hydrogen`); a real downgrade is e.g.
  `gemini-3.6-flash` → `3.5 Flash-Lite`. Eyeball the `models` output.
- **Caller/content columns are only populated when `log_client` / `log_content`
  were on** at request time, so early rows have them empty.
- Several signals (cookie health, TLS fingerprint, contacted hosts) live outside
  the `requests` table and are not covered here.

## Safety

Aggregate-only. The checks never print raw prompts, responses, or caller IPs —
`data/gemini.db` holds personal data (gitignored, local only). Keep new checks to
counts, distributions, and distinct-counts; don't SELECT body/IP values.

To add a question: add a `case` branch in `db-query.sh` and a row in the table above.
