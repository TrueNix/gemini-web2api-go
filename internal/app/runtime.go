package app

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

// RuntimeConfig is the part of the config that can be changed in the panel at any time and takes
// effect immediately.
//
// Deployment-time config (listen address, DB path, admin token, API key, cookie file) is **not
// here**: changing those requires a process restart anyway, so they belong in the environment /
// command of docker-compose.yml, and this also keeps credentials out of a web form. Only tuning
// params go here — restarting the service just to change a timeout would be silly.
//
// Value precedence: changed in the panel (stored in the kv table) > config.json / CLI flag > built-in default.
//
// Must-read when adding a field: panel save goes through whole-struct deserialization (admin.go's
// Decode(&RuntimeConfig)), while the frontend saveRtCfg builds the PUT body only from admin_ui's
// RT_GROUPS. A newly added field must be synced into RT_GROUPS, otherwise it is not in the body
// and gets parsed to its zero value and clobbered every time "Save and apply" is clicked
// (multi_turn was silently reset this way, even what was set in config.json was wasted, see #27).
type RuntimeConfig struct {
	RetryAttempts   int    `json:"retry_attempts"`
	RetryDelaySec   int    `json:"retry_delay_sec"`
	RequestTimeout  int    `json:"request_timeout_sec"`
	DefaultModel    string `json:"default_model"`
	PerIPConcurrent int    `json:"per_ip_concurrent"`
	PerIPRPM        int    `json:"per_ip_rpm"`
	PerIPRPH        int    `json:"per_ip_rph"`
	RetentionDays   int    `json:"retention_days"`
	LogRequests     bool   `json:"log_requests"`
	// DebugHTTP keeps every upstream request (method, full URL, all headers, optional
	// body preview) in memory; the admin "HTTP Dump" page shows/copies the latest 200.
	// On by default; Cookie / Authorization are redacted by default. --debug-http also
	// mirrors dumps to stderr. See debug_http.go.
	DebugHTTP bool `json:"debug_http"`
	// LogContent persists the full prompt and response body for each request.
	LogContent bool `json:"log_content"`
	// LogClient persists caller IP, port, User-Agent and allowlisted headers per request.
	LogClient   bool   `json:"log_client"`
	Impersonate string `json:"impersonate"`
	GeminiBL    string `json:"gemini_bl"`
	// ProxyCooldownMin is how long, in minutes, a proxy stays out of the pool after being tripped
	// by consecutive failures before being put back.
	// 0 = no recovery (tripping removes it permanently, requires a manual reset). Default 120, per the measured ban-recovery duration.
	ProxyCooldownMin int `json:"proxy_cooldown_min"`
	// FallbackDirect decides whether, when not a single proxy-pool exit is usable, to fall back to a direct connection or just 429.
	// Default false: configuring a proxy pool means you do not want to expose the host IP, and silently going direct would defeat that premise.
	FallbackDirect bool `json:"fallback_direct"`
	// StrictProxyBinding: when on and the account's bound proxy is full or cooling down, skip this
	// account this time (switch accounts) instead of switching to another egress; 429 if no account
	// can get out. Default false: availability first, switch egress and rebind when full.
	// Rebinding is still allowed when the bound proxy is deleted or manually disabled, otherwise the
	// account would be stuck forever.
	StrictProxyBinding bool `json:"strict_proxy_binding"`
	// FallbackAnon decides whether, when the cookie is invalid, to degrade to anonymous and keep running or just error out.
	// Default false: the anonymous tier cannot get 3.1 Pro / extended thinking / image generation, and after degrading the client cannot tell.
	FallbackAnon bool `json:"fallback_anon"`
	// GeminiBLAuto decides whether to periodically scrape the latest bl version from the /app page and override the value pinned above.
	GeminiBLAuto bool `json:"gemini_bl_auto"`
	// MaxPromptBytes is the UTF-8 byte cap on a single request's prompt; exceeding it errors out.
	// The unit is bytes, not tokens: in practice the upstream wall counts bytes, independent of language, see messages.go.
	// 0 = disable the check (sent as-is, silently truncated from the tail by upstream).
	MaxPromptBytes int `json:"max_prompt_bytes"`
	// MultiTurn, when enabled, uses Gemini's native conversation_id server-side multi-turn: a
	// continuation is recognized by the history prefix, and on a hit only the latest line is sent
	// while the history stays server-side, bypassing the single-request byte wall. Works anonymous
	// or signed-in, see conversation.go. Default false (keeps the current "assemble the full prompt
	// every turn" behavior). In practice multi-turn does not enlarge the context window, it only
	// keeps a long conversation from hitting the single-request wall — useful for long sessions like
	// Codex, useless for "feeding a long document".
	MultiTurn bool `json:"multi_turn"`
	// Automatically delete this conversation on gemini.google.com after the result is produced (#19). Only effective when signed in. Default false.
	AutoDeleteConversation bool `json:"auto_delete_conversation"`
	// Anonymous-first (#20): requests that do not need signed-in capabilities (plain text, no
	// thinking, no tools, no images) go anonymous and do not occupy a cookie account, saving account
	// quota; a login is only required when picking an account. Default false, see modelNeedsLogin.
	AnonFirst bool `json:"anon_first"`
	// Temporary chat (#34): set inner[45]=1 to use the web client's native "temporary chat" — not
	// added to the conversation list, not used for training, replacing auto_delete_conversation
	// (saves the delete RPC). Only meaningful when signed in, conflicts with multi_turn (not sent
	// while multi_turn is on). Default false, see temporaryChatEligible.
	TemporaryChat bool `json:"temporary_chat"`
	// Generated-image upscale (#62): after producing an image, send rpc c8o8Fe to fetch the upscaled
	// "download original" version from the web. Requires signed-in; on failure falls back to the
	// original image, does not regenerate. Default false, see image_upscale.go.
	ImageUpscale bool `json:"image_upscale"`
	// New protocol (#43): conversation goes through processSession, see webchannel.go. Default false.
	WebChannel bool `json:"web_channel"`
	// FirefoxFingerprint experimental toggle (on top of #40): on → force the Firefox/Zen fingerprint
	// (TLS Firefox_147 + Firefox UA + drop Sec-CH-UA); off → use Impersonate (default Chrome). Only a
	// direct connection is the full Firefox fingerprint; over a proxy the TLS layer is still Go's
	// standard library. Default false. See isFirefoxProfile / effectiveImpersonate.
	FirefoxFingerprint bool `json:"firefox_fingerprint"`
	// Strict model check (#41): when the self-reported model != the requested model, switch account
	// and retry; if the whole pool is downgraded, return 429. Default false.
	StrictModel bool `json:"strict_model"`
	// How long (minutes) a downgraded account is cooled down on that model, 0 = not recorded. Default 300 (the 5-hour usage window).
	StrictModelCooldownMin int `json:"strict_model_cooldown_min"`
	// RetryOnTimeout decides whether to retry after an upstream timeout (the full request_timeout_sec wait) (#70).
	// Default true keeps the original behavior; when off, a timeout errors out directly instead of waiting several more rounds per retry_attempts.
	RetryOnTimeout bool `json:"retry_on_timeout"`
	// StreamKeepaliveSec is how many idle seconds a streaming request waits before sending one keep-alive (#70), 0 = off (default).
	// Once on, a slow request opens the stream first, so a failure can only be reported inside the stream and the HTTP status is locked to 200, see keepalive.go.
	StreamKeepaliveSec int `json:"stream_keepalive_sec"`
	// StreamIdleTimeoutSec 是上游开流后连续多少秒收不到任何 chunk 就掐断重试（#81），
	// 0 = 关（默认）。总超时（request_timeout_sec）是整体 deadline，"首字节 2 秒就到、
	// 之后 200 多秒一个 chunk 不来"落在它的射程之外；这个盯帧间间隔，补那个缺口。掐断当
	// 瞬时错误重试（像空响应 1155），重发通常就拿到内容。只老协议生效，见 readBodyWithIdle。
	StreamIdleTimeoutSec int `json:"stream_idle_timeout_sec"`
}

