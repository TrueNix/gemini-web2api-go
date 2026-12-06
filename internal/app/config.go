package app

import (
	"encoding/json"
	"os"
	"sync"
)

type Config struct {
	Port           int    `json:"port"`
	Host           string `json:"host"`
	RetryAttempts  int    `json:"retry_attempts"`
	RetryDelaySec  int    `json:"retry_delay_sec"`
	RequestTimeout int    `json:"request_timeout_sec"`
	RetryOnTimeout bool   `json:"retry_on_timeout"`
	GeminiBL       string `json:"gemini_bl"`
	DefaultModel   string `json:"default_model"`
	LogRequests    bool   `json:"log_requests"`
	LogContent     bool   `json:"log_content"` // log full prompt/response bodies
	LogClient      bool   `json:"log_client"`  // log caller IP, port, User-Agent and allowlisted headers
	// TrustProxy picks where the caller IP comes from: "" = TCP peer, "xff" = X-Real-IP /
	// rightmost X-Forwarded-For from a loopback or private peer (nginx), "cf" = CF-Connecting-IP.
	TrustProxy    string `json:"trust_proxy"`
	CookieFile    string `json:"cookie_file"`
	Proxy         string `json:"proxy"` // only used to seed the proxy pool at startup, see seedProxiesFromConfig
	Impersonate   string `json:"impersonate"`
	DBPath        string `json:"db_path"`
	AdminToken    string `json:"admin_token"`
	AdminEnabled  bool   `json:"admin_enabled"`
	RetentionDays int    `json:"retention_days"`

	// DebugHTTP keeps every upstream request (method, URL, all headers, optional body
	// preview) in memory for the admin "HTTP Dump" page. On by default; --debug-http
	// also mirrors dumps to stderr. See debug_http.go.
	DebugHTTP bool `json:"debug_http"`

	// Per-IP rate limit (one slot = direct connection / or one proxy), 0 means no limit.
	// The default takes the low end of the measured 80-180 range, see the notes in ratelimit.go.
	PerIPConcurrent int `json:"per_ip_concurrent"` // instantaneous concurrency cap
	PerIPRPM        int `json:"per_ip_rpm"`        // requests-per-minute cap
	PerIPRPH        int `json:"per_ip_rph"`        // requests-per-hour cap

	// How long (minutes) a proxy stays out of the pool after being tripped by consecutive failures, 0 = no recovery.
	ProxyCooldownMin int `json:"proxy_cooldown_min"`
	// Whether to fall back to a direct connection when the proxy pool has no usable exit. Default false.
	FallbackDirect bool `json:"fallback_direct"`
	// Whether to only switch accounts (not egress) when the account's bound proxy is unavailable. Default false.
	StrictProxyBinding bool `json:"strict_proxy_binding"`
	// Whether to degrade to anonymous and keep running when the cookie is invalid. Default false.
	FallbackAnon bool `json:"fallback_anon"`
	// Whether to automatically scrape the latest bl version from the /app page. Default true.
	GeminiBLAuto bool `json:"gemini_bl_auto"`
	// UTF-8 byte cap on a single request's prompt, 0 = no limit.
	MaxPromptBytes int `json:"max_prompt_bytes"`
	// Whether to use Gemini's native conversation_id server-side multi-turn. Default false, see conversation.go.
	MultiTurn bool `json:"multi_turn"`
	// Whether to automatically delete the conversation left on gemini.google.com after the result is produced (#19, rpc GzXR5e).
	// Only effective when signed in (deletion needs XSRF); async best-effort, a failed delete is only logged and does not affect the response. Default false.
	AutoDeleteConversation bool `json:"auto_delete_conversation"`
	// Anonymous-first (#20): when this request does not need signed-in capabilities (plain text, no
	// thinking, no tools, no images), do not occupy a cookie account and go anonymous to save quota;
	// a login is only required when picking an account. Default false. See modelNeedsLogin.
	AnonFirst bool `json:"anon_first"`
	// Temporary chat (#34): set inner[45]=1 on the request to use Gemini web client's native
	// "temporary chat" — the conversation is not added to the account's conversation list and not
	// used for training, naturally replacing auto_delete_conversation (no need to send the delete
	// RPC). Only meaningful when signed in (anonymous never lands on an account anyway). Conflicts
	// with multi_turn: not sent while multi_turn is on, see temporaryChatEligible. Default false.
	TemporaryChat bool `json:"temporary_chat"`
	// Generated-image upscale (#62): after producing an image, send rpc c8o8Fe like the web's
	// "download original" and return the upscaled version (2x width and height, JPEG, in practice).
	// Requires signed-in; on upscale failure falls back to the original image, does not regenerate. Default false.
	ImageUpscale bool `json:"image_upscale"`
	// New protocol (#43): conversation goes through processSession (WebChannel) instead of the old
	// StreamGenerate. The backend is the same, only the transport layer changes; the old endpoint
	// still works, default false. Multi-turn continuation still uses the old endpoint, see webchannel.go.
	WebChannel bool `json:"web_channel"`
	// FirefoxFingerprint is the "browser fingerprint" experimental toggle (on top of #40): on →
	// force the Firefox/Zen fingerprint (TLS profile Firefox_147 + Firefox UA + drop the
	// Chromium-specific Sec-CH-UA); off → use Impersonate (default Chrome). Only a direct connection
	// is the full Firefox fingerprint; over a proxy the TLS layer is still Go's standard library (a
	// tunnel limitation, cannot be changed). Default false. See isFirefoxProfile / effectiveImpersonate in client.go.
	FirefoxFingerprint bool `json:"firefox_fingerprint"`
	// Strict model check (#41): when the server's self-reported model differs from the requested one
	// (silently downgraded after quota is exhausted), do not count the downgraded answer as success,
	// switch account and retry; if the whole pool is downgraded, return 429. Default false. See strict_model.go.
	StrictModel bool `json:"strict_model"`
	// How long (minutes) a downgraded account is cooled down on that model, 0 = not recorded. Web usage counts on a 5-hour rolling window, default 300.
	StrictModelCooldownMin int `json:"strict_model_cooldown_min"`
	// Stream keep-alive interval (seconds), 0 = off (default). See keepalive.go.
	StreamKeepaliveSec int `json:"stream_keepalive_sec"`
	// 空闲超时（秒，#81）：上游开流后连续这么多秒一个 chunk 都不来就掐断、当瞬时错误
	// 重试。0 = 关（默认）。总超时（request_timeout_sec）管不到"首字节到了但之后挂着"，
	// 这个补那个缺口。只老协议（StreamGenerate）生效，见 gemini.go 的 readBodyWithIdle。
	StreamIdleTimeoutSec int `json:"stream_idle_timeout_sec"`
}

