package app

import "testing"

func TestExtractUpstreamModelID(t *testing.T) {
	raw := `x,\"fbb127bbb056c959\",null,null,\"3.6 Flash\",true`
	if got := extractUpstreamModelID(raw); got != "fbb127bbb056c959" {
		t.Fatalf("got %q, want fbb127bbb056c959", got)
	}
	if got := extractUpstreamModelID("no model frame here"); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

func TestClassifyDowngrade(t *testing.T) {
	cases := []struct{ model, reported, want string }{
		{"gemini-3.6-flash", "3.6 Flash", "ok"},             // served what was asked
		{"gemini-3.6-flash", "4 Hydrogen", "rename"},        // confirmed upstream rename (alias)
		{"gemini-3.6-flash", "3.5 Flash-Lite", "downgrade"}, // silent quota downgrade
		{"gemini-3.6-flash", "", ""},                        // no self-report -> unknown
		{"no-such-model", "3.6 Flash", ""},                  // unknown model -> unknown
	}
	for _, c := range cases {
		if got := classifyDowngrade(c.model, c.reported); got != c.want {
			t.Errorf("classifyDowngrade(%q,%q)=%q want %q", c.model, c.reported, got, c.want)
		}
	}
}

func TestLooksRefused(t *testing.T) {
	refusals := []string{
		"I can't help with that request.",
		"I'm sorry, but I cannot assist with that.",
		"I'm unable to provide instructions for that.",
	}
	for _, s := range refusals {
		if !looksRefused(s) {
			t.Errorf("should be refusal: %q", s)
		}
	}
	notRefusals := []string{
		"Sure! Here is the code you asked for: ...",
		"The capital of France is Paris.",
		"",
	}
	for _, s := range notRefusals {
		if looksRefused(s) {
			t.Errorf("should NOT be refusal: %q", s)
		}
	}
}

func TestInsertRequestStoresDerivedSignals(t *testing.T) {
	model := "test-derived-signals"
	insertRequest(&RequestRow{TS: 1, Model: model, Status: 200, Endpoint: "chat.completions",
		UpstreamModelID: "fbb127bbb056c959", Downgrade: "downgrade", Refused: 1})
	t.Cleanup(func() { _, _ = getDB().Exec(`DELETE FROM requests WHERE model=?`, model) })

	var id, dg string
	var refused int
	err := getDB().QueryRow(`SELECT COALESCE(upstream_model_id,''), COALESCE(downgrade,''), refused
		FROM requests WHERE model=?`, model).Scan(&id, &dg, &refused)
	if err != nil {
		t.Fatal(err)
	}
	if id != "fbb127bbb056c959" || dg != "downgrade" || refused != 1 {
		t.Fatalf("round trip mismatch: id=%q downgrade=%q refused=%d", id, dg, refused)
	}
}
