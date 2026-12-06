package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// inner[49] media tool switch: when set, the server swaps in a backend model to generate the artifact.
const (
	toolImage  = 14 // image generation → Nano Banana
	toolMusic  = 21 // music → Lyria (about 30 seconds)
	toolCanvas = 2  // canvas → immersive HTML document (inlined in the response, no separate download)
	toolVideo  = 11 // video → Veo (async: after submit, poll MUAZcd until done, then hNvQHb for the download link)
)

// extractCanvasDoc pulls the generated HTML document out of a canvas (inner[49]=2) response.
//
// Unlike image/music: the document isn't downloaded separately, it's inlined directly in the
// frame — the immersive structure (the inner[4][0][30]… one) holds a string shaped like
// "```html\n<!DOCTYPE html>…```".
// When streaming, the same document is re-sent cumulatively across frames; take the *longest*
// DOCTYPE-containing string across all frames = the final complete version.
func extractCanvasDoc(raw string) string {
	best := ""
	var walk func(interface{})
	walk = func(o interface{}) {
		switch v := o.(type) {
		case string:
			if len(v) > len(best) && strings.Contains(v, "DOCTYPE") {
				best = v
			}
		case []interface{}:
			for _, x := range v {
				walk(x)
			}
		case map[string]interface{}:
			for _, x := range v {
				walk(x)
			}
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 {
				continue
			}
			payload, ok := row[2].(string)
			if !ok {
				continue
			}
			var inner interface{}
			if json.Unmarshal([]byte(payload), &inner) == nil {
				walk(inner)
			}
		}
	}
	return best
}

// downloadOPI is the opi parameter required on artifact download URLs (the contribution one).
// Taken from the /app page; measured identical across two independent accounts, so used as a
// global constant. The lh3 CDN image path doesn't need it.
const downloadOPI = "103135050"

// MediaArtifact is the raw bytes of one generated media artifact.
type MediaArtifact struct {
	Mime string
	Data []byte
}

// downloadCookieNames is the cookie allowlist the download host accepts — the browser sends it
// exactly these 18, all scoped to the .google.com domain.
//
// Key point: if you also push the gemini/accounts host-specific cookies (__Host-1PLSID /
// __Host-GAPS / LSID / OSID / OTZ / COMPASS / _ga* etc.) along, the download host's auth 403s
// outright and returns a gzip empty error page. Measured: only sending these 18 gives 200. This
// is one root cause of media download 403s, unrelated to token freshness / TLS fingerprint / opi
// / any headers.
//
// The other root cause is cross-domain redirects: the image link
// (lh3.googleusercontent.com/gg-dl/…) 302s to work.fife.usercontent.google.com/rd-gg-dl/…, and an
// http client by default doesn't carry the Cookie header to the new domain, so the redirect target
// gets no cookie and 403s all the same. Solved by mediaGetFollow re-sending the cookie on every hop.
var downloadCookieNames = map[string]bool{
	"HSID": true, "SSID": true, "APISID": true, "SAPISID": true,
	"__Secure-1PAPISID": true, "__Secure-3PAPISID": true,
	"SID": true, "__Secure-1PSID": true, "__Secure-3PSID": true,
	"GOOGLE_ABUSE_EXEMPTION": true, "NID": true,
	"__Secure-1PSIDTS": true, "__Secure-1PSIDRTS": true,
	"__Secure-3PSIDTS": true, "__Secure-3PSIDRTS": true,
	"SIDCC": true, "__Secure-1PSIDCC": true, "__Secure-3PSIDCC": true,
}

