package app

import "testing"

func TestExpandProxyEnv(t *testing.T) {
	t.Setenv("PROXY_USER", "customer-acme")
	t.Setenv("PROXY_PASS", "s3cr3t")

	t.Run("expands both creds", func(t *testing.T) {
		got, err := expandProxyEnv("http://${PROXY_USER}:${PROXY_PASS}@proxy.example.com:7777")
		if err != nil {
			t.Fatal(err)
		}
		want := "http://customer-acme:s3cr3t@proxy.example.com:7777"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("no dollar is returned unchanged", func(t *testing.T) {
		raw := "http://user:pass@1.2.3.4:8080"
		got, err := expandProxyEnv(raw)
		if err != nil || got != raw {
			t.Fatalf("literal URL should pass through: got %q err %v", got, err)
		}
	})

	t.Run("missing var is an error, not empty expansion", func(t *testing.T) {
		got, err := expandProxyEnv("http://${PROXY_USER}:${PROXY_MISSING}@proxy.example.com:7777")
		if err == nil {
			t.Fatalf("unset var must error, got %q", got)
		}
		// On error the raw template is returned so a broken "customer-acme:@host"
		// never reaches the pool.
		if got != "http://${PROXY_USER}:${PROXY_MISSING}@proxy.example.com:7777" {
			t.Fatalf("on error the raw template must come back, got %q", got)
		}
	})
}
