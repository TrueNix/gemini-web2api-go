package app

import (
	"encoding/json"
	"html"
	"regexp"
	"strconv"
	"strings"
)

// Generative-UI component markup from the web client.
//
// Since 2026-11 the upstream writes component tags directly in the body text, and the
// web frontend renders them as cards:
//
//	<Sequence><Step title=… subtitle=…>正文</Step>…</Sequence>          步骤卡片
//	<Steps><Step …>…</Step>…</Steps>                                     步骤卡片（同上，另一个名字）
//	<Carousel><Video component_placeholder_id="youtube_video_N" …/></Carousel>  视频轮播
//	<ElicitationsGroup message=…><Elicitation label=… query=…/>…</ElicitationsGroup>  追问建议
//	<FollowUp label=… query=…/>                                         单条追问
//	<TemplateWidget header_title=… templateName="checklist">```json …```</TemplateWidget>  清单
//
// They appear both anonymously and when signed in; the flag at index 8 of the model
// header can't turn them off no matter how it's set, so we convert them to Markdown here,
// otherwise the client sees a pile of raw tags. A video's title/link isn't in the tag; it's
// in the same frame at inner[4][0][12][4][N][4][0] (N is the suffix of the placeholder id),
// present in the frame where the closing tag appears.
//
// Only recognize known tags at the start of a line and skip content inside code fences:
// don't clobber it when the user asks the model to write HTML/JSX.

// uiVideo is one entry in a video carousel.
type uiVideo struct {
	Title, URL, Channel string
}

var uiBlockTags = map[string]bool{
	"Sequence": true, "Steps": true, "Carousel": true, "ElicitationsGroup": true,
	"FollowUp": true, "TemplateWidget": true,
}

var (
	uiOpenRe  = regexp.MustCompile(`^<([A-Z][A-Za-z]*)(?:[\s/>]|$)`)
	uiAttrRe  = regexp.MustCompile(`([A-Za-z_][\w-]*)="([^"]*)"`)
	uiVideoRe = regexp.MustCompile(`^youtube_video_(\d+)$`)
)

// videosInLine extracts video carousel data from one frame; the index corresponds to the N in youtube_video_N.
func videosInLine(line string) [][]uiVideo {
	inner := innerOfLine(line)
	cand := jsonIndex(jsonIndex(inner, 4), 0)
	groups, _ := jsonIndex(jsonIndex(cand, 12), 4).([]interface{})
	var out [][]uiVideo
	for _, g := range groups {
		var vs []uiVideo
		items, _ := jsonIndex(jsonIndex(g, 4), 0).([]interface{})
		for _, it := range items {
			title, _ := jsonIndex(it, 0).(string)
			url, _ := jsonIndex(it, 2).(string)
			channel, _ := jsonIndex(it, 3).(string)
			if title != "" && url != "" {
				vs = append(vs, uiVideo{Title: title, URL: url, Channel: channel})
			}
		}
		out = append(out, vs)
	}
	return out
}

// innerOfLine parses the inner array out of a wrb.fr frame; returns nil if it isn't a content frame.
func innerOfLine(line string) []interface{} {
	if !strings.Contains(line, `"wrb.fr"`) {
		return nil
	}
	var arr []interface{}
	if json.Unmarshal([]byte(line), &arr) != nil || len(arr) == 0 {
		return nil
	}
	s, _ := jsonIndex(arr[0], 2).(string)
	var inner []interface{}
	if s == "" || json.Unmarshal([]byte(s), &inner) != nil {
		return nil
	}
	return inner
}

func jsonIndex(v interface{}, i int) interface{} {
	a, ok := v.([]interface{})
	if !ok || i < 0 || i >= len(a) {
		return nil
	}
	return a[i]
}

