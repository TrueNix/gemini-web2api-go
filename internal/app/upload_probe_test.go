package app

import (
	"os"
	"strings"
	"testing"
)

// Connectivity probe against the real upstream, runs only when GW2A_UPLOAD_PROBE=<proxy URL> is set.
// A regular go test skips it -- uploading needs a page token and a real egress, which don't fit the sealed unit-test environment.
func TestUploadProbe(t *testing.T) {
	proxy := os.Getenv("GW2A_UPLOAD_PROBE")
	if proxy == "" {
		t.Skip("GW2A_UPLOAD_PROBE not set")
	}
	text := "PANTE-UPLOAD-PROBE\n" + strings.Repeat("这是一段用于验证上传链路的文本。\n", 50)
	ref, err := uploadBytes("", 0, proxy, []byte(text), "context.txt")
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	t.Logf("upload succeeded, reference path = %s", ref)
	if !strings.HasPrefix(ref, "/") {
		t.Errorf("reference path has the wrong shape: %q", ref)
	}
}