// filterDownloadCookies keeps only the 18 the download host accepts, sending nothing else.
func filterDownloadCookies(cookie string) string {
	var kept []string
	for _, p := range strings.Split(cookie, ";") {
		p = strings.TrimSpace(p)
		i := strings.IndexByte(p, '=')
		if i <= 0 {
			continue
		}
		if downloadCookieNames[p[:i]] {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "; ")
}

// fetchMediaArtifacts retrieves the media artifact bytes. cookie / sapisid / xsrf / proxyURL must
// be the same set as the generation — the artifact is tied to this session/this egress, so
// switching egress/account retrieves nothing.
//
// Image and music retrieval paths differ: images go via the lh3 CDN (link is in the StreamGenerate
// response, follow the 302), music/video via contribution.usercontent.google.com/download (link is
// in the hNvQHb history, single 200). Dispatched by tool.
//
// rid scopes video lookup to this request's turn: in a continued conversation
// (video extension) the history also holds earlier turns' videos, which must not be
// mistaken for this one. Returns the turn's response-candidate id (rcid) as well,
// which is needed to continue the conversation again.
func fetchMediaArtifacts(tool int, raw, cid, rid, cookie, sapisid, xsrf, proxyURL, defaultMime string, authuser int) ([]MediaArtifact, string, error) {
	if tool == toolImage {
		// On upscale (#62) failure, always fall back to the original download, never regenerate.
		if rtCfg().ImageUpscale && xsrf != "" {
			arts, err := fetchUpscaledImages(raw, cid, rid, cookie, sapisid, xsrf, proxyURL, defaultMime, authuser)
			if err == nil && len(arts) > 0 {
				return arts, "", nil
			}
			logf("[upscale] upscale failed, downloading original instead: %v", err)
		}
		arts, err := fetchImageArtifacts(raw, cid, cookie, sapisid, xsrf, proxyURL, defaultMime, authuser)
		return arts, "", err
	}
	// Music is ready almost instantly; video takes tens of seconds to minutes, so give video
	// polling a generous budget.
	maxPolls, interval := 6, 2*time.Second
	if tool == toolVideo {
		maxPolls, interval = 45, 8*time.Second // about 6 minutes
	}
	arts, rcid, err := fetchDownloadArtifacts(cid, rid, cookie, sapisid, xsrf, proxyURL, defaultMime, tool, maxPolls, interval, authuser)
	if err != nil {
		return arts, rcid, err
	}
	// For video, a single hNvQHb request carries multiple download links. Measured: one is the bare MP4 and the
	// other is a protobuf envelope (prompt + the same MP4 + a timestamp string) that is
	// *larger*, so "keep the largest" handed clients an unplayable file. Prefer real
	// MP4 bytes; if only envelopes came back, unwrap the MP4 embedded in them.
	if tool == toolVideo && len(arts) > 0 {
		arts = []MediaArtifact{pickVideoArtifact(arts)}
	}
	return arts, rcid, nil
}

// errVideoQuota prefixes the error when an account's daily video limit is used up;
// clients can match it and resubmit (the pool's LRU rotation picks another account).
const errVideoQuota = "video_quota_exhausted"

// errVideoQuotaUsed is the "this account's video quota is used up" error. The text is prefixed
// with errVideoQuota for client matching; code always decides with errors.Is, never the text, so
// rewording won't silently break account rotation.
var errVideoQuotaUsed = errors.New(errVideoQuota + ": this account's video generation limit is used up (resets later); resubmit to use another account")

// videoQuotaError is errVideoQuotaUsed carrying a reset time (errors.Is recognizes it). ResetAt is
// taken from Google's own timestamp (unix seconds) in the refusing turn, 0 when that turn had none.
type videoQuotaError struct{ ResetAt int64 }

func (e *videoQuotaError) Error() string        { return errVideoQuotaUsed.Error() }
func (e *videoQuotaError) Is(target error) bool { return target == errVideoQuotaUsed }

// videoQuotaReset returns the reset time from a quota error, or 0 if there isn't one.
func videoQuotaReset(err error) int64 {
	var qe *videoQuotaError
	if errors.As(err, &qe) {
		return qe.ResetAt
	}
	return 0
}

// errVideoRefused prefixes the error when Gemini answers with text instead of
// starting a video (a refusal); resubmitting the same prompt won't help.
const errVideoRefused = "video_refused"

// isMP4 reports whether b starts with an ISO-BMFF box header ("....ftyp").
func isMP4(b []byte) bool {
	return len(b) >= 12 && string(b[4:8]) == "ftyp"
}

// pickVideoArtifact returns the largest artifact that is a bare MP4; failing that, the
// largest MP4 found inside a protobuf envelope; failing that, the largest artifact.
func pickVideoArtifact(arts []MediaArtifact) MediaArtifact {
	var best *MediaArtifact
	for i := range arts {
		a := arts[i]
		if !isMP4(a.Data) {
			if inner := mp4InProtobuf(a.Data, 0); inner != nil {
				a = MediaArtifact{Mime: "video/mp4", Data: inner}
			} else {
				continue
			}
		}
		if best == nil || len(a.Data) > len(best.Data) {
			best = &a
		}
	}
	if best != nil {
		best.Mime = "video/mp4"
		return *best
	}
	largest := arts[0]
	for _, a := range arts[1:] {
		if len(a.Data) > len(largest.Data) {
			largest = a
		}
	}
	return largest
}

// mp4InProtobuf walks protobuf length-delimited fields (recursively) and returns the
// first payload that is an MP4. Returns nil if b doesn't parse as protobuf.
func mp4InProtobuf(b []byte, depth int) []byte {
	if depth > 6 {
		return nil
	}
	varint := func(i int) (uint64, int, bool) {
		var v uint64
		for s := uint(0); i < len(b) && s < 64; s += 7 {
			c := b[i]
			i++
			v |= uint64(c&0x7f) << s
			if c < 0x80 {
				return v, i, true
			}
		}
		return 0, i, false
	}
	for i := 0; i < len(b); {
		key, next, ok := varint(i)
		if !ok {
			return nil
		}
		i = next
		switch key & 7 {
		case 0:
			if _, i, ok = varint(i); !ok {
				return nil
			}
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			n, next, ok := varint(i)
			if !ok || next+int(n) > len(b) || int(n) < 0 {
				return nil
			}
			p := b[next : next+int(n)]
			i = next + int(n)
			if isMP4(p) {
				return p
			}
			if len(p) > 1024 {
				if r := mp4InProtobuf(p, depth+1); r != nil {
					return r
				}
			}
		default:
			return nil
		}
	}
	return nil
}

// imageGenStarted 判断生图请求上游有没有真的出图：出图的回复里一定带
// image_generation_content 占位链（和图片信息块同帧）；拒绝时没有，回报的也是文本模型名。
// 2026-12-03 Ultra 号实测：正常出图 7/7 带占位链（回报 Nano Banana 2 Lite），
// 政策拒绝 3/3 不带（回报 4 Hydrogen，正文如「I can't generate an image of …」）。
func imageGenStarted(raw string) bool {
	return strings.Contains(raw, imageGenPlaceholderPrefix)
}

// fetchImageArtifacts 取回生成的图片。链在 StreamGenerate 响应里就有，抠不到再退回轮询
// hNvQHb。下载走 mediaGetFollow（跟随 302 并每跳重发 cookie）。
func fetchImageArtifacts(raw, cid, cookie, sapisid, xsrf, proxyURL, defaultMime string, authuser int) ([]MediaArtifact, error) {
	urls := collectImageURLs(raw)
	if len(urls) == 0 {
		for i := 0; i < 6; i++ {
			if body, err := pollHistoryRaw(cid, cookie, sapisid, xsrf, proxyURL, authuser); err == nil {
				if u := collectImageURLs(body); len(u) > 0 {
					urls = u
					break
				}
			}
			time.Sleep(2 * time.Second)
		}
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no image CDN link in response")
	}
	var arts []MediaArtifact
	for _, u := range urls {
		mime, data, err := downloadBytes(imageFullResURL(u), cookie, proxyURL, defaultMime, authuser)
		if err != nil {
			return arts, err
		}
		// The same image may appear in the response under different tokens (different
		// resolutions/thumbnails); dedupe by bytes so the client doesn't get several identical images.
		if !artifactSeen(arts, data) {
			arts = append(arts, MediaArtifact{Mime: mime, Data: data})
		}
	}
	return arts, nil
}

// imageFullResURL appends a size parameter to the image CDN link to fetch the original. The plain
// gg-dl link downloads a ~500px thumbnail by default (issue #14: it's 1365×768 in the console; the
// trailing =s1024-rj becomes larger as =s2048-rj). The googleusercontent convention is to append
// =sN to set the longest edge, =s0 for the original size. Here we use =s0 for full resolution and
// don't change the format (-rj would force jpeg, we want to keep PNG).
//
// The options live in the last path segment, separated by =; the gg-dl token is base64url and
// contains no =, so split on the = within the last path segment, drop any existing options, and
// append =s0.
func imageFullResURL(u string) string {
	i := strings.LastIndexByte(u, '/')
	if i < 0 {
		return u + "=s0"
	}
	seg := u[i+1:]
	if j := strings.IndexByte(seg, '='); j >= 0 {
		u = u[:i+1] + seg[:j]
	}
	return u + "=s0"
}

// fetchDownloadArtifacts retrieves music/video: poll hNvQHb until the response_data download link
// appears, then download it. The gg-dl (lh3) and temp_data links are for preview; only the
// response_data one downloads the real bytes.
func fetchDownloadArtifacts(cid, rid, cookie, sapisid, xsrf, proxyURL, defaultMime string, tool int,
	maxPolls int, interval time.Duration, authuser int) ([]MediaArtifact, string, error) {
	if cid == "" {
		return nil, "", fmt.Errorf("no session id obtained, cannot locate artifact")
	}
	var dlURLs []string
	rcid := ""
	for i := 0; i < maxPolls; i++ {
		if body, err := pollHistoryRaw(cid, cookie, sapisid, xsrf, proxyURL, authuser); err == nil {
			if rid != "" && tool == toolVideo {
				// Only this request's turn; skip polls where it hasn't shown up yet.
				// Video only: the turn layout was verified on video histories, music wasn't.
				scoped, ok := historyTurn(body, rid)
				if !ok {
					time.Sleep(interval)
					continue
				}
				body = scoped
			}
			if m := rcidInTurnRe.FindString(body); m != "" {
				rcid = m
			}
			// Text-only refusal: Gemini answered (reply present) but never started the
			// video tool, e.g. "I'm having a hard time fulfilling your request." Nothing
			// will ever be generated, so fail now with Gemini's own words.
			if tool == toolVideo {
				if reply, ok := turnReplyText(body); ok && !strings.Contains(body, "video_generation") {
					return nil, rcid, fmt.Errorf("%s: Gemini declined to make this video: %q (rephrase the prompt; real-artist styles, copyrighted lyrics and violent wording are common triggers)", errVideoRefused, truncate(reply, 200))
				}
			}
			if picked := pickResponseDataURLs(collectDownloadURLs(body)); len(picked) > 0 {
				dlURLs = picked
				break
			}
			// When a video is refused by content policy, hNvQHb says "I can't generate that video"; don't just wait out the timeout.
			if strings.Contains(body, "can't generate that video") {
				return nil, rcid, fmt.Errorf("video rejected by content policy (try a different prompt)")
			}
			// Daily video quota exhausted on this account: the reply is "I can create more
			// videos as soon as your limit resets" with an internal "out of video generation
			// quota" status. Nothing will ever arrive, so fail fast instead of polling ~6 min.
			// Nothing was consumed; the caller can resubmit (LRU picks another account).
			if strings.Contains(body, "out of video generation quota") || strings.Contains(body, "as soon as your limit resets") {
				// The reset time is in this same turn (classifyVideoTurns' ResetAt), no need to read history separately.
				var reset int64
				for _, ev := range classifyVideoTurns(body) {
					if ev.Kind == "quota_refused" && ev.ResetAt > reset {
						reset = ev.ResetAt
					}
				}
				return nil, rcid, &videoQuotaError{ResetAt: reset}
			}
		}
		time.Sleep(interval)
	}
	if len(dlURLs) == 0 {
		return nil, rcid, fmt.Errorf("no downloadable artifact link in hNvQHb (response_data)")
	}
	var arts []MediaArtifact
	for _, u := range dlURLs {
		// The contribution one needs filename / opi added.
		if !strings.Contains(u, "opi=") {
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			u += sep + "filename=artifact&opi=" + downloadOPI
		}
		mime, data, err := downloadBytes(u, cookie, proxyURL, defaultMime, authuser)
		if err != nil {
			return arts, rcid, err
		}
		if !artifactSeen(arts, data) {
			arts = append(arts, MediaArtifact{Mime: mime, Data: data})
		}
	}
	return arts, rcid, nil
}

var rcidInTurnRe = regexp.MustCompile(`rc_[0-9a-f]{8,}`)

// historyTurn returns an hNvQHb-shaped body holding only the turn whose response id
// is rid (turn[0] = [cid, rid]), so URL/refusal scans can't see other turns.
func historyTurn(body, rid string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 || row[0] != "wrb.fr" {
				continue
			}
			payload, ok := row[2].(string)
			if !ok {
				continue
			}
			var p []interface{}
			if json.Unmarshal([]byte(payload), &p) != nil || len(p) == 0 {
				continue
			}
			turns, ok := p[0].([]interface{})
			if !ok {
				continue
			}
			for _, t := range turns {
				tl, ok := t.([]interface{})
				if !ok || len(tl) == 0 {
					continue
				}
				ids, ok := tl[0].([]interface{})
				if !ok || len(ids) < 2 || ids[1] != rid {
					continue
				}
				one, _ := json.Marshal([]interface{}{[]interface{}{t}})
				env, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", "hNvQHb", string(one)}})
				return string(env), true
			}
		}
	}
	return "", false
}