const runtimeConfigKey = "runtime_config"

var (
	rtMu  sync.RWMutex
	rtVal RuntimeConfig
)

// initRuntimeConfig uses the startup config as the baseline, then overlays values changed in the panel.
// Must be called after the DB is opened.
func initRuntimeConfig() {
	base := RuntimeConfig{
		RetryAttempts:   cfg.RetryAttempts,
		RetryDelaySec:   cfg.RetryDelaySec,
		RequestTimeout:  cfg.RequestTimeout,
		RetryOnTimeout:  cfg.RetryOnTimeout,
		DefaultModel:    cfg.DefaultModel,
		PerIPConcurrent: cfg.PerIPConcurrent,
		PerIPRPM:        cfg.PerIPRPM,
		PerIPRPH:        cfg.PerIPRPH,
		RetentionDays:   cfg.RetentionDays,
		LogRequests:     cfg.LogRequests,
		DebugHTTP:       cfg.DebugHTTP,
		LogContent:      cfg.LogContent,
		LogClient:       cfg.LogClient,
		Impersonate:     cfg.Impersonate,
		GeminiBL:        cfg.GeminiBL,

		ProxyCooldownMin:   cfg.ProxyCooldownMin,
		FallbackDirect:     cfg.FallbackDirect,
		StrictProxyBinding: cfg.StrictProxyBinding,
		FallbackAnon:       cfg.FallbackAnon,
		GeminiBLAuto:       cfg.GeminiBLAuto,
		MaxPromptBytes:     cfg.MaxPromptBytes,
		MultiTurn:          cfg.MultiTurn,

		AutoDeleteConversation: cfg.AutoDeleteConversation,
		AnonFirst:              cfg.AnonFirst,
		TemporaryChat:          cfg.TemporaryChat,
		ImageUpscale:           cfg.ImageUpscale,
		WebChannel:             cfg.WebChannel,
		FirefoxFingerprint:     cfg.FirefoxFingerprint,
		StrictModel:            cfg.StrictModel,
		StrictModelCooldownMin: cfg.StrictModelCooldownMin,
		StreamKeepaliveSec:     cfg.StreamKeepaliveSec,
		StreamIdleTimeoutSec:   cfg.StreamIdleTimeoutSec,
	}
	replaceRetiredDefault(&base)
	if raw := kvGet(runtimeConfigKey); raw != "" {
		saved := base
		if err := json.Unmarshal([]byte(raw), &saved); err == nil {
			// Replace a retired default model before validating: otherwise a validation failure would discard the entire panel config.
			replaceRetiredDefault(&saved)
			if err := validateRuntimeConfig(saved); err == nil {
				base = saved
			} else {
				logf("[config] ignoring invalid runtime config in kv: %v", err)
			}
		}
	}
	rtMu.Lock()
	rtVal = base
	rtMu.Unlock()
}

