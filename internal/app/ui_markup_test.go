package app

import (
	"encoding/json"
	"strings"
	"testing"
)

const uiSample = `Intro paragraph.

<Sequence>
  <Step subtitle="Tune first" title="Hold the Guitar">
    Sit up straight.
    * keep the thumb behind the neck
  </Step>
  <Step title="Learn Chords">
    Start with **Em** and **Am**.
  </Step>
</Sequence>

<Carousel>
  <Video component_placeholder_id="youtube_video_0" count="3" query="beginner guitar" source="youtube"/>
</Carousel>

<TemplateWidget header_title="Gear" templateName="checklist" component_placeholder_id="im_1">
` + "```json" + `
{"items":[{"id":"1","label":"Tuner","sublines":["clip-on"],"checked":false},{"id":"2","label":"Picks","checked":true}]}
` + "```" + `
</TemplateWidget>

<FollowUp label="Want a 7-day plan?" query="Give me a 7-day plan."/>

<ElicitationsGroup message="Where would you like to start?">
  <Elicitation label="Pick a guitar" query="Help me pick a guitar."/>
  <Elicitation label="Read tabs &amp; charts" query="How do I read tabs?"/>
</ElicitationsGroup>`

const uiWant = `Intro paragraph.

**1. Hold the Guitar** — Tune first

Sit up straight.
* keep the thumb behind the neck

**2. Learn Chords**

Start with **Em** and **Am**.

- [Lesson One](http://www.youtube.com/watch?v=a) — Andy
- [Lesson Two](http://www.youtube.com/watch?v=b)

**Gear**

- [ ] Tuner — clip-on
- [x] Picks

Want a 7-day plan?

Where would you like to start?
- Pick a guitar
- Read tabs & charts`

var uiSampleVideos = [][]uiVideo{{
	{Title: "Lesson One", URL: "http://www.youtube.com/watch?v=a", Channel: "Andy"},
	{Title: "Lesson Two", URL: "http://www.youtube.com/watch?v=b"},
}}

func TestRenderUIMarkup(t *testing.T) {
	if got := renderUIMarkup(uiSample, uiSampleVideos, true); got != uiWant {
		t.Fatalf("render result is wrong:\n%s", got)
	}
}

// Fed character by character in streaming mode, each step's output must be a prefix of the final
// output (so deltaTracker can diff correctly), and the last step equals the final output.
func TestRenderUIMarkupStreamingPrefix(t *testing.T) {
	final := renderUIMarkup(uiSample, uiSampleVideos, true)
	for i := 1; i <= len(uiSample); i++ {
		got := renderUIMarkup(uiSample[:i], uiSampleVideos, false)
		if !strings.HasPrefix(final, got) {
			t.Fatalf("output of the first %d bytes is not a prefix of the final output:\n%q", i, got)
		}
		if strings.Contains(got, "<") {
			t.Fatalf("output of the first %d bytes leaked a tag:\n%q", i, got)
		}
	}
	if got := renderUIMarkup(uiSample, uiSampleVideos, false); got != final {
		t.Fatalf("streaming output of the full input differs from the final output:\n%q", got)
	}
}

// Tags inside code fences, unknown tags, and tags not at the start of a line are all left untouched.
func TestRenderUIMarkupLeavesOtherTagsAlone(t *testing.T) {
	in := "Here is JSX:\n```jsx\n<Carousel>\n  <Video src=\"a.mp4\"/>\n</Carousel>\n```\n<MyWidget title=\"x\"/>\ntext <FollowUp label=\"a\"/>"
	if got := renderUIMarkup(in, nil, true); got != in {
		t.Fatalf("should not have been changed:\n%s", got)
	}
}

// Malformed blocks (when the upstream restarts generation midway, mixing a half tag with a new answer) are kept as-is, without swallowing the body in between.
func TestRenderUIMarkupMalformedKept(t *testing.T) {
	in := "<Carousel>\n  <Video component_placeholder_id=\"youtube_video_0\" query=\"half\nNew answer starts here.\n</Carousel>"
	if got := renderUIMarkup(in, nil, true); got != in {
		t.Fatalf("malformed block should be kept as-is:\n%s", got)
	}
	unclosed := "a\n<Sequence>\n  <Step title=\"x\">\n    body"
	if got := renderUIMarkup(unclosed, nil, true); got != unclosed {
		t.Fatalf("unclosed block should be kept as-is:\n%s", got)
	}
	if got := renderUIMarkup(unclosed, nil, false); got != "a" {
		t.Fatalf("unclosed block should be held back in streaming mode:\n%q", got)
	}
}

// When the video can't be matched to data, drop the whole block, leaving no pile of blank lines.
func TestRenderUIMarkupCarouselWithoutVideos(t *testing.T) {
	in := "before\n\n<Carousel>\n  <Video component_placeholder_id=\"youtube_video_0\"/>\n</Carousel>\n\nafter"
	if got := renderUIMarkup(in, nil, true); got != "before\n\nafter" {
		t.Fatalf("got %q", got)
	}
}

func TestVideosInLine(t *testing.T) {
	video := []interface{}{"Title A", "id", "http://www.youtube.com/watch?v=a", "Chan", nil}
	cand := make([]interface{}, 13)
	cand[0] = "rc_1"
	cand[1] = []interface{}{"text"}
	cand[12] = []interface{}{nil, nil, nil, nil, []interface{}{
		[]interface{}{nil, nil, nil, nil, []interface{}{[]interface{}{video}}},
	}}
	inner := make([]interface{}, 5)
	inner[4] = []interface{}{cand}
	innerJSON, _ := json.Marshal(inner)
	line, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", nil, string(innerJSON)}})
	got := videosInLine(string(line))
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != (uiVideo{"Title A", "http://www.youtube.com/watch?v=a", "Chan"}) {
		t.Fatalf("got %+v", got)
	}
}

// Image-generation placeholder links are removed in any position; when fed character by character in streaming mode, no half link is emitted, and each step is a prefix of the final output.
func TestStripImagePlaceholders(t *testing.T) {
	in := "Here you go:\n\nhttp://googleusercontent.com/image_generation_content/0_480\n\nand another http://googleusercontent.com/image_generation_content/1 done\nhttp://googleusercontent.com/image_generation_content/2_7"
	want := "Here you go:\n\n\nand another done\n"
	final := stripImagePlaceholders(in, true)
	if final != want {
		t.Fatalf("got %q", final)
	}
	for i := 1; i <= len(in); i++ {
		got := stripImagePlaceholders(in[:i], false)
		if !strings.HasPrefix(final, got) {
			t.Fatalf("output of the first %d bytes is not a prefix of the final output: %q", i, got)
		}
		if strings.Contains(got, "googleusercontent") || strings.HasSuffix(got, "http") {
			t.Fatalf("first %d bytes leaked a half placeholder link: %q", i, got)
		}
	}
	// Plain links are left untouched
	plain := "see http://example.com/x"
	if got := stripImagePlaceholders(plain, true); got != plain {
		t.Fatalf("got %q", got)
	}
}

func TestRenderUIMarkupSteps(t *testing.T) {
	in := "Intro.\n\n<Steps>\n  <Step subtitle=\"1 min\" title=\"Open the panel\">\n    Click **Extensions**.\n  </Step>\n  <Step title=\"Install\">\n    Press install.\n  </Step>\n</Steps>"
	seq := strings.ReplaceAll(strings.ReplaceAll(in, "<Steps>", "<Sequence>"), "</Steps>", "</Sequence>")
	got, want := renderUIMarkup(in, nil, true), renderUIMarkup(seq, nil, true)
	if got != want || strings.Contains(got, "<Step") {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