// renderUIMarkup converts the component tags in the body text to Markdown.
//
// final=false is used for streaming: unclosed components, and a possible half component at the
// start of the last line, are truncated there and not emitted, waiting for later frames to complete
// before rendering. This way each output is a prefix of the final output, so deltaTracker's prefix
// diff still holds.
func renderUIMarkup(text string, videos [][]uiVideo, final bool) string {
	if !strings.Contains(text, "<") {
		return text
	}
	lines := strings.Split(text, "\n")
	var out []string
	inFence := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		last := i == len(lines)-1
		if !final && last && uiMaybeOpening(trimmed) {
			break // half line at the end, possibly a component start; wait for the next frame
		}
		m := uiOpenRe.FindStringSubmatch(trimmed)
		if m == nil || !uiBlockTags[m[1]] {
			out = append(out, line)
			continue
		}
		name := m[1]
		end := -1
		if strings.HasSuffix(trimmed, "/>") {
			end = i
		} else {
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == "</"+name+">" {
					end = j
					break
				}
			}
		}
		if end < 0 {
			if final {
				out = append(out, line) // not closed, leave it as is
				continue
			}
			break
		}
		body := lines[i+1 : max(end, i+1)]
		if !uiBlockWellFormed(name, trimmed, body) {
			// malformed structure (when the upstream restarts generation midway it mixes a half tag with a new answer): leave it as is, don't swallow content
			out = append(out, lines[i:end+1]...)
			i = end
			continue
		}
		rendered := renderUIBlock(name, uiAttrs(trimmed), body, videos)
		if rendered == "" {
			// when discarding the whole block, also swallow one trailing blank line to avoid leaving consecutive blank lines
			if end+1 < len(lines) && strings.TrimSpace(lines[end+1]) == "" && len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
				end++
			}
		} else {
			out = append(out, rendered)
		}
		i = end
	}
	return strings.Join(out, "\n")
}

// uiMaybeOpening reports whether a line (possibly a half line) might be the start of a known component.
func uiMaybeOpening(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "<") {
		return false
	}
	name := trimmed[1:]
	if k := strings.IndexAny(name, " \t/>"); k >= 0 {
		return uiBlockTags[name[:k]]
	}
	// names not fully written yet, like "<" or "<Seq"
	for tag := range uiBlockTags {
		if strings.HasPrefix(tag, name) {
			return true
		}
	}
	return false
}

func uiAttrs(tagLine string) map[string]string {
	attrs := map[string]string{}
	for _, m := range uiAttrRe.FindAllStringSubmatch(tagLine, -1) {
		attrs[m[1]] = html.UnescapeString(m[2])
	}
	return attrs
}

// uiBlockWellFormed validates the component structure: the opening tag is on one line; every line
// in a carousel or elicitations group is a complete child tag; a sequence group may only have blank
// lines outside <Step>…</Step>. Blocks that don't qualify are not rendered.
func uiBlockWellFormed(name, open string, body []string) bool {
	if !strings.HasSuffix(open, ">") {
		return false
	}
	child := map[string]string{"Carousel": "<Video", "ElicitationsGroup": "<Elicitation"}[name]
	switch name {
	case "Carousel", "ElicitationsGroup":
		for _, l := range body {
			t := strings.TrimSpace(l)
			if t != "" && !(strings.HasPrefix(t, child) && strings.HasSuffix(t, "/>")) {
				return false
			}
		}
	case "Sequence", "Steps":
		inStep := false
		for _, l := range body {
			t := strings.TrimSpace(l)
			switch {
			case inStep && t == "</Step>":
				inStep = false
			case inStep:
			case strings.HasPrefix(t, "<Step") && strings.HasSuffix(t, "/>"):
			case strings.HasPrefix(t, "<Step") && strings.HasSuffix(t, ">"):
				inStep = true
			case t != "":
				return false
			}
		}
		return !inStep
	}
	return true
}

func renderUIBlock(name string, attrs map[string]string, body []string, videos [][]uiVideo) string {
	switch name {
	case "Sequence", "Steps":
		return renderUISequence(body)
	case "Carousel":
		return renderUICarousel(body, videos)
	case "ElicitationsGroup":
		var b strings.Builder
		b.WriteString(attrs["message"])
		for _, l := range body {
			a := uiAttrs(l)
			if a["label"] != "" {
				b.WriteString("\n- " + a["label"])
			}
		}
		return strings.TrimSpace(b.String())
	case "FollowUp":
		return attrs["label"]
	case "TemplateWidget":
		return renderUITemplate(attrs, body)
	}
	return ""
}

// renderUISequence renders each <Step> as a numbered bold subheading plus body text.
func renderUISequence(body []string) string {
	var parts []string
	n := 0
	for i := 0; i < len(body); i++ {
		t := strings.TrimSpace(body[i])
		if !strings.HasPrefix(t, "<Step") {
			continue
		}
		a := uiAttrs(t)
		var content []string
		if !strings.HasSuffix(t, "/>") {
			for i++; i < len(body) && strings.TrimSpace(body[i]) != "</Step>"; i++ {
				content = append(content, body[i])
			}
		}
		n++
		head := "**" + strconv.Itoa(n) + ". " + a["title"] + "**"
		if a["subtitle"] != "" {
			head += " — " + a["subtitle"]
		}
		if c := strings.TrimSpace(dedent(content)); c != "" {
			head += "\n\n" + c
		}
		parts = append(parts, head)
	}
	return strings.Join(parts, "\n\n")
}