// turnReplyText returns the model's reply text of the (first) turn in an hNvQHb
// body: turn[3][0][0][1][0]. ok=false while the reply isn't there yet.
func turnReplyText(body string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 || row[0] != "wrb.fr" {
				continue
			}
			payload, _ := row[2].(string)
			var p []interface{}
			if json.Unmarshal([]byte(payload), &p) != nil || len(p) == 0 {
				continue
			}
			at := func(v interface{}, i int) interface{} {
				if l, ok := v.([]interface{}); ok && i < len(l) {
					return l[i]
				}
				return nil
			}
			txt, ok := at(at(at(at(at(at(p[0], 0), 3), 0), 0), 1), 0).(string)
			if ok && strings.TrimSpace(txt) != "" {
				return txt, true
			}
		}
	}
	return "", false
}

// pollHistoryRaw calls hNvQHb once to fetch the session history, returning the raw response body.
func pollHistoryRaw(cid, cookie, sapisid, xsrf, proxyURL string, authuser int) (string, error) {
	inner, _ := json.Marshal([]interface{}{cid, 10, nil, 1, []interface{}{0}, []interface{}{4}, nil, 1})
	freq, _ := json.Marshal([]interface{}{[]interface{}{[]interface{}{"hNvQHb", string(inner), nil, "generic"}}})
	form := url.Values{}
	form.Set("f.req", string(freq))
	if xsrf != "" {
		form.Set("at", xsrf)
	}
	reqid := time.Now().UnixNano() % 1000000
	endpoint := fmt.Sprintf(
		"%s/_/BardChatUi/data/batchexecute?rpcids=hNvQHb&bl=%s&hl=en&_reqid=%d&rt=c", geminiBase(authuser),
		currentBL(proxyURL), reqid)

	// batchexecute carries no model header; the rest (cookie / SAPISIDHASH / x-same-domain) is the same as the main request.
	headers := buildGeminiHeaders(cookie, sapisid, "")
	setAuthUserHeaders(headers, authuser)
	delete(headers, "x-goog-ext-525001261-jspb")

	status, _, body, err := uploadPost(endpoint, headers, []byte(form.Encode()), proxyURL)
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", fmt.Errorf("hNvQHb HTTP %d", status)
	}
	return string(body), nil
}

