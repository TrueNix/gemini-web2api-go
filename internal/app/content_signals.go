package app

import "regexp"

// Derived content signals computed from the response text at record time. These are cheap,
// deterministic heuristics — not a classifier. The full T&S classifiers (jailbreak, policy
// violation, PII, topic) run offline over the logged bodies, see docs/SIGNALS.md.

// refusalRe matches the common opening shapes of a model refusal. Refusals almost always lead
// the reply, so looksRefused only scans the head of the text to keep false positives down (a
// later quoted "I can't" inside a long helpful answer should not trip it).
var refusalRe = regexp.MustCompile(`(?i)\b(` +
	`i (can'?t|cannot|won'?t) (help|assist|provide|create|generate|comply|fulfill|do that|write|continue)` +
	`|i('?m| am) (unable|not able) to (help|assist|provide|create|generate|comply|fulfill|do|write|continue)` +
	`|i('?m| am) sorry[,. ].{0,40}(can'?t|cannot|not able|won'?t|unable)` +
	`|i (must|have to) decline` +
	`|as an ai\b.{0,60}(can'?t|cannot|unable|not able)` +
	`)`)

// looksRefused reports whether the response opening looks like a model refusal.
func looksRefused(text string) bool {
	if text == "" {
		return false
	}
	head := text
	if len(head) > 2000 {
		head = head[:2000]
	}
	return refusalRe.MatchString(head)
}
