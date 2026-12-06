package app

import "testing"

// Invariant of temporaryChatEligible: a temporary chat is only taken when temporary_chat is on, and multi_turn always
// suppresses it (the two conflict — a temporary chat doesn't enter the conversation list, while multi-turn relies on
// the server keeping the session; see the temporaryChatEligible comment).
func TestTemporaryChatEligible(t *testing.T) {
	old := rtCfg()
	defer func() { rtMu.Lock(); rtVal = old; rtMu.Unlock() }()

	cases := []struct {
		temp, multi, want bool
	}{
		{false, false, false}, // both off
		{true, false, true},   // only temporary on -> takes effect
		{true, true, false},   // temporary + multi-turn -> multi-turn suppresses
		{false, true, false},  // only multi-turn on
	}
	for _, c := range cases {
		rtMu.Lock()
		rtVal.TemporaryChat = c.temp
		rtVal.MultiTurn = c.multi
		rtMu.Unlock()
		if got := temporaryChatEligible(); got != c.want {
			t.Errorf("temp=%v multi=%v => %v, want %v", c.temp, c.multi, got, c.want)
		}
	}
}

// 视频、音乐的产物只能从 hNvQHb 会话历史取，临时对话的会话 hNvQHb 是空壳（#102），
// 所以这两种一律不走临时对话；生图和文本照旧。
func TestTemporaryChatForSkipsHistoryTools(t *testing.T) {
	old := rtCfg()
	defer func() { rtMu.Lock(); rtVal = old; rtMu.Unlock() }()
	rtMu.Lock()
	rtVal.TemporaryChat = true
	rtVal.MultiTurn = false
	rtMu.Unlock()
	for tool, want := range map[int]bool{0: true, toolImage: true, toolVideo: false, toolMusic: false} {
		if got := temporaryChatFor(tool); got != want {
			t.Errorf("tool=%d => %v, 期望 %v", tool, got, want)
		}
	}
	rtMu.Lock()
	rtVal.TemporaryChat = false
	rtMu.Unlock()
	if temporaryChatFor(0) {
		t.Error("temporary_chat 关着时不该走临时对话")
	}
}