// rtCfg returns a snapshot of the current runtime config.
func rtCfg() RuntimeConfig {
	rtMu.RLock()
	defer rtMu.RUnlock()
	return rtVal
}

// replaceRetiredDefault swaps a default model retired upstream for fallbackDefaultModel.
// An old deployment's config.json or panel may still have gemini-3.1-pro stored.
//
// Writes to stderr directly instead of via logf: logf only prints when log_requests is on, and
// this runs before the runtime config is loaded, when rtCfg() is still zero-valued, so logf would never print.
func replaceRetiredDefault(c *RuntimeConfig) {
	if m, ok := Models[c.DefaultModel]; ok && m.Retired != "" {
		fmt.Fprintf(os.Stderr, "[config] default model %s is retired, switching to %s\n", c.DefaultModel, fallbackDefaultModel)
		c.DefaultModel = fallbackDefaultModel
	}
}

// validateRuntimeConfig validates the values submitted from the panel.
//
// These numbers directly determine retry count, timeout and rate-limit quota — external input into
// a sensitive sink: 0 or negative would make the limiter reject forever or allow forever, and huge
// values can hang a single request for hours. The upper bounds are set wider than any reasonable
// use, only blocking clearly absurd input.
func validateRuntimeConfig(c RuntimeConfig) error {
	type rangeCheck struct {
		name     string
		v        int
		min, max int
	}
	for _, r := range []rangeCheck{
		{"retry_attempts", c.RetryAttempts, 1, 10},
		{"retry_delay_sec", c.RetryDelaySec, 0, 60},
		{"request_timeout_sec", c.RequestTimeout, 5, 1200},
		{"per_ip_concurrent", c.PerIPConcurrent, 0, 1000},
		{"per_ip_rpm", c.PerIPRPM, 0, 10000},
		{"per_ip_rph", c.PerIPRPH, 0, 100000},
		{"retention_days", c.RetentionDays, 1, 3650},
		{"proxy_cooldown_min", c.ProxyCooldownMin, 0, 10080},
		{"max_prompt_bytes", c.MaxPromptBytes, 0, 10000000},
		{"strict_model_cooldown_min", c.StrictModelCooldownMin, 0, 10080},
		{"stream_keepalive_sec", c.StreamKeepaliveSec, 0, 300},
		{"stream_idle_timeout_sec", c.StreamIdleTimeoutSec, 0, 600},
	} {
		if r.v < r.min || r.v > r.max {
			return fmt.Errorf("%s=%d out of allowed range [%d, %d]", r.name, r.v, r.min, r.max)
		}
	}
	if _, _, err := resolveModel(c.DefaultModel); err != nil {
		return fmt.Errorf("default_model unavailable: %v", err)
	}
	if c.Impersonate == "" {
		return fmt.Errorf("impersonate cannot be empty")
	}
	if c.GeminiBL == "" {
		return fmt.Errorf("gemini_bl cannot be empty")
	}
	return nil
}

// saveRuntimeConfig validates and persists, then takes effect immediately on success.
func saveRuntimeConfig(next RuntimeConfig) error {
	if err := validateRuntimeConfig(next); err != nil {
		return err
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := kvSet(runtimeConfigKey, string(b)); err != nil {
		return err
	}
	rtMu.Lock()
	rtVal = next
	rtMu.Unlock()
	logf("[config] runtime config updated")
	return nil
}