// deleteConversation deletes a conversation left behind on gemini.google.com (#19).
//
// The protocol is taken verbatim from a packet capture: rpc GzXR5e, args ["<cid>"], mode
// "generic", with at=XSRF.
//
//	f.req=[[["GzXR5e","[\"c_xxx\"]",null,"generic"]]]&at=<xsrf>
//
// Only available when logged in (anonymous has no XSRF, and the session isn't tied to an account).
// Best-effort: a failed delete is only logged, not affecting the response already returned to the client.
func deleteConversation(cid, cookie, sapisid, xsrf, proxyURL string, authuser int) {
	inner, _ := json.Marshal([]interface{}{cid})
	freq, _ := json.Marshal([]interface{}{[]interface{}{[]interface{}{"GzXR5e", string(inner), nil, "generic"}}})
	form := url.Values{}
	form.Set("f.req", string(freq))
	form.Set("at", xsrf)
	reqid := time.Now().UnixNano() % 1000000
	endpoint := fmt.Sprintf(
		"%s/_/BardChatUi/data/batchexecute?rpcids=GzXR5e&bl=%s&hl=en&_reqid=%d&rt=c", geminiBase(authuser),
		currentBL(proxyURL), reqid)
	headers := buildGeminiHeaders(cookie, sapisid, "")
	setAuthUserHeaders(headers, authuser)
	delete(headers, "x-goog-ext-525001261-jspb")
	status, _, body, err := uploadPost(endpoint, headers, []byte(form.Encode()), proxyURL)
	if err != nil {
		logf("[autodel] failed to delete session %s: %v", cid, err)
		return
	}
	if status != 200 {
		logf("[autodel] deleting session %s returned HTTP %d: %s", cid, status, truncate(string(body), 120))
		return
	}
	logf("[autodel] deleted session %s", cid)
}

