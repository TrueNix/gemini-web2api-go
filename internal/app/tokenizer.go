package app

import (
	"fmt"
	"os"
	"sync"

	"github.com/pkoukk/tiktoken-go"
)

// tiktoken cl100k_base — GPT-4 BPE. Google has not published Gemini's real tokenizer, but at the
// BPE level the rules are similar, far more accurate than chars/4 for mixed Chinese/English (within ±20% deviation for Chinese in practice).
//
// Loaded into memory once (~5MB), with each subsequent Encode in the microsecond range.
var (
	tokenizer     *tiktoken.Tiktoken
	tokenizerOnce sync.Once
	tokenizerOK   bool
)

func initTokenizer() {
	tokenizerOnce.Do(func() {
		// On first load tiktoken-go downloads cl100k_base.tiktoken (~3MB) from a remote,
		// caching it to ${TIKTOKEN_CACHE_DIR} or ${HOME}/.cache/tiktoken.
		// In a docker image it is recommended to cache it ahead of time at docker build.
		t, err := tiktoken.GetEncoding("cl100k_base")
		if err != nil {
			fmt.Fprintf(os.Stderr, "[tokenizer] init failed (will fall back to chars/4): %v\n", err)
			return
		}
		tokenizer = t
		tokenizerOK = true
	})
}

// countTokens returns the approximate token count of the text.
// Falls back to the chars/4 estimate when the tokenizer failed to load.
func countTokens(s string) int {
	if !tokenizerOK || tokenizer == nil {
		return len(s) / 4
	}
	return len(tokenizer.Encode(s, nil, nil))
}
