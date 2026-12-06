package app

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// tlsKeyLog is the shared SSLKEYLOGFILE-format sink for BOTH egress clients
// (getTLSClient, the direct tls-client path; and getStdlibClient, the proxied
// net/http path). nil means disabled. It is set once at startup by
// initTLSKeyLog, before any client is built, and only read afterwards — so the
// pointer itself needs no lock.
//
// Why this exists: it is the measurement switch for "what Google's server
// actually sees". crypto/tls and bogdanfinn/utls both accept a KeyLogWriter and
// write the TLS master secrets to it. Point Wireshark's tls.keylog_file at the
// same file and you can decrypt the rig's own egress to gemini.google.com and
// read, on the wire, the exact ClientHello (JA3/JA4), HTTP/2 headers, and Gemini
// browser-protocol frames — with the REAL fingerprint intact. A MITM proxy
// (Burp) would instead substitute its own Java ClientHello, so the keylog is the
// only capture path that preserves the signal DETECTION.md §3 is about.
var tlsKeyLog io.Writer

// lockedWriter serializes concurrent TLS secret writes. Each TLS handshake calls
// Write once per secret from its own connection goroutine; under the pool's
// concurrency those calls interleave, and a torn NSS-keylog line is unusable by
// Wireshark. The mutex keeps every line whole.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// initTLSKeyLog enables TLS master-secret logging to path (NSS key-log format,
// the format Wireshark's tls.keylog_file reads). Appends, so captures taken
// across restarts accumulate in one file. Must be called once before any egress
// client is built (both clients cache, and read tlsKeyLog at build time).
//
// SECURITY: this file decrypts every TLS session the proxy makes to Google.
// Treat it exactly like data/gemini.db — local only, never committed. The
// documented default path data/tls-keys.log is already covered by .gitignore
// (both the data/ and *.log rules); mode is 0600.
func initTLSKeyLog(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("tls-keylog: open %s: %w", path, err)
	}
	tlsKeyLog = &lockedWriter{w: f}
	return nil
}
