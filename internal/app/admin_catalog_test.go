package app

import "testing"

func TestModelCatalogOrderAndGroups(t *testing.T) {
	cat := modelCatalog()
	pos := map[string]int{}
	group := map[string]string{}
	for i, m := range cat {
		pos[m.ID] = i
		group[m.ID] = m.Group
		if Models[m.ID].Retired != "" {
			t.Fatalf("retired model %s listed", m.ID)
		}
	}
	for _, id := range []string{"gemini-3.6-flash", "gemini-4-hydrogen", "gemini-4-neon", "gemini-4-carbon"} {
		if _, ok := pos[id]; !ok {
			t.Fatalf("%s missing from catalog", id)
		}
	}
	if group["gemini-3.6-flash"] != "Gemini 3.6+" || group["gemini-4-carbon"] != "Gemini 4" ||
		group["gemini-4-neon-thinking"] != "Thinking" || group["gemini-image"] != "Media & tools" ||
		group["gemini-3.5-flash-lite"] != "Older & aliases" || group["gemini-4-argon"] != "Older & aliases" {
		t.Fatalf("unexpected groups: %v", group)
	}
	// 3.6 before 3.8 before the Gemini 4 family; Hydrogen < Neon < Carbon within Gemini 4.
	order := []string{"gemini-3.6-flash", "gemini-3.8-flash", "gemini-4-hydrogen", "gemini-4-neon", "gemini-4-carbon"}
	for i := 1; i < len(order); i++ {
		if pos[order[i-1]] > pos[order[i]] {
			t.Fatalf("%s should come before %s", order[i-1], order[i])
		}
	}
}

func TestModelCatalogMarksLoginOnlyUnavailableWithoutCookie(t *testing.T) {
	if hasCookie() {
		t.Skip("test DB has a cookie account")
	}
	for _, m := range modelCatalog() {
		if m.ID == "gemini-4-carbon" && (m.Available || !m.NeedsLogin) {
			t.Fatalf("4 Carbon without a cookie: available=%v needs_login=%v", m.Available, m.NeedsLogin)
		}
		if m.ID == "gemini-3.6-flash" && !m.Available {
			t.Fatal("3.6 Flash should be available anonymously")
		}
	}
}
