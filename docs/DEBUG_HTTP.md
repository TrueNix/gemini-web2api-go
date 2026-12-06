# Debugging upstream HTTP requests

This fork adds a request inspection layer for every call the proxy makes to Google. It is
meant for the cases where normal logs and the `requests` table are not enough: TLS
fingerprint mismatches, missing cookies, wrong account routing, a proxy rewriting headers,
or unexpected model/tier decisions.

## What changed

| Area | Change |
|---|---|
| Capture | Both transports are wrapped: stdlib `http.RoundTripper` for proxied requests and `tls_client.HttpClient.Do` for direct requests. |
| Storage | The latest **200** captures are persisted in the `http_dumps` DB table and loaded on startup, so the page survives restarts. Each entry stores method, URL, host, transport, exit IP, headers, body and the full raw text. **Clear buffer** deletes the rows. |
| Admin page | New **HTTP Dump** page: list, detail modal with Raw / URL-decoded views, per-request copy, copy-all, clear buffer, auto-refresh, and a capture on/off toggle. |
| API | `GET /admin/api/httpdump` (list), `?id=N` (detail), `?format=text&limit=N` (copy-all), `DELETE` (clear). |
| CLI | `--debug-http`, `--debug-http-file`, `--debug-http-secrets`, `--debug-http-body`. |
| Default | Capture is **on** by default (`debug_http: true`). It writes only to memory unless a console flag is set. |
| Redaction | `Cookie`, `Authorization`, `Proxy-Authorization`, `X-Api-Key`, `X-Goog-Api-Key` values are masked by default. Cookie names are kept; `Authorization` keeps its scheme. |
| Tests | `internal/app/debug_http_test.go`: formatting, redaction, body replay, forwarding, live toggle, ring capacity/order, API, file output, cache-wrapper regression. |

The dump is generated at the point where the request enters the transport. It includes the
application headers, `Host`, `Content-Length`/`Transfer-Encoding`, and an optional body
preview. Headers added later by the transport (`Accept-Encoding`, `Connection`) are not
shown; for byte-exact wire capture, point a proxy slot at mitmproxy.

## How to use

### Admin panel

1. Open `http://<host>:8083/admin` and sign in.
2. Go to **HTTP Dump** in the sidebar.
3. The table shows time, method, host, path, **Exit IP**, transport and body size. The exit
   IP is the public address used to reach Google (proxy exit or your NAT address), shown as
   a badge; use the **Filter exit IP** box for reporting.
4. Click **View / Copy** to open the raw request. Use the **Raw / URL-decoded** tabs to
   switch between the wire form and a readable form (percent escapes and `+` resolved);
   **Copy request** copies whichever view is displayed.
5. **Export** downloads the latest 200 entries as **CSV**, **HTML**, or **raw** text. CSV
   includes both `source_ip` (caller) and `egress_ip` (public exit IP), plus the complete
   captured `headers`, `body`, `body_decoded` (form-decoded prompt) and `raw` request.
   HTML embeds the full raw request and decoded body; raw is the full dump plus metadata.
   **Copy all** copies the current buffer (up to 100 entries); **Clear buffer** empties it.
6. The **Capture** checkbox (and Settings → data & logs → *Debug: capture upstream requests*)
   toggles capture live; no restart.

The page lists the newest 100 of the 200 buffered entries. Scroll or use **Copy all** to get
the whole recent history.

### CLI

Capture is on by default. The flags only control where dumps go and how much is recorded:

```bash
# also echo each capture to stderr (useful for docker logs)
./gemini-web2api-go --debug-http

# append to a file instead (0600)
./gemini-web2api-go --debug-http --debug-http-file /var/log/gemini-http.log

# show Cookie / Authorization in clear (default is masked)
./gemini-web2api-go --debug-http-secrets

# per-request body bytes kept in memory; 0 = headers only; default 262144 (256 KiB)
# raise it if you need larger prompts in exports (each entry can use up to this much RAM)
./gemini-web2api-go --debug-http-body 1048576
```

`--debug-http` also forces capture on for that run even if the panel previously stored
`debug_http=false`; the panel can still turn it off afterwards.

### API

Use the admin token as a bearer token (or the `gemini_admin_session` cookie):