// renderUICarousel replaces video placeholders with a list of links; if the data doesn't match, the whole block is dropped rather than leaving empty tags.
func renderUICarousel(body []string, videos [][]uiVideo) string {
	var items []string
	for _, l := range body {
		m := uiVideoRe.FindStringSubmatch(uiAttrs(l)["component_placeholder_id"])
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n >= len(videos) {
			continue
		}
		for _, v := range videos[n] {
			item := "- [" + v.Title + "](" + v.URL + ")"
			if v.Channel != "" {
				item += " — " + v.Channel
			}
			items = append(items, item)
		}
	}
	return strings.Join(items, "\n")
}

// renderUITemplate: a checklist template's JSON becomes a task list; other templates keep their title and original content.
func renderUITemplate(attrs map[string]string, body []string) string {
	head := ""
	if attrs["header_title"] != "" {
		head = "**" + attrs["header_title"] + "**\n\n"
	}
	raw := strings.TrimSpace(dedent(body))
	if attrs["templateName"] == "checklist" {
		js := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(raw, "```json"), "```"), "```")
		var data struct {
			Items []struct {
				Label    string   `json:"label"`
				Sublines []string `json:"sublines"`
				Checked  bool     `json:"checked"`
			} `json:"items"`
		}
		if json.Unmarshal([]byte(js), &data) == nil && len(data.Items) > 0 {
			var b strings.Builder
			for _, it := range data.Items {
				box := "[ ]"
				if it.Checked {
					box = "[x]"
				}
				b.WriteString("- " + box + " " + it.Label)
				if len(it.Sublines) > 0 {
					b.WriteString(" — " + strings.Join(it.Sublines, "; "))
				}
				b.WriteString("\n")
			}
			return head + strings.TrimRight(b.String(), "\n")
		}
	}
	return strings.TrimSpace(head + raw)
}

// dedent removes the leading whitespace common to all lines.
func dedent(lines []string) string {
	common := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " \t"))
		if common < 0 || n < common {
			common = n
		}
	}
	if common <= 0 {
		return strings.Join(lines, "\n")
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) >= common {
			out[i] = l[common:]
		} else {
			out[i] = strings.TrimLeft(l, " \t")
		}
	}
	return strings.Join(out, "\n")
}

// renderedTextsInLine is textsInLine plus component rendering and stripping of generated-image placeholder links. Video data is only parsed when the body actually contains a carousel.
func renderedTextsInLine(line string, final bool) []string {
	ts := textsInLine(line)
	var videos [][]uiVideo
	for i, t := range ts {
		if videos == nil && strings.Contains(t, "<Carousel") {
			videos = videosInLine(line)
		}
		ts[i] = stripImagePlaceholders(renderUIMarkup(t, videos, final), final)
	}
	return ts
}

// The body of an image-generation reply contains a line http://googleusercontent.com/image_generation_content/0_N,
// a placeholder the web frontend uses to position the image; it isn't openable. We download the real image separately
// and append it at the end, so this line is just noise to the client.
var imagePlaceholderRe = regexp.MustCompile(regexp.QuoteMeta(imageGenPlaceholderPrefix) + `\d+(?:_\d+)?[ \t]*\n?`)

// stripImagePlaceholders removes generated-image placeholder links from the body text, wherever they appear.
// When final=false, if the end is a half prefix of a placeholder link it's held back first, to avoid streaming out half a link.
func stripImagePlaceholders(text string, final bool) string {
	if !final {
		// when a placeholder link runs all the way to the end it may still be growing (0_ -> 0_480), hold back the whole segment
		if i := strings.LastIndex(text, imageGenPlaceholderPrefix); i >= 0 &&
			strings.Trim(text[i+len(imageGenPlaceholderPrefix):], "0123456789_") == "" {
			text = text[:i]
		}
	}
	if strings.Contains(text, imageGenPlaceholderPrefix) {
		text = imagePlaceholderRe.ReplaceAllString(text, "")
	}
	if !final {
		tail := text[strings.LastIndexAny(text, " \t\n")+1:]
		if tail != "" && strings.HasPrefix(imageGenPlaceholderPrefix, tail) {
			text = text[:len(text)-len(tail)]
		}
	}
	return text
}
