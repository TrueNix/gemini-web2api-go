package app

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
)

// Two-step resumable, matching the browser capture. There is also a single-shot multipart path
// to content-push.googleapis.com (which uploads successfully too); two-step is chosen only to
// stay consistent with the browser.
const uploadHost = "https://push.clients6.google.com/upload/"

// uploadBytes 上传原始字节并声明文件 MIME，返回引用路径（形如 /contrib_service/ttl_1d/…）。
//
// 匿名也能传成功，但传上去的文件在对话里引用会被回 1100，所以调用方要自己确保有 cookie。
// proxyURL 必须跟正式请求同一出口，否则在 Google 眼里是两个会话共用文件。
func uploadBytes(cookie string, authuser int, proxyURL string, data []byte, filename string, mimeTypes ...string) (string, error) {
	declared := ""
	if len(mimeTypes) > 0 {
		declared = mimeTypes[0]
	}
	fileMIME, err := resolveFileMIME(filename, declared, data)
	if err != nil {
		return "", err
	}
	pushID, pctx, err := getUploadTokens(cookie, authuser, proxyURL)
	if err != nil {
		return "", fmt.Errorf("failed to get upload page parameters: %w", err)
	}
	if pushID == "" {
		return "", fmt.Errorf("no push_id in page, cannot upload")
	}

	base := map[string]string{
		"Origin":         "https://gemini.google.com",
		"Referer":        "https://gemini.google.com/",
		"X-Tenant-Id":    "bard-storage",
		"Push-ID":        pushID,
		"Accept":         "*/*",
		"Sec-Fetch-Site": "same-site",
		"Sec-Fetch-Mode": "cors",
		"Sec-Fetch-Dest": "empty",
	}
	if pctx != "" {
		base["X-Client-Pctx"] = pctx
	}
	if cookie != "" {
		base["Cookie"] = cookie
	}
	with := func(extra map[string]string) map[string]string {
		h := make(map[string]string, len(base)+len(extra))
		for k, v := range base {
			h[k] = v
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}

	// start gets a one-time upload URL. The body is plain text "File name: xxx" -- even though
	// Content-Type says urlencoded, don't infer the body shape from it.
	startHeaders := with(map[string]string{
		"Content-Type":                        "application/x-www-form-urlencoded;charset=UTF-8",
		"X-Goog-Upload-Command":               "start",
		"X-Goog-Upload-Protocol":              "resumable",
		"X-Goog-Upload-Header-Content-Length": strconv.Itoa(len(data)),
		"X-Goog-Upload-Header-Content-Type":   fileMIME,
	})
	status, respHead, body, err := uploadPost(uploadStartURL(authuser), startHeaders,
		[]byte("File name: "+sanitizeUploadName(filename)), proxyURL)
	if err != nil {
		return "", fmt.Errorf("upload start failed: %w", err)
	}
	if status != 200 {
		return "", fmt.Errorf("upload start returned HTTP %d: %s", status, truncate(string(body), 160))
	}
	putURL := respHead["x-goog-upload-url"]
	if putURL == "" {
		return "", fmt.Errorf("upload start did not return x-goog-upload-url")
	}

	// Send the bytes and finalize
	upHeaders := with(map[string]string{
		"Content-Type":          fileMIME,
		"X-Goog-Upload-Command": "upload, finalize",
		"X-Goog-Upload-Offset":  "0",
	})
	status, _, body, err = uploadPost(putURL, upHeaders, data, proxyURL)
	if err != nil {
		return "", fmt.Errorf("upload finalize failed: %w", err)
	}
	if status != 200 {
		return "", fmt.Errorf("upload finalize returned HTTP %d: %s", status, truncate(string(body), 160))
	}
	// The response body is the reference path. Not starting with "/" means we got an error page;
	// putting it into the payload may not make the server error, but the model sees an empty attachment.
	ref := strings.TrimSpace(string(body))
	if !strings.HasPrefix(ref, "/") {
		return "", fmt.Errorf("upload returned a non-reference path: %s", truncate(ref, 160))
	}
	return ref, nil
}

// sanitizeUploadName strips characters that would break the request body -- the filename goes into start's body as-is.
func sanitizeUploadName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "upload.bin"
	}
	return strings.NewReplacer("\r", "", "\n", "").Replace(name)
}

// uploadPost sends a POST via the same egress as the main request, returning the response headers too (start needs to read x-goog-upload-url).
func uploadPost(url string, headers map[string]string, body []byte, proxyURL string) (
	int, map[string]string, []byte, error) {
	if proxyURL != "" {
		req, err := http.NewRequest("POST", url, bytes.NewReader(body))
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
		h := map[string]string{}
		for k := range resp.Header {
			h[strings.ToLower(k)] = resp.Header.Get(k)
		}
		return resp.StatusCode, h, b, err
	}
	req, err := fhttp.NewRequest("POST", url, bytes.NewReader(body))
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
	h := map[string]string{}
	for k := range resp.Header {
		h[strings.ToLower(k)] = resp.Header.Get(k)
	}
	return resp.StatusCode, h, b, err
}

// uploadStartURL is the address of the upload start step. With multi-account login it needs
// ?authuser=N so the file is recorded under account N; without it the file is recorded under the
// default account, and account N referencing it in a conversation gets a 1100.
// The upload host is not on gemini.google.com, so the /u/N path is unusable; testing shows the
// X-Goog-AuthUser header and changing the Referer have no effect, only this query works. finalize
// uses the address returned by start and doesn't need it again.
func uploadStartURL(authuser int) string {
	if authuser > 0 {
		return uploadHost + "?authuser=" + strconv.Itoa(authuser)
	}
	return uploadHost
}