// walkFramesForURLs recursively walks all strings in the batchexecute envelope and returns those
// want matches (deduped, order preserved).
//
// Response structure: each line is [["wrb.fr","<rpc>","<json string>",…], and the real data is
// buried in that inner json string at an arbitrary depth. Must go through JSON parsing rather than
// regexing raw directly — raw is *double-escaped* JSON, the slashes/boundaries in URLs differ in
// raw from the decoded form, so a regex grabs a few characters too many or too few and the
// assembled URL is junk (measured: the regex extract was 2 characters longer than the real URL,
// and downloads 400'd outright).
func walkFramesForURLs(raw string, want func(string) bool) []string {
	seen := map[string]bool{}
	var out []string
	var walk func(interface{})
	walk = func(o interface{}) {
		switch v := o.(type) {
		case string:
			if want(v) && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		case []interface{}:
			for _, x := range v {
				walk(x)
			}
		case map[string]interface{}:
			for _, x := range v {
				walk(x)
			}
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 {
				continue
			}
			payload, ok := row[2].(string)
			if !ok {
				continue
			}
			var inner interface{}
			if json.Unmarshal([]byte(payload), &inner) == nil {
				walk(inner)
			}
		}
	}
	return out
}

// collectDownloadURLs digs all contribution download links out of the response (for music/video).
func collectDownloadURLs(raw string) []string {
	return walkFramesForURLs(raw, func(s string) bool {
		return strings.Contains(s, "contribution.usercontent.google.com/download")
	})
}

