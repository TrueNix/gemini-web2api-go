package app

import (
	"encoding/csv"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// HTTP Dump exports are generated server-side so the raw Text for every entry is
// available. All formats include both addresses:
//
//	source_ip  the caller that made the API request
//	egress_ip  the public exit address used to reach Google (proxy exit / NAT)
func writeHTTPDumpExport(w http.ResponseWriter, format string, items []CapturedRequest) {
	stamp := time.Now().Format("20060102-150405")
	switch format {
	case "csv":
		setDumpDownload(w, "http-dump-"+stamp+".csv", "text/csv; charset=utf-8")
		_ = writeHTTPDumpCSV(w, items)
	case "html":
		setDumpDownload(w, "http-dump-"+stamp+".html", "text/html; charset=utf-8")
		_ = writeHTTPDumpHTML(w, items)
	case "raw":
		setDumpDownload(w, "http-dump-"+stamp+".txt", "text/plain; charset=utf-8")
		_ = writeHTTPDumpRaw(w, items)
	default:
		writeJSON(w, 400, map[string]string{"error": "unknown export format"})
	}
}

func setDumpDownload(w http.ResponseWriter, name, ctype string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
}

func writeHTTPDumpCSV(w io.Writer, items []CapturedRequest) error {
	cw := csv.NewWriter(w)
	defer cw.Flush()
	if err := cw.Write([]string{
		"id", "timestamp", "time", "method", "host", "url", "transport",
		"source_ip", "egress_ip", "body_total", "body_shown", "redacted",
		"headers", "body", "body_decoded", "raw",
	}); err != nil {
		return err
	}
	for _, it := range items {
		headers, body := splitDumpText(it.Text)
		row := []string{
			strconv.FormatUint(it.ID, 10),
			csvSafe(dumpTimestamp(it.TS)),
			csvSafe(it.Time),
			csvSafe(it.Method),
			csvSafe(it.Host),
			csvSafe(it.URL),
			csvSafe(it.Transport),
			csvSafe(it.SourceIP),
			csvSafe(it.EgressIP),
			strconv.FormatInt(it.BodyTotal, 10),
			strconv.Itoa(it.BodyShown),
			strconv.FormatBool(it.Redacted),
			csvSafe(headers),
			csvSafe(body),
			csvSafe(decodeDumpBody(body)),
			csvSafe(it.Text),
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	return cw.Error()
}

// splitDumpText separates the captured header block from the body preview. The
// dump format is: debug line, request line, headers, blank line, body marker/body, END.
func splitDumpText(text string) (headers, body string) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	i := 0
	for i < len(lines) && !strings.HasPrefix(lines[i], "===== DEBUG HTTP") {
		i++
	}
	if i < len(lines) {
		i++ // debug line
	}
	if i < len(lines) {
		i++ // request line
	}
	var h []string
	for ; i < len(lines); i++ {
		if lines[i] == "" {
			i++
			break
		}
		h = append(h, lines[i])
	}
	var b []string
	for ; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "===== END DEBUG HTTP") {
			break
		}
		if strings.HasPrefix(lines[i], "-- body:") {
			continue
		}
		b = append(b, lines[i])
	}
	return strings.Join(h, "\n"), strings.TrimSuffix(strings.Join(b, "\n"), "\n")
}

// decodeDumpBody makes a form-encoded body inspectable (percent escapes and +).
// If the body is not valid form encoding, return it unchanged.
func decodeDumpBody(body string) string {
	if body == "" {
		return ""
	}
	if v, err := url.QueryUnescape(body); err == nil {
		return v
	}
	return body
}

// csvSafe prevents a spreadsheet from evaluating a captured value as a formula.
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@':
		return "'" + s
	}
	return s
}

