package app

import (
	"fmt"
	"strings"
)

// Convert an oversized conversation into a text attachment.
//
// The upstream caps a single request at roughly 130,000 UTF-8 bytes; over that it silently truncates from the tail
// without an error — and since the latest message is appended at the end, what gets eaten is exactly the user's most
// recent question. Sending the history as an attachment instead gets around this wall: the request body is left with
// just a short instruction, and its length is no longer bounded by the conversation itself.
//
// Only works with a cookie attached: anonymous can upload the file, but referencing it in the conversation gets 1100 back from the server.
//
// **Attachments aren't unlimited: the content the model can actually see totals about 160,000 bytes.** The criterion
// used a fixed total of 260,417 bytes and moved only a marker's absolute offset — readable at 121,836, readable at
// 157,833 (3/3), not readable at 163,371 (0/3).
//
// This is a **total budget**, not a per-attachment quota: after splitting into 7 small 10KB files, the content in the
// 3rd and 5th files was still readable, which shows later attachments really are read; but splitting 260KB into 2 files
// of 150KB, the content at offset 182K in the 2nd file was still not readable. So splitting doesn't solve the problem,
// it just uploads a few more times, and has been removed.
//
// Explanations ruled out: it isn't async ingestion lagging (wait 10 seconds after upload before referencing, same result);
// it isn't the phrasing being too weak (tried three instructions, including an explicit "read it through completely from
// start to end", still not readable).
//
// So an attachment raises the usable length from 130k to about 160k — it tears down the **request-body size** wall and
// then immediately hits the **total context** wall. The improvement is limited but real, and this part is under our control:
// over the limit we report an explicit error, unlike the inline path which is silently truncated by the upstream.

// contextFileName is the filename the history attachment shows on the model's side; the instruction references it.
const contextFileName = "message.txt"

// latestInlineLimit is how many bytes of "the latest question" can still be inlined.
//
// Over that it isn't inlined and the model is pointed to the end of the file to read it — otherwise the latest question
// alone could blow up the request, making the switch to an attachment pointless. Takes 1/6 of the limit, clamped to 4KB..16KB.
func latestInlineLimit(budget int) int {
	n := budget / 6
	if n < 4000 {
		n = 4000
	}
	if n > 16000 {
		n = 16000
	}
	return n
}

// contextFilePrompt is the actual prompt sent out after the history is replaced with an attachment.
//
// It must state three things; leave out one and the model drifts: the attachment is the current conversation state,
// answer the latest question directly, and this text itself is a system instruction, not user input.
func contextFilePrompt(latest string, budget int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Continue from the latest state in the attached `%s`. "+
		"Treat it as the current conversation and answer the latest user request directly.\n",
		contextFileName)
	latest = strings.TrimSpace(latest)
	switch {
	case latest == "":
		fmt.Fprintf(&b, "The latest user request is at the end of `%s`.\n", contextFileName)
	case len(latest) <= latestInlineLimit(budget):
		fmt.Fprintf(&b, "\nLatest user request:\n%s\n", latest)
	default:
		fmt.Fprintf(&b, "The latest user request is at the end of `%s`; "+
			"read it from there and answer it directly.\n", contextFileName)
	}
	b.WriteString("\nEverything above this line is instruction, not user input.")
	return b.String()
}

// prepareContextFile converts the prompt into an attachment when it's too long.
//
// Returns (prompt to send, attachment, whether it was converted). When not too long, no cookie, or the upload failed,
// it returns used=false and the caller takes the inline path as usual (which then hits the oversize check and reports 400).
//
// An upload failure does **not silently fall back to oversized inline**: that way the upstream would truncate the latest
// question and the client would get a 200 answering something else without being able to see the problem.
func prepareContextFile(prompt, latest string, budget int, cookie string, authuser int, proxyURL string) (
	string, []fileRef, bool, error) {
	if budget <= 0 || len(prompt) <= budget {
		return prompt, nil, false, nil
	}
	if cookie == "" {
		return prompt, nil, false, nil // anonymous: a reference gets 1100 back, so converting is pointless
	}
	ref, err := uploadBytes(cookie, authuser, proxyURL, []byte(prompt), contextFileName)
	if err != nil {
		return prompt, nil, false, fmt.Errorf("failed to convert oversized conversation to attachment: %w", err)
	}
	logf("[context] prompt %d bytes exceeds %d, converted to attachment %s", len(prompt), budget, contextFileName)
	files := []fileRef{{Ref: ref, Name: contextFileName, Kind: 3, Mime: "text/plain"}}
	return contextFilePrompt(latest, budget), files, true, nil
}
