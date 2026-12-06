package app

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
)

// Reading images / videos: upload the image or video sent by the client as an
// attachment, then reference it in the conversation.
//
// 只有登录态可用 —— 匿名能把文件传上去，但一引用就被服务端回 1100。
// 附件类型位：1=图片、2=视频、3=普通文件、4=音频，跟上传和引用共用一套（见 gemini.go 文件元组）。
// 视频实测（抓包）：上传同一条 resumable、payload 文件元组第 2 位填 2、mime video/mp4，
// 模型能读出视频内容（回「这是一个包含图标动画的短片」）。

// Per-image size limit. The upstream gives no explicit number; pick a value that
// covers normal screenshots without dragging a single request out too long.
// Exceeding it errors out rather than forcing the upload -- a rejected upload
// yields a more confusing error message.
const maxImageBytes = 12 * 1024 * 1024

// Video size limit. Video base64 is stuffed into the JSON request body; too large
// drags a single request out for a long time, so pick a value that covers common
// short clips without hanging the request. Exceeding it errors out.
const maxVideoBytes = 50 * 1024 * 1024

// pendingUpload is an attachment not yet uploaded. The actual upload has to wait
// until the account and egress are chosen, so it is carried like this between the
// handler and streamGenerate.
type pendingUpload struct {
	Data []byte
	Name string
	Mime string
	Kind int // 1=图片，2=视频，3=普通文件，4=音频
}