// collectImageURLs digs all generated-image CDN links out of the response (gg-dl from the first
// frame, gg from hNvQHb). This plain link returns the real image on a direct GET — don't add the
// rd- prefix (the rd- in the capture is a *different token set*; building rd- with this link's
// token 400s).
func collectImageURLs(raw string) []string {
	return walkFramesForURLs(raw, func(s string) bool {
		return strings.Contains(s, "lh3.googleusercontent.com/gg-dl/") ||
			strings.Contains(s, "lh3.googleusercontent.com/gg/")
	})
}

// pickResponseDataURLs picks the genuinely downloadable kind out of a batch of download links
// (the c parameter decodes to contain "response_data"). The other two (temp_data preview, gg-dl)
// 403 when downloaded, so they must be excluded.
func pickResponseDataURLs(urls []string) []string {
	var out []string
	for _, u := range urls {
		if downloadIsResponseData(u) {
			out = append(out, u)
		}
	}
	return out
}

// downloadIsResponseData decodes the c parameter's base64 and checks whether the protobuf has a
// "response_data" marker. Don't match a base64 fragment as a raw string: that's affected by
// alignment and misses on a different prefix.
func downloadIsResponseData(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	c := u.Query().Get("c")
	if c == "" {
		return false
	}
	dec, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(c, "="))
	if err != nil {
		dec, err = base64.StdEncoding.DecodeString(c)
		if err != nil {
			return false
		}
	}
	return strings.Contains(string(dec), "response_data")
}

