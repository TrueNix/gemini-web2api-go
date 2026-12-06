package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Generated-image upscaling (#62).
//
// Clicking download on the web page doesn't directly download the image from the generation response; instead it
// first sends the batchexecute rpc c8o8Fe (frontend name DownloadGeneratedImage), the server returns a new lh3 link,
// and that one is downloaded. Measured (2026-11-02):
//
//   - Ultra account, image model Nano Banana 2.1, info block [3][0]=23: downloads upsampled_img_<id>.jpg,
//     1376x768 -> 2752x1536 (2x in each dimension).
//   - Regular account, Nano Banana 2, [3][0]=20: downloads the original file, same dimensions, but 4-6x larger than
//     the =s0 one (which the server re-compressed) and higher quality.
//
// [3][0] is the type of the image itself, sent back verbatim by the frontend; changing it to 23 and sending won't upscale.
//
// The request parameters are the info block sent back after modification; see buildUpscaleParams.

// imageGenPlaceholderPrefix is the placeholder-link prefix of an image info block's [1][0], used to recognize the info block.
const imageGenPlaceholderPrefix = "http://googleusercontent.com/image_generation_content/"

// findImageGenBlocks finds the info block for each generated image in the response (the same image is resent across
// multiple streaming frames; deduplicate by placeholder link and take the last occurrence). Ordered by the first
// appearance of each placeholder link.
func findImageGenBlocks(raw string) [][]interface{} {
	var order []string
	byKey := map[string][]interface{}{}
	var walk func(interface{})
	walk = func(o interface{}) {
		arr, ok := o.([]interface{})
		if !ok {
			return
		}
		if key := imageGenBlockKey(arr); key != "" {
			if _, seen := byKey[key]; !seen {
				order = append(order, key)
			}
			byKey[key] = arr
		}
		for _, x := range arr {
			walk(x)
		}
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var rows []interface{}
		if json.Unmarshal([]byte(line), &rows) != nil {
			continue
		}
		for _, it := range rows {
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
	out := make([][]interface{}, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return out
}

// imageGenBlockKey decides whether arr is an image info block: [1][0] is the placeholder link, [0][3][5] is the token,
// and [3] is an array. If so it returns the placeholder link, otherwise an empty string.
func imageGenBlockKey(arr []interface{}) string {
	if len(arr) < 4 {
		return ""
	}
	ph, _ := jsAt(arr[1], 0).(string)
	if !strings.HasPrefix(ph, imageGenPlaceholderPrefix) {
		return ""
	}
	if tok, _ := jsAt(jsAt(arr[0], 3), 5).(string); tok == "" {
		return ""
	}
	if _, ok := arr[3].([]interface{}); !ok {
		return ""
	}
	return ph
}

// jsAt safely indexes a JSON array; returns nil if out of range or not an array.
func jsAt(v interface{}, i int) interface{} {
	if l, ok := v.([]interface{}); ok && i >= 0 && i < len(l) {
		return l[i]
	}
	return nil
}

// buildUpscaleParams assembles the c8o8Fe parameters (a JSON string) from one image's info block.
func buildUpscaleParams(block []interface{}, rid, rcid, cid string) (string, error) {
	if imageGenBlockKey(block) == "" {
		return "", fmt.Errorf("not an image info block")
	}
	tok := jsAt(jsAt(block[0], 3), 5).(string)
	// the first 9 items are sent back verbatim ([3] is the generation params, [8] is the image id im_…, used to
	// distinguish multiple images in one turn); [0] keeps only the token, [1] appends 0 after the placeholder link.
	// The browser also carries a frontend-computed string hash in [9] and at the end of the id group; in testing
	// omitting it gives the same result, so we don't send it.
	n := len(block)
	if n > 9 {
		n = 9
	}
	img := append([]interface{}{}, block[:n]...)
	img[0] = []interface{}{nil, nil, nil, []interface{}{nil, nil, nil, nil, nil, tok}}
	img[1] = []interface{}{jsAt(block[1], 0), 0}
	ids := []interface{}{rid, rcid, cid}
	// the last three items: request source, a boolean, and size tier (1=recommended 2=max); copy the browser default "recommended".
	b, err := json.Marshal([]interface{}{img, ids, 1, 0, 1})
	return string(b), err
}

// upscaleDownloadURL rewrites the gg-dl link returned by c8o8Fe into the form the browser uses for downloading (=d-I at the end of the link, query alr=yes).
func upscaleDownloadURL(u string) string {
	if i := strings.LastIndexByte(u, '/'); i >= 0 {
		if j := strings.IndexByte(u[i+1:], '='); j >= 0 {
			u = u[:i+1+j]
		}
	}
	return u + "=d-I?alr=yes"
}

// downloadUpscaled downloads the upscaled image. A link with alr=yes doesn't return 302 but 200 text/plain whose body
// is the next-hop address (browser capture: lh3 -> work.fife -> lh3, the first two hops both work this way); follow the
// body hop by hop until the image is obtained.
func downloadUpscaled(u, cookie, proxyURL, defaultMime string, authuser int) (string, []byte, error) {
	for hop := 0; hop < 5; hop++ {
		mime, data, err := downloadBytes(u, cookie, proxyURL, defaultMime, authuser)
		if err != nil {
			return "", nil, err
		}
		next := strings.TrimSpace(string(data))
		if len(data) < 4096 && strings.HasPrefix(next, "https://") && !strings.ContainsAny(next, " \n<") {
			u = next
			continue
		}
		return mime, data, nil
	}
	return "", nil, fmt.Errorf("too many redirects downloading upscaled image")
}

// requestUpscale sends one c8o8Fe and returns the download link for the upscaled image.
func requestUpscale(params, cid, cookie, sapisid, xsrf, proxyURL string, authuser int) (string, error) {
	freq, _ := json.Marshal([]interface{}{[]interface{}{[]interface{}{"c8o8Fe", params, nil, "generic"}}})
	form := url.Values{}
	form.Set("f.req", string(freq))
	form.Set("at", xsrf)
	sourcePath := "/app/" + strings.TrimPrefix(cid, "c_")
	if authuser > 0 {
		sourcePath = fmt.Sprintf("/u/%d%s", authuser, sourcePath)
	}
	endpoint := fmt.Sprintf(
		"%s/_/BardChatUi/data/batchexecute?rpcids=c8o8Fe&source-path=%s&bl=%s&hl=en&_reqid=%d&rt=c",
		geminiBase(authuser), url.QueryEscape(sourcePath), currentBL(proxyURL), time.Now().UnixNano()%1000000)
	headers := buildGeminiHeaders(cookie, sapisid, "")
	setAuthUserHeaders(headers, authuser)
	delete(headers, "x-goog-ext-525001261-jspb")
	status, _, body, err := uploadPost(endpoint, headers, []byte(form.Encode()), proxyURL)
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", fmt.Errorf("c8o8Fe HTTP %d: %s", status, truncate(string(body), 160))
	}
	// both link forms have been seen: gg-dl/ in browser captures, gg/ in plain-HTTP testing.
	urls := walkFramesForURLs(string(body), func(s string) bool {
		return strings.Contains(s, "lh3.googleusercontent.com/gg-dl/") ||
			strings.Contains(s, "lh3.googleusercontent.com/gg/")
	})
	if len(urls) == 0 {
		return "", fmt.Errorf("no download link in c8o8Fe response: %s", truncate(string(body), 160))
	}
	return urls[0], nil
}

// fetchUpscaledImages requests an upscale and download for every generated image in the response. If any one fails it
// returns an error overall, and the caller falls back to the original download method (without regenerating).
func fetchUpscaledImages(raw, cid, rid, cookie, sapisid, xsrf, proxyURL, defaultMime string, authuser int) ([]MediaArtifact, error) {
	if cid == "" || rid == "" || xsrf == "" {
		return nil, fmt.Errorf("missing conversation id / reply id / XSRF, cannot request upscale")
	}
	blocks := findImageGenBlocks(raw)
	_, _, rcid, _ := parseConvIDs(raw)
	if rcid == "" {
		rcid = rcidInTurnRe.FindString(raw)
	}
	if len(blocks) == 0 {
		// when the streaming response carries no info block, look in the conversation history.
		if body, err := pollHistoryRaw(cid, cookie, sapisid, xsrf, proxyURL, authuser); err == nil {
			if scoped, ok := historyTurn(body, rid); ok {
				body = scoped
			}
			blocks = findImageGenBlocks(body)
			if rcid == "" {
				rcid = rcidInTurnRe.FindString(body)
			}
		}
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("no image info block in response")
	}
	if rcid == "" {
		return nil, fmt.Errorf("no reply candidate id (rc_) in response")
	}
	var arts []MediaArtifact
	for _, b := range blocks {
		params, err := buildUpscaleParams(b, rid, rcid, cid)
		if err != nil {
			return nil, err
		}
		dl, err := requestUpscale(params, cid, cookie, sapisid, xsrf, proxyURL, authuser)
		if err != nil {
			return nil, err
		}
		mime, data, err := downloadUpscaled(upscaleDownloadURL(dl), cookie, proxyURL, defaultMime, authuser)
		if err != nil {
			return nil, err
		}
		// downloadBytes fills in the default type when it hits an HTML error page, so judge by the byte header.
		if sniff := http.DetectContentType(data); !strings.HasPrefix(sniff, "image/") {
			return nil, fmt.Errorf("upscaled download is not an image (%s, %d bytes)", sniff, len(data))
		} else if !strings.HasPrefix(mime, "image/") {
			mime = sniff
		}
		if !artifactSeen(arts, data) {
			arts = append(arts, MediaArtifact{Mime: mime, Data: data})
		}
	}
	return arts, nil
}
