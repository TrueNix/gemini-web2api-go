package app

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// egressIP is the public address Google sees for a request: the proxy exit for a
// proxied request, or the host's NAT address for a direct one. It cannot be read
// from the local socket (that only shows 127.0.0.1 / a private LAN address), so it
// is discovered through a public IP echo and cached per egress path.
const egressTTL = 5 * time.Minute

var egressProbeURLs = []string{
	"https://api.ipify.org",   // IPv4
	"https://api64.ipify.org", // IPv4 or IPv6 fallback
}

type egressResult struct {
	ip string
	at time.Time
}

var (
	egressMu    sync.RWMutex
	egressCache = map[string]egressResult{}
	egressNow   = time.Now
)

func cachedEgress(proxyURL string) string {
	egressMu.RLock()
	defer egressMu.RUnlock()
	r, ok := egressCache[proxyURL]
	if !ok || r.ip == "" || egressNow().Sub(r.at) > egressTTL {
		return ""
	}
	return r.ip
}

// egressDisplay is a read-only lookup used by the capture path. It never performs
// network I/O: the background prober fills the cache at startup and every few
// minutes. Until a proxy's exit is known, its host is a useful fallback.
func egressDisplay(proxyURL string) string {
	if ip := cachedEgress(proxyURL); ip != "" {
		return ip
	}
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil {
			return u.Hostname()
		}
	}
	return ""
}

func startEgressProbe() {
	go func() {
		probeEgressIPs()
		t := time.NewTicker(egressTTL)
		defer t.Stop()
		for range t.C {
			probeEgressIPs()
		}
	}()
}

func probeEgressIPs() {
	var wg sync.WaitGroup
	// Direct path.
	wg.Add(1)
	go func() { defer wg.Done(); probeEgress("") }()
	// Each enabled proxy has its own exit address.
	for _, p := range listProxies() {
		if !p.Enabled || strings.TrimSpace(p.URL) == "" {
			continue
		}
		wg.Add(1)
		go func(u string) { defer wg.Done(); probeEgress(u) }(p.URL)
	}
	wg.Wait()
}

func probeEgress(proxyURL string) {
	expanded := proxyURL
	if proxyURL != "" {
		if v, err := expandProxyEnv(proxyURL); err == nil {
			expanded = v
		}
	}
	ip, err := fetchEgressIP(expanded)
	if err != nil || ip == "" {
		return
	}
	egressMu.Lock()
	egressCache[proxyURL] = egressResult{ip: ip, at: egressNow()}
	egressMu.Unlock()
}

func fetchEgressIP(proxyURL string) (string, error) {
	tr := &http.Transport{
		Proxy:              nil,
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
	}
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return "", fmt.Errorf("parse proxy: %w", err)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	client := &http.Client{Transport: tr, Timeout: 8 * time.Second}
	var lastErr error
	for _, svc := range egressProbeURLs {
		req, err := http.NewRequest(http.MethodGet, svc, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("%s: HTTP %d", svc, resp.StatusCode)
			continue
		}
		ip := strings.TrimSpace(string(body))
		if net.ParseIP(ip) != nil {
			return ip, nil
		}
		lastErr = fmt.Errorf("%s: not an IP: %q", svc, ip)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no egress probe endpoint")
	}
	return "", lastErr
}
