# Debugging upstream HTTP requests

This fork adds a request inspection layer for every call the proxy makes to Google. It is
meant for the cases where normal logs and the `requests` table are not enough: TLS
fingerprint mismatches, missing cookies, wrong account routing, a proxy rewriting headers,
or unexpected model/tier decisions.

## What changed

| Area | Change |
|---|---|
| Capture | Both transports are wrapped: stdlib `http.RoundTripper` for proxied requests and `tls_client.HttpClient.Do` for direct requests. |
| Storage | The latest **200** captures are kept in memory (cleared on restart). Each entry stores method, URL, host, transport, source IP, body size and the full raw text. |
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
3. The table shows time, method, host, path, source IP, egress and body size. The source
   is a badge: blue for a public address, grey for private/loopback. Use the **Filter
   source IP** box to isolate one caller.
4. Click **View / Copy** to open the raw request. Use the **Raw / URL-decoded** tabs to
   switch between the wire form and a readable form (percent escapes and `+` resolved);
   **Copy request** copies whichever view is displayed.
5. **Copy all** copies the current buffer (up to 100 entries), **Clear buffer** empties it.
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

# body preview size in bytes; 0 = headers only
./gemini-web2api-go --debug-http-body 2048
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

# clear the buffer
curl -X DELETE -H "Authorization: Bearer $ADMIN_TOKEN" \
     "http://localhost:8083/admin/api/httpdump"
```

The list response contains `items`, `total`, `capacity` and `capture` (whether capture is
currently on). Individual items include `id`, `ts`, `time`, `transport` (`direct`/`proxy`),
`method`, `url`, `host`, `source_ip`, `body_total`, `body_shown`, `redacted`, and — for
detail requests — `text`.

`source_ip` is the address that made the API request. It follows the deployment
`trust_proxy` setting (config.json):

- empty (default) — the TCP peer; forwarding headers are ignored, so a caller cannot spoof it;
- `xff` — `X-Real-IP` / the rightmost `X-Forwarded-For` hop, accepted only when the direct
  peer is loopback or private (e.g. nginx on the same host);
- `cf` — `CF-Connecting-IP` from Cloudflare.

These values are used for display only, never for auth or rate limiting, and the source IP
is carried in the request context — it is never added as an HTTP header, query parameter, or
body field, so it cannot appear on the wire. Internal requests
that are not tied to an API caller (for example the `/app` fetch used for the `bl` version)
show `—`. The admin Chat page forwards the browser address to the local API; with
`trust_proxy=xff` that forwarded value is what the dump shows.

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

- Dumps are **memory-only** by default; they are never written to the database.
- Cookie and authorization values are masked unless `--debug-http-secrets` is passed.
  Prefer the masked mode when sharing logs; use the console flag only locally.
- The admin API is protected by the same auth as the rest of `/admin/api/*`. Do not expose
  the panel without `--admin-token`.
- Body previews can contain prompt text. Treat dumps as sensitive.

## Limits

- 200 entries, newest first; older captures roll out.
- Body preview is capped (`--debug-http-body`, default 1024 bytes); the full body is not
  stored.
- The dump reflects the request *before* the transport adds its own headers.
- Capture adds a small per-request cost (one lock and a preview read); turn it off in
  Settings if you do not need it.

## Files

- `internal/app/debug_http.go` — capture, ring, formatting, redaction.
- `internal/app/admin_httpdump.go` — admin API.
- `internal/app/admin_ui/index.html` — HTTP Dump page.
- `internal/app/debug_http_test.go` — tests.