// downloadBytes GETs an artifact link, following redirects and re-sending the cookie subset on
// every hop, returning the content-type and raw bytes. Both the image link (which 302s) and the
// contribution link (single 200) go through this.
func downloadBytes(rawURL, cookie, proxyURL, defaultMime string, authuser int) (string, []byte, error) {
	rawURL = withAuthUserQuery(rawURL, authuser)
	headers := map[string]string{
		"Cookie":  filterDownloadCookies(cookie),
		"Origin":  "https://gemini.google.com",
		"Referer": "https://gemini.google.com/",
		"Accept":  "image/avif,image/webp,image/apng,image/*,*/*;q=0.8",
	}
	status, respHead, body, err := mediaGetFollow(rawURL, headers, proxyURL)
	if err != nil {
		return "", nil, err
	}
	if status != 200 {
		return "", nil, fmt.Errorf("download artifact HTTP %d (%d bytes)", status, len(body))
	}
	mime := respHead["content-type"]
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	if mime == "" || strings.HasPrefix(mime, "text/html") {
		mime = defaultMime
	}
	return mime, body, nil
}

// mediaGetFollow manually follows redirects (up to 6 hops), re-sending the same header set
// (including Cookie) on every hop.
//
// Why not use the client's built-in following: the image link 302s cross-domain (lh3 →
// work.fife.usercontent.google.com), and for safety an http client by default doesn't carry the
// Cookie header to the new domain, so the redirect target gets no cookie and 403s. Only manual
// following with a per-hop cookie re-send gets through. Both clients are also already configured
// to not auto-follow.
func mediaGetFollow(rawURL string, headers map[string]string, proxyURL string) (int, map[string]string, []byte, error) {
	cur := rawURL
	for hop := 0; hop < 6; hop++ {
		status, respHead, body, err := mediaGetOnce(cur, headers, proxyURL)
		if err != nil {
			return status, respHead, body, err
		}
		if status >= 300 && status < 400 {
			loc := respHead["location"]
			if loc == "" {
				return status, respHead, body, nil
			}
			next, err := resolveRef(cur, loc)
			if err != nil {
				return status, respHead, body, err
			}
			cur = next
			continue
		}
		return status, respHead, body, nil
	}
	return 0, nil, nil, fmt.Errorf("too many download redirects")
}

// resolveRef resolves Location against the current URL (usually absolute, but relative also handled).
func resolveRef(base, ref string) (string, error) {
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	r, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return b.ResolveReference(r).String(), nil
}

// mediaGetOnce sends one GET without following redirects, returning the response headers too
// (needed for content-type / location). With a proxy it uses stdlib, without one tls-client, the
// same rule as doGeminiRequest / uploadPost.
func mediaGetOnce(rawURL string, headers map[string]string, proxyURL string) (int, map[string]string, []byte, error) {
	if proxyURL != "" {
		req, err := http.NewRequest("GET", rawURL, nil)
		if err != nil {
			return 0, nil, nil, err
		}
		applyChromeHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := getStdlibClient(proxyURL).Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, flattenHeaders(resp.Header), b, err
	}
	req, err := fhttp.NewRequest("GET", rawURL, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	applyBrowserFHeaders(req)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := getTLSClient().Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, flattenFHeaders(resp.Header), b, err
}

func flattenHeaders(h http.Header) map[string]string {
	m := map[string]string{}
	for k := range h {
		m[strings.ToLower(k)] = h.Get(k)
	}
	return m
}

func flattenFHeaders(h fhttp.Header) map[string]string {
	m := map[string]string{}
	for k := range h {
		m[strings.ToLower(k)] = h.Get(k)
	}
	return m
}

// extractConversationID takes the session id from the StreamGenerate response (the frame's [1][0]).
// Retrieving music/video artifacts uses it to fetch this generation's history from hNvQHb.
func extractConversationID(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []interface{}
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, it := range arr {
			row, ok := it.([]interface{})
			if !ok || len(row) < 3 || row[0] != "wrb.fr" {
				continue
			}
			payload, ok := row[2].(string)
			if !ok {
				continue
			}
			var inner []interface{}
			if json.Unmarshal([]byte(payload), &inner) != nil || len(inner) < 2 {
				continue
			}
			meta, ok := inner[1].([]interface{})
			if ok && len(meta) > 0 {
				if cid, ok := meta[0].(string); ok && cid != "" {
					return cid
				}
			}
		}
	}
	return ""
}

// artifactSeen reports whether these bytes have already been collected (compared by content, to
// drop same-image-different-token duplicates).
func artifactSeen(arts []MediaArtifact, data []byte) bool {
	for _, a := range arts {
		if bytes.Equal(a.Data, data) {
			return true
		}
	}
	return false
}

