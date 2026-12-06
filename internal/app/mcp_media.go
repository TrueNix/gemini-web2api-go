package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// MCP's media tools: image / music / video generation, sharing the same underlying chain as
// gemini-image / gemini-music in /v1/chat/completions and /v1/videos.
//
// Artifacts are returned using MCP's native image / audio content types (base64 in the data
// field, with mimeType), not stuffed into text: supporting clients render it as an attachment
// and won't feed hundreds of thousands of characters of base64 into the context as text.
// No unauthenticated public "short link" URL -- that would need extra storage, expiry, and
// external-address configuration, whereas the native content type already solves the "base64 in
// text hangs the client" problem.

func generateImageToolDef() map[string]interface{} {
	return map[string]interface{}{
		"name": "generate_image",
		"description": "Generate an image with Google Gemini (Nano Banana). Optionally pass " +
			"reference images to edit or restyle. The image is attached to the result; " +
			"don't repeat or re-describe it.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"prompt": map[string]interface{}{
					"type":        "string",
					"description": "What to draw, or how to change the reference images.",
				},
				"image_urls": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "Optional reference images: data: URLs or http(s) links.",
				},
			},
			"required": []interface{}{"prompt"},
		},
	}
}

func generateMusicToolDef() map[string]interface{} {
	return map[string]interface{}{
		"name": "generate_music",
		"description": "Generate a ~30 second music clip with Google Gemini (Lyria). " +
			"The audio is attached to the result.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"prompt": map[string]interface{}{
					"type":        "string",
					"description": "Style, mood, instruments, tempo, and so on.",
				},
			},
			"required": []interface{}{"prompt"},
		},
	}
}

// mcpGenerateMedia generates once with a media model and returns an MCP tool result.
func mcpGenerateMedia(model, prompt string, refs []string) (map[string]interface{}, error) {
	_, mc, err := resolveModel(model)
	if err != nil {
		return nil, err
	}
	var images []pendingUpload
	for i, src := range refs {
		img, err := materializeImage(src, "", i+1)
		if err != nil {
			return nil, err
		}
		images = append(images, img)
	}
	text, _, res, err := callGemini(prompt, prompt, mc, nil, images, nil, nil)
	if err != nil {
		return nil, err
	}
	var content []interface{}
	for _, a := range res.Artifacts {
		content = append(content, mcpMediaContent(a))
	}
	if len(content) == 0 {
		if text != "" { // 上游没出图，回了一段文字（如政策拒绝，#107）
			return nil, fmt.Errorf("no media generated; upstream replied: %s", text)
		}
		return nil, fmt.Errorf("no media in the response")
	}
	// Tell the model in one line that the artifacts are already in the result, so it doesn't restate / re-paste them in the body.
	note := fmt.Sprintf("Generated %d file(s); they are attached to this result.", len(content))
	return map[string]interface{}{"content": append([]interface{}{
		map[string]interface{}{"type": "text", "text": note}}, content...)}, nil
}

// mcpMediaContent picks the MCP content type by mime: image/* → image, audio/* → audio;
// everything else (e.g. video/mp4) has no corresponding type and is carried as an embedded
// resource blob. The mime comes from the upstream Content-Type at download time and doesn't
// necessarily match the tool (music isn't guaranteed to be audio/*), so it picks by mime, not by tool.
func mcpMediaContent(a MediaArtifact) map[string]interface{} {
	data := base64.StdEncoding.EncodeToString(a.Data)
	switch {
	case strings.HasPrefix(a.Mime, "image/"):
		return map[string]interface{}{"type": "image", "data": data, "mimeType": a.Mime}
	case strings.HasPrefix(a.Mime, "audio/"):
		return map[string]interface{}{"type": "audio", "data": data, "mimeType": a.Mime}
	}
	return map[string]interface{}{"type": "resource", "resource": map[string]interface{}{
		"uri": "gemini://artifact/" + randHex(8), "mimeType": a.Mime, "blob": data}}
}

// mcpStrings takes the string items from a JSON array argument, skipping empty strings.
func mcpStrings(v interface{}) []string {
	arr, _ := v.([]interface{})
	var out []string
	for _, it := range arr {
		if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func createVideoTaskToolDef() map[string]interface{} {
	return map[string]interface{}{
		"name": "create_video_task",
		"description": "Start generating a video with Google Gemini (Veo). Takes one to several " +
			"minutes; returns a task id to poll with get_video_status. Needs a paid account.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"prompt": map[string]interface{}{
					"type":        "string",
					"description": "What happens in the video.",
				},
				"size": map[string]interface{}{
					"type":        "string",
					"enum":        []interface{}{"1280x720", "720x1280"},
					"description": "1280x720 (16:9, default) or 720x1280 (9:16).",
				},
				"input_reference": map[string]interface{}{
					"type":        "string",
					"description": "Optional start frame: a data: URL or http(s) link to an image.",
				},
			},
			"required": []interface{}{"prompt"},
		},
	}
}

func getVideoStatusToolDef() map[string]interface{} {
	return map[string]interface{}{
		"name": "get_video_status",
		"description": "Check a video task from create_video_task. When completed, set " +
			"include_video to get the MP4 attached (several MB).",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{
					"type":        "string",
					"description": "The task id returned by create_video_task.",
				},
				"include_video": map[string]interface{}{
					"type":        "boolean",
					"description": "Attach the MP4 when the task is completed.",
				},
			},
			"required": []interface{}{"id"},
		},
	}
}

// mcpCreateVideo uses the same validation and job as POST /v1/videos: size, start frame, and errors out when the whole pool's quota is exhausted.
func mcpCreateVideo(args map[string]interface{}) (map[string]interface{}, error) {
	prompt := strings.TrimSpace(getStr(args, "prompt"))
	if prompt == "" {
		return nil, fmt.Errorf("prompt must not be empty")
	}
	size, err := videoSize(map[string]any{"size": getStr(args, "size")})
	if err != nil {
		return nil, err
	}
	var images []pendingUpload
	if ref := strings.TrimSpace(getStr(args, "input_reference")); ref != "" {
		img, err := materializeImage(ref, "", 1)
		if err != nil {
			return nil, fmt.Errorf("input_reference: %w", err)
		}
		images = append(images, img)
	}
	if exhausted, reset := videoPoolExhausted(); exhausted {
		return nil, fmt.Errorf("%s", videoPoolExhaustedError(reset))
	}
	return mcpVideoJobResult(startVideoJob("gemini-video", prompt, size, images, nil), false), nil
}

// mcpVideoJobResult writes the job status as text JSON (same shape as GET /v1/videos/{id});
// when completed and withVideo is set, it attaches the MP4 (embedded resource).
func mcpVideoJobResult(j *videoJob, withVideo bool) map[string]interface{} {
	videoJobsMu.Lock()
	state, _ := json.Marshal(j)
	status, mp4, mime := j.Status, j.mp4, j.mime
	videoJobsMu.Unlock()
	content := []interface{}{map[string]interface{}{"type": "text", "text": string(state)}}
	if withVideo && status == "completed" && len(mp4) > 0 {
		content = append(content, mcpMediaContent(MediaArtifact{Mime: mime, Data: mp4}))
	}
	return map[string]interface{}{"content": content}
}