var (
	cfg     Config
	cfgOnce sync.Once
)

func defaultConfig() Config {
	return Config{
		Port:           8083,
		Host:           "0.0.0.0",
		RetryAttempts:  3,
		RetryDelaySec:  2,
		RequestTimeout: 180,
		RetryOnTimeout: true,
		GeminiBL:       "boq_gemini-web-uiserver_20261007.01_p0",
		DefaultModel:   "gemini-3.6-flash",
		LogRequests:    true,
		DebugHTTP:      true,
		LogContent:     true,
		LogClient:      true,
		CookieFile:     "",
		Proxy:          "",
		Impersonate:    "chrome_146",
		DBPath:         "./data/gemini.db",
		AdminToken:     "",
		AdminEnabled:   true,
		RetentionDays:  30,
		// A single exit measures anywhere from 80 to 180 (determined by connection strategy and exit
		// quality), 188 on a static IP. RPH takes the low end of 80 to keep a conservative margin; a
		// deployment running at a low rate can go much higher — 800 requests at 10/minute across 110
		// minutes were never blocked.
		PerIPConcurrent: 5,
		PerIPRPM:        30,
		PerIPRPH:        80,
		// A blocked exit recovers automatically in 106-121 minutes in practice, so the cooldown is set to 120 minutes.
		ProxyCooldownMin: 120,
		FallbackDirect:   false,
		FallbackAnon:     false,
		GeminiBLAuto:     true,
		// In practice the upstream wall is at about 130k UTF-8 bytes: 129,950 bytes passed with
		// Chinese/English at 3/3, 135,990 bytes at 1/3, 141,920 bytes at 1/3. Take 128000 to leave a little margin.
		MaxPromptBytes:         128000,
		MultiTurn:              false,
		AutoDeleteConversation: false,
		AnonFirst:              true,
		TemporaryChat:          true,
		ImageUpscale:           false,
		WebChannel:             false,
		FirefoxFingerprint:     false,
		StrictModel:            false,
		StrictModelCooldownMin: 300,
	}
}

func loadConfig(path string) error {
	cfg = defaultConfig()
	if path == "" {
		for _, p := range []string{"./config.json", os.ExpandEnv("$HOME/.config/gemini-web2api/config.json")} {
			if _, err := os.Stat(p); err == nil {
				path = p
				break
			}
		}
	}
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &cfg)
}