func writeHTTPDumpHTML(w io.Writer, items []CapturedRequest) error {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8">`)
	b.WriteString(`<title>HTTP Dump</title><style>`)
	b.WriteString(`body{font:13px/1.5 system-ui,sans-serif;margin:24px;color:#1f2937;background:#fff}`)
	b.WriteString(`h1{font-size:20px;margin:0 0 4px}p.meta{color:#6b7280;margin:0 0 18px}`)
	b.WriteString(`table{border-collapse:collapse;width:100%;font-size:12px}th,td{border:1px solid #e5e7eb;padding:7px 9px;text-align:left;vertical-align:top}`)
	b.WriteString(`th{background:#f8fafc;position:sticky;top:0}tr:nth-child(even){background:#fbfcfe}`)
	b.WriteString(`code,pre{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace}`)
	b.WriteString(`pre{white-space:pre-wrap;word-break:break-word;background:#111827;color:#e5e7eb;padding:12px;border-radius:8px;font-size:11px;max-height:520px;overflow:auto}`)
	b.WriteString(`details{margin-top:6px}.ip{display:inline-block;padding:1px 7px;border-radius:999px;font-family:ui-monospace,monospace;font-size:11px}`)
	b.WriteString(`.ip.public{background:#eff6ff;color:#1e40af;border:1px solid #bfdbfe}.ip.local{background:#f1f5f9;color:#475569;border:1px solid #e2e8f0}`)
	b.WriteString(`.muted{color:#6b7280}`)
	b.WriteString(`</style></head><body>`)
	b.WriteString(`<h1>HTTP Dump</h1>`)
	b.WriteString(fmt.Sprintf(`<p class="meta">%d captured requests · generated %s · newest first</p>`,
		len(items), html.EscapeString(time.Now().Format(time.RFC3339))))
	b.WriteString(`<table><thead><tr><th>Time</th><th>Method</th><th>Host</th><th>Path</th><th>Source IP</th><th>Exit IP</th><th>Transport</th><th>Body</th><th>Request</th></tr></thead><tbody>`)
	for _, it := range items {
		b.WriteString(`<tr>`)
		b.WriteString(`<td>` + html.EscapeString(dumpTimestampOr(it.TS, it.Time)) + `</td>`)
		b.WriteString(`<td><code>` + html.EscapeString(it.Method) + `</code></td>`)
		b.WriteString(`<td>` + html.EscapeString(it.Host) + `</td>`)
		b.WriteString(`<td><code>` + html.EscapeString(dumpPath(it.URL)) + `</code></td>`)
		b.WriteString(`<td>` + ipBadgeHTML(it.SourceIP) + `</td>`)
		b.WriteString(`<td>` + ipBadgeHTML(it.EgressIP) + `</td>`)
		b.WriteString(`<td>` + html.EscapeString(it.Transport) + `</td>`)
		b.WriteString(`<td>` + strconv.FormatInt(it.BodyTotal, 10) + `B</td>`)
		_, body := splitDumpText(it.Text)
		b.WriteString(`<td><details><summary>Raw request</summary><pre>` + html.EscapeString(it.Text) + `</pre></details>`)
		if decoded := decodeDumpBody(body); decoded != "" && decoded != body {
			b.WriteString(`<details><summary>Decoded body</summary><pre>` + html.EscapeString(decoded) + `</pre></details>`)
		}
		b.WriteString(`</td>`)
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></body></html>`)
	_, err := io.WriteString(w, b.String())
	return err
}

func dumpTimestamp(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).Format(time.RFC3339)
}

func dumpTimestampOr(ms int64, fallback string) string {
	if ts := dumpTimestamp(ms); ts != "" {
		return ts
	}
	return fallback
}

func dumpPath(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		if p := u.RequestURI(); p != "" && p != "/" {
			return p
		}
	}
	return raw
}

func ipBadgeHTML(ip string) string {
	if ip == "" {
		return `<span class="muted">—</span>`
	}
	class := "public"
	if p := net.ParseIP(ip); p != nil && (p.IsPrivate() || p.IsLoopback() || p.IsLinkLocalUnicast()) {
		class = "local"
	}
	return `<span class="ip ` + class + `">` + html.EscapeString(ip) + `</span>`
}

func writeHTTPDumpRaw(w io.Writer, items []CapturedRequest) error {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(fmt.Sprintf("===== HTTP #%d %s =====\n", it.ID, dumpTimestampOr(it.TS, it.Time)))
		b.WriteString("transport: " + it.Transport + "\n")
		b.WriteString("source_ip: " + it.SourceIP + "\n")
		b.WriteString("egress_ip: " + it.EgressIP + "\n")
		b.WriteString(fmt.Sprintf("body: %d bytes (shown %d), redacted: %t\n", it.BodyTotal, it.BodyShown, it.Redacted))
		b.WriteString("--- raw request ---\n")
		b.WriteString(it.Text)
		if !strings.HasSuffix(it.Text, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
