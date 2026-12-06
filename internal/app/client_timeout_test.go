package app

import (
	"testing"
	"time"
)

// Changing request_timeout_sec in the panel must take effect on new requests immediately: a cached client must not keep the old timeout.
func TestClientCacheFollowsTimeout(t *testing.T) {
	rtMu.Lock()
	saved := rtVal
	rtVal.RequestTimeout = 20
	rtMu.Unlock()
	defer func() { rtMu.Lock(); rtVal = saved; rtMu.Unlock() }()

	const proxy = "http://127.0.0.1:1"
	if got := getStdlibClient(proxy).Timeout; got != 20*time.Second {
		t.Fatalf("timeout = %v, want 20s", got)
	}
	rtMu.Lock()
	rtVal.RequestTimeout = 180
	rtMu.Unlock()
	if got := getStdlibClient(proxy).Timeout; got != 180*time.Second {
		t.Fatalf("after change timeout = %v, want 180s", got)
	}
	if getTLSClient() == nil {
		t.Fatal("tls client nil")
	}
}