```bash
# list (metadata only)
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?limit=50"

# one record with the full raw text
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?id=42"

# copy-all as plain text
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?format=text&limit=100"

# export CSV / HTML / raw text (both IP columns are included)
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?format=csv&limit=200" -o dump.csv
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?format=html&limit=200" -o dump.html
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?format=raw&limit=200" -o dump.txt

# clear the buffer
curl -X DELETE -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump"
```

Exports are generated server-side and stream the full raw text for every entry. The CSV is
spreadsheet-formula-safe; the HTML report escapes the raw request and embeds it in a
`<details>` block; the raw export prefixes each request with
`source_ip` / `egress_ip` metadata without altering the request itself.

The list response contains `items`, `total`, `capacity` and `capture` (whether capture is
currently on). The list response has `persisted` (whether the DB table loaded). Individual
items include `id`, `ts`, `time`, `transport` (`direct`/`proxy`),
`method`, `url`, `host`, `transport`, `source_ip`, `egress_ip`, `body_total`, `body_shown`,
`redacted`, and — for detail requests — `text`.

`egress_ip` is the public **exit IP** used for that request (the IP Google sees on its
side; it is your NAT or the proxy exit, not Google's address):

- proxied request — the proxy's public exit IP; until it is resolved, the proxy hostname;
- direct request — the host's public NAT address; `—` until the background probe succeeds.

It is discovered by querying `https://api.ipify.org` (falling back to
`https://api64.ipify.org`) through the same direct/proxy path, cached for 5 minutes, and
refreshed in the background at startup and every 5 minutes. The capture path only reads the
cache, so requests never wait on the probe. If the probe service is unreachable, the value
stays `—` (direct) or the proxy hostname (proxied).

`source_ip` is the separate caller address of the API request, kept for the request log. It
follows `trust_proxy` (config.json): `""` = TCP peer, `xff` = trusted X-Real-IP / rightmost
X-Forwarded-For from a private/loopback peer, `cf` = CF-Connecting-IP. The caller IP is
carried only in the request context — never in an HTTP header, query parameter, or body —
so it cannot appear on the wire. The HTTP Dump table displays the exit IP, not the caller
IP, because the question it answers is "which exit address was used for this request".

### Capture an automated request

```bash
curl -s http://localhost:8083/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}'

# then inspect the latest entries
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump?limit=5"
```

### URL-decoded view

The detail modal has two tabs:

- **Raw** — exactly what the transport received.
- **URL-decoded** — percent escapes in the request line and body are resolved, and `+`
  is turned into a space in the body (form encoding). Encoded CRLF in `$httpHeaders` is
  kept as `\r\n` so the request does not turn into dozens of lines.

This is a display-only transform; the stored dump and the API responses stay raw.

## Security and privacy

- Dumps are **persisted in the database** (`http_dumps`) so they survive restarts. The
  table has the same sensitivity as the requests table: it can contain cookies, headers and
  prompt text. Protect the DB and use **Clear buffer** when done.
- Cookie and authorization values are masked unless `--debug-http-secrets` is passed.
  Prefer the masked mode when sharing logs; use the console flag only locally.
- The admin API is protected by the same auth as the rest of `/admin/api/*`. Do not expose
  the panel without `--admin-token`.
- Body previews can contain prompt text. Treat dumps as sensitive.

## Limits

- 200 entries, newest first; older captures roll out of both memory and the DB.
- Persistence follows `--db`; restarting with a different DB starts with an empty dump.
- Body is stored up to `--debug-http-body` (default **262144** bytes = 256 KiB); larger
  bodies are truncated and `body_shown` is smaller than `body_total`. Raise the limit if
  your prompts are bigger. At the maximum, the ring can use roughly 52 MB.
- The CSV `raw` column and the raw export preserve the captured request; `body_decoded`
  is the URL/form-decoded body for reading the prompt directly.
- The dump reflects the request *before* the transport adds its own headers.
- Capture adds a small per-request cost (one lock and a preview read); turn it off in
  Settings if you do not need it.

## Files

- `internal/app/debug_http.go` — capture, ring, formatting, redaction.
- `internal/app/admin_httpdump.go` — admin API.
- `internal/app/admin_ui/index.html` — HTTP Dump page.
- `internal/app/debug_http_test.go` — tests.