// collectImages 从 OpenAI 格式的 messages 里收集附件（图片、视频、文档、音频）。
//
// 文档/音频认 file、input_file 和 Chat 的 input_audio；图片/视频认 image_url、input_image、
// video_url、input_video。
// 图片来源支持 data URL 和 http(s) 链接，后者会下载下来再传 —— 直接把链接给上游
// 是不行的，它只认自己存储里的附件。
func collectImages(messages []map[string]interface{}, proxyURL string) ([]pendingUpload, error) {
	var out []pendingUpload
	totalBytes := 0
	appendUpload := func(file pendingUpload) error {
		if len(out) >= maxAttachmentFiles {
			return fmt.Errorf("at most %d attachments per request", maxAttachmentFiles)
		}
		totalBytes += len(file.Data)
		if totalBytes > maxAttachmentBytes {
			return fmt.Errorf("attachments exceed the %d MiB total inline limit", maxAttachmentBytes>>20)
		}
		out = append(out, file)
		return nil
	}
	for _, m := range messages {
		parts, ok := m["content"].([]interface{})
		if !ok {
			continue
		}
		for _, c := range parts {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			var src string
			switch getStr(cm, "type") {
			case "input_audio":
				if len(out) >= maxAttachmentFiles {
					return nil, fmt.Errorf("at most %d attachments per request", maxAttachmentFiles)
				}
				audio, ok := cm["input_audio"].(map[string]interface{})
				if !ok {
					return nil, fmt.Errorf("audio %d: expected input_audio object", len(out)+1)
				}
				format := strings.ToLower(getStr(audio, "format"))
				mt := map[string]string{"wav": "audio/wav", "mp3": "audio/mpeg"}[format]
				if mt == "" {
					return nil, fmt.Errorf("audio %d: input_audio format must be wav or mp3", len(out)+1)
				}
				file, err := materializeDocument(map[string]interface{}{"type": "input_file", "filename": fmt.Sprintf("audio%d.%s", len(out)+1, format), "mime_type": mt, "file_data": getStr(audio, "data")}, len(out)+1)
				if err != nil {
					return nil, err
				}
				if err := appendUpload(file); err != nil {
					return nil, err
				}
				continue
			case "file", "input_file":
				if len(out) >= maxAttachmentFiles {
					return nil, fmt.Errorf("at most %d attachments per request", maxAttachmentFiles)
				}
				file, err := materializeDocument(cm, len(out)+1)
				if err != nil {
					return nil, err
				}
				if err := appendUpload(file); err != nil {
					return nil, err
				}
				continue
			case "image_url":
				if iu, ok := cm["image_url"].(map[string]interface{}); ok {
					src = getStr(iu, "url")
				} else {
					src = getStr(cm, "image_url")
				}
			case "input_image":
				src = firstNonEmpty(getStr(cm, "image_url"), getStr(cm, "url"), getStr(cm, "data"))
			case "video_url":
				if vu, ok := cm["video_url"].(map[string]interface{}); ok {
					src = getStr(vu, "url")
				} else {
					src = getStr(cm, "video_url")
				}
			case "input_video":
				src = firstNonEmpty(getStr(cm, "video_url"), getStr(cm, "url"), getStr(cm, "data"))
			default:
				continue
			}
			if strings.TrimSpace(src) == "" {
				continue
			}
			if len(out) >= maxAttachmentFiles {
				return nil, fmt.Errorf("at most %d attachments per request", maxAttachmentFiles)
			}
			img, err := materializeImage(src, proxyURL, len(out)+1)
			if err != nil {
				return nil, err
			}
			if err := appendUpload(img); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// materializeImage turns an image source into bytes ready to upload.
func materializeImage(src, proxyURL string, idx int) (pendingUpload, error) {
	if strings.HasPrefix(src, "data:") {
		return decodeDataURL(src, idx)
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return fetchImage(src, proxyURL, idx)
	}
	return pendingUpload{}, fmt.Errorf("image %d: unsupported source (want a data: URL or http(s) link)", idx)
}

// decodeDataURL parses data:<mime>;base64,<data>.
func decodeDataURL(src string, idx int) (pendingUpload, error) {
	comma := strings.Index(src, ",")
	if comma < 0 {
		return pendingUpload{}, fmt.Errorf("image %d: malformed data URL", idx)
	}
	meta, payload := src[5:comma], src[comma+1:]
	mime := "image/png"
	if i := strings.Index(meta, ";"); i > 0 {
		mime = meta[:i]
	} else if meta != "" {
		mime = meta
	}
	var data []byte
	var err error
	if strings.Contains(meta, "base64") {
		data, err = base64.StdEncoding.DecodeString(payload)
	} else {
		data = []byte(payload)
	}
	if err != nil {
		return pendingUpload{}, fmt.Errorf("image %d: bad base64: %w", idx, err)
	}
	return newMediaUpload(data, mime, idx)
}

// fetchImage downloads a remote image. It uses the same egress as the real
// request: pulling the image from a different IP while the conversation is sent
// from this IP buys nothing but extra latency and exposes one more egress.
func fetchImage(src, proxyURL string, idx int) (pendingUpload, error) {
	var body []byte
	var ctype string
	if proxyURL != "" {
		req, err := http.NewRequest("GET", src, nil)
		if err != nil {
			return pendingUpload{}, err
		}
		applyChromeHeaders(req)
		resp, err := getStdlibClient(proxyURL).Do(req)
		if err != nil {
			return pendingUpload{}, fmt.Errorf("image %d: fetch failed: %w", idx, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return pendingUpload{}, fmt.Errorf("image %d: fetch returned HTTP %d", idx, resp.StatusCode)
		}
		ctype = resp.Header.Get("Content-Type")
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
		if err != nil {
			return pendingUpload{}, err
		}
	} else {
		req, err := fhttp.NewRequest("GET", src, nil)
		if err != nil {
			return pendingUpload{}, err
		}
		applyBrowserFHeaders(req)
		resp, err := getTLSClient().Do(req)
		if err != nil {
			return pendingUpload{}, fmt.Errorf("image %d: fetch failed: %w", idx, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return pendingUpload{}, fmt.Errorf("image %d: fetch returned HTTP %d", idx, resp.StatusCode)
		}
		ctype = resp.Header.Get("Content-Type")
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
		if err != nil {
			return pendingUpload{}, err
		}
	}
	if i := strings.Index(ctype, ";"); i > 0 {
		ctype = ctype[:i]
	}
	if !strings.HasPrefix(ctype, "image/") && !strings.HasPrefix(ctype, "video/") {
		ctype = "image/png"
	}
	return newMediaUpload(body, ctype, idx)
}

// newMediaUpload 按 mime 决定这是图片还是视频：
//   - video/* → 附件类型位 2（跟抓包一致：文件元组 [路径,2,null,"video/mp4"]），上限 maxVideoBytes；
//   - 其余当图片 → 类型位 1，上限 maxImageBytes。
//
// 类型位 1/2 是服务端认媒体种类的开关，填错模型就按错的类型解析附件。
func newMediaUpload(data []byte, mime string, idx int) (pendingUpload, error) {
	if len(data) == 0 {
		return pendingUpload{}, fmt.Errorf("media %d: empty", idx)
	}
	if strings.HasPrefix(mime, "video/") {
		if len(data) > maxVideoBytes {
			return pendingUpload{}, fmt.Errorf("video %d: %d bytes exceeds the %d-byte limit",
				idx, len(data), maxVideoBytes)
		}
		return pendingUpload{
			Data: data, Mime: mime, Kind: 2,
			Name: fmt.Sprintf("video%d%s", idx, mediaExt(mime)),
		}, nil
	}
	if len(data) > maxImageBytes {
		return pendingUpload{}, fmt.Errorf("image %d: %d bytes exceeds the %d-byte limit",
			idx, len(data), maxImageBytes)
	}
	return pendingUpload{
		Data: data, Mime: mime, Kind: 1,
		Name: fmt.Sprintf("image%d%s", idx, mediaExt(mime)),
	}, nil
}

// mediaExt gives an extension based on the mime. The filename is shown to the
// model, and a mismatched extension can easily cause it to misjudge.
func mediaExt(mime string) string {
	switch mime {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/heic":
		return ".heic"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	default:
		if strings.HasPrefix(mime, "video/") {
			return ".mp4"
		}
		return ".png"
	}
}
