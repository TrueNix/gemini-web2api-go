# Admin Chat and Custom CA

Two additions to the admin panel for day-to-day debugging.

## Built-in chat

The **Chat** page sends prompts through this proxy using its own `/v1/chat/completions`
endpoint, so you can check models, cookies, proxies and tiers without an external client.

- Pick a model from the dropdown (populated from `/admin/api/config`; anonymous installs
  show `gemini-3.6-flash` and `gemini-3.5-flash-lite`).
- Type a message and press **Enter** (Shift+Enter for a newline) or click **Send**.
- Responses stream token by token when the upstream supports it.
- The page keeps the conversation in memory for follow-up messages; **New chat** clears it.
- The selected model is remembered in browser local storage.

The browser never sees the API key. `POST /admin/api/chat` is authenticated with the admin
session, and the server calls the local `/v1/chat/completions` with the key held by the
process. The request body is the same shape as the OpenAI API:

```json
{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}],"stream":true}
```

Chat requests are captured by the HTTP dump like any other upstream request, so you can
open **HTTP Dump** and inspect exactly what the tool sent.

## Custom CA (Burp / mitmproxy)

Use this when an intercepting proxy sits between the tool and Google. The proxy's CA must
be trusted by the tool's upstream TLS clients.

### Load a certificate

1. Export the proxy CA:
   - **Burp Suite:** Proxy → Options → Import/Export CA certificate → export
     **Certificate in DER format** (`cacert.der`), or copy the PEM.
   - **mitmproxy:** use `~/.mitmproxy/mitmproxy-ca-cert.pem`.
2. Open **Settings → Custom CA (Burp / mitmproxy)**.
3. Choose the `.pem`, `.crt`, `.cer` or `.der` file and click **Upload**.
4. The status shows the certificate subject, expiry and SHA-256 prefix. **Remove** returns
   to system roots.

The certificate is appended to the system root pool, never replacing it. It is stored in
the database and applied to both transports:

- direct requests: `tls_client.WithTransportOptions(RootCAs: pool)`;
- proxied requests: `http.Transport.TLSClientConfig.RootCAs = pool`
  (`ForceAttemptHTTP2` is enabled so HTTP/2 still works).

Cached HTTP clients are dropped after an upload or removal, so the next request uses the
new trust store without a restart.

> Trusting a CA lets that proxy decrypt **all** upstream traffic. Only do this on a machine
> you control, and remove the CA when you are done.

### API

```bash
# status
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     http://localhost:8083/admin/api/ca

# upload PEM (build the JSON with Python to avoid quoting pain)
python3 -c 'import json; print(json.dumps({"pem": open("cacert.pem").read()}))' > ca.json
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     -H "Content-Type: application/json" \
     --data-binary @ca.json \
     http://localhost:8083/admin/api/ca

# upload DER as base64
python3 -c 'import base64,json; print(json.dumps({"base64": base64.b64encode(open("cacert.der","rb").read()).decode()}))' > ca.json
curl -H "Authorization: Bearer $ADMIN_TOKEN" \
     -H "Content-Type: application/json" \
     --data-binary @ca.json \
     http://localhost:8083/admin/api/ca

# remove
curl -X DELETE -H "Authorization: Bearer $ADMIN_TOKEN" \
     http://localhost:8083/admin/api/ca
```