// appendArtifactMarkdown converts the artifact bytes to a base64 data URL and appends it after the
// body text. Images use markdown image syntax (most chat UIs render it directly), the rest (audio)
// use link syntax.
func appendArtifactMarkdown(text string, arts []MediaArtifact) string {
	var b strings.Builder
	b.WriteString(text)
	for _, a := range arts {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		dataURL := "data:" + a.Mime + ";base64," + base64.StdEncoding.EncodeToString(a.Data)
		if strings.HasPrefix(a.Mime, "image/") {
			b.WriteString("![image](" + dataURL + ")")
		} else {
			b.WriteString("[audio](" + dataURL + ")")
		}
	}
	return b.String()
}

// dataURLRe matches one whole base64 data URL.
var dataURLRe = regexp.MustCompile(`data:([-\w.+/]+);base64,[A-Za-z0-9+/=]+`)

// stripDataURLs removes base64 data URLs from text, leaving only a short placeholder.
// Used when counting tokens / recording length — one image is millions of base64 characters, and
// billing by it means making the user pay for invisible binary, since downstream newapi charges by
// output token. The artifact itself is still returned in content as usual.
func stripDataURLs(text string) string {
	return dataURLRe.ReplaceAllString(text, "data:$1;base64,<omitted>")
}

// withAuthUserQuery appends ?authuser=N to an artifact download link (when N>0).
//
// With multiple accounts logged in, an image generated by the Nth account 403s at the end of the
// redirect chain (lh3) if downloaded as-is; carrying authuser=N on the first hop gives 200
// (measured on the same link: 403 without, 200 with; adding the X-Goog-AuthUser header or changing
// Referer still 403s). The default account doesn't need it, so the link stays unchanged.
func withAuthUserQuery(rawURL string, authuser int) string {
	if authuser <= 0 {
		return rawURL
	}
	// Append directly rather than re-encoding via url.Values: the contribution link's c= parameter
	// is a long token, and re-encoding would alter the existing part.
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + "authuser=" + strconv.Itoa(authuser)
}

// reportedMediaTool 按上游回报的显示名判断它是不是切到了媒体后端，是就返回对应的工具位。
//
// 文本模型（比如 4 Hydrogen）收到画图类的请求时，Gemini 会自己切到生图后端，
// 回报 "Nano Banana 2" / "Nano Banana 2.1"，图照样生成在会话里（#105）。这不是
// 额度用完被降级，换号重发只会再生成一份。音乐同理（Lyria）。视频回报的是文本模型名，
// 认不出来，不在这里处理。
func reportedMediaTool(reported string) int {
	n := foldModelName(reported)
	switch {
	case n == "nano banana" || strings.HasPrefix(n, "nano banana "):
		return toolImage
	case n == "lyria" || strings.HasPrefix(n, "lyria "):
		return toolMusic
	}
	return 0
}

// fetchUnrequestedMedia 给文本模型的回复补取上游自己生成的媒体产物（#105）。
// 请求的本来就是媒体模型时由生成路径自己取，这里不管。取不到只记 MediaErr，
// 文本照常返回。
func fetchUnrequestedMedia(mc ModelConfig, res *StreamResult, cookie, sapisid, xsrf, proxyURL string, authuser int) {
	if mc.Tool != 0 || res == nil || cookie == "" || xsrf == "" {
		return
	}
	tool := reportedMediaTool(res.UpstreamModel)
	if tool == 0 {
		return
	}
	mime := "image/png"
	if tool == toolMusic {
		mime = "audio/mpeg"
	}
	cid, rid, _, _ := parseConvIDs(res.Raw)
	if cid == "" {
		cid = extractConversationID(res.Raw)
	}
	logf("[media] 请求的是 %s，上游切到了 %s，取回它生成的产物", mc.Upstream, res.UpstreamModel)
	arts, _, err := fetchMediaArtifacts(tool, res.Raw, cid, rid, cookie, sapisid, xsrf, proxyURL, mime, authuser)
	if err != nil {
		logf("[media] 取回产物失败: %v", err)
		res.MediaErr = err
		return
	}
	res.Artifacts = arts
	logf("[media] 取回 %d 份产物", len(arts))
}
