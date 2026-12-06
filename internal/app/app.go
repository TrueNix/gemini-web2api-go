package app

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

func logf(format string, args ...interface{}) {
	now := time.Now()
	msg := fmt.Sprintf(format, args...)
	raw := fmt.Sprintf("[%s] %s", now.Format("15:04:05"), msg)
	if rtCfg().LogRequests {
		fmt.Fprintln(os.Stderr, raw)
	}
	globalLogBuffer.Add(now, msg, raw)
}

// maskKey shows "sk-gemini-XXXX...YYYY" for banner. Empty stays empty.
func maskKey(k string) string {
	if k == "" {
		return "(disabled)"
	}
	if len(k) <= 12 {
		return "****"
	}
	return k[:12] + "..." + k[len(k)-4:]
}

// Run is the process entry point, called by main.go in the root directory.
func Run() {
	port := flag.Int("port", 0, "listening port (default: 8083 or config.json)")
	configPath := flag.String("config", "", "path to config.json")
	cookieFile := flag.String("cookie-file", "", "path to cookie file")
	proxy := flag.String("proxy", "", "HTTP proxy fallback when proxy pool is empty")
	impersonate := flag.String("impersonate", "", "TLS profile (chrome_146, chrome_133, firefox_147, ...)")
	dbPath := flag.String("db", "", "SQLite path (default: ./data/gemini.db)")
	adminToken := flag.String("admin-token", "", "admin token (empty = no auth, only safe on 127.0.0.1)")
	apiKey := flag.String("api-key", "", "API key for /v1/* (locked). Empty = use kv-table key (auto-gen on first boot, mutable from admin UI)")
	debugHTTP := flag.Bool("debug-http", false, "echo captured upstream requests to stderr (capture is on by default)")
	debugHTTPFile := flag.String("debug-http-file", "", "write --debug-http dumps to this file instead of stderr (append, 0600)")
	debugHTTPSecrets := flag.Bool("debug-http-secrets", false, "do not redact Cookie/Authorization values in --debug-http dumps")
	debugHTTPBody := flag.Int("debug-http-body", defaultDebugHTTPBodyLimit, "bytes of request body to include in --debug-http dumps (0 = headers only)")
	showVersion := flag.Bool("version", false, "print version and exit")
	backfill := flag.Bool("backfill-signals", false, "recompute derived signals (downgrade, refused) for historical rows, then exit")
	backfillDry := flag.Bool("dry-run", false, "with --backfill-signals: report counts without writing")
	tlsKeyLogPath := flag.String("tls-keylog", "", "write TLS master secrets (NSS key-log format) here so Wireshark can decrypt egress to Google; captures the real on-wire fingerprint. Local only, never commit. Falls back to $SSLKEYLOGFILE")
	flag.Parse()

	if *showVersion {
		fmt.Printf("gemini-web2api-go %s\n", Version)
		return
	}

	if err := loadConfig(*configPath); err != nil {
		fmt.Fprintf(os.Stderr, "config load error: %v\n", err)
		os.Exit(1)
	}
	if *port > 0 {
		cfg.Port = *port
	}
	if *cookieFile != "" {
		cfg.CookieFile = *cookieFile
	}
	if *proxy != "" {
		cfg.Proxy = *proxy
	}
	if *impersonate != "" {
		cfg.Impersonate = *impersonate
	}
	if *dbPath != "" {
		cfg.DBPath = *dbPath
	}

	// Maintenance mode: enrich historical rows and exit, no server. Honors --db / SQL_DSN via getDB().
	if *backfill {
		getDB()
		if err := backfillSignals(*backfillDry); err != nil {
			fmt.Fprintf(os.Stderr, "[backfill] failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if *adminToken != "" {
		cfg.AdminToken = *adminToken
	}
	if *debugHTTP {
		cfg.DebugHTTP = true
	}
	setupDebugHTTP(*debugHTTPFile, *debugHTTPSecrets, *debugHTTPBody, *debugHTTP || *debugHTTPFile != "")
	if envTok := os.Getenv("ADMIN_TOKEN"); envTok != "" && cfg.AdminToken == "" {
		cfg.AdminToken = envTok
	}

	// TLS key-log: enable before any egress client is built (clients cache and read
	// the sink at build time). Explicit flag wins; otherwise honor the ecosystem-
	// standard $SSLKEYLOGFILE so Wireshark/curl users get the expected behavior.
	keyLogPath := *tlsKeyLogPath
	if keyLogPath == "" {
		keyLogPath = os.Getenv("SSLKEYLOGFILE")
	}
	if err := initTLSKeyLog(keyLogPath); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	// boot DB and load proxy pool
	getDB()
	initHTTPDumpPersistence()
	initRuntimeConfig() // runtime config edited in the panel overrides the startup config
	initCustomCA()
	if *debugHTTP {
		// The command line is this run's explicit intent: even if the panel previously
		// stored debug_http=false, turn it on now (the panel can still disable it later).
		rtMu.Lock()
		rtVal.DebugHTTP = true
		rtMu.Unlock()
	}
	loadProxies()
	startEgressProbe()
	seedProxiesFromConfig() // --proxy / legacy static proxy merged into the proxy pool
	seedCookiesFromConfig() // --cookie-file / legacy single cookie merged into the cookie pool
	resolvedAPIKey := initAPIKey(*apiKey)
	initTokenizer()
	startScheduler()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "OPTIONS":
			handleOptions(w, r)
		case "GET":
			handleModels(w, r)
		default:
			writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	}))
	mux.HandleFunc("/v1/chat/completions", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "OPTIONS":
			handleOptions(w, r)
		case "POST":
			handleChatCompletions(w, r)
		default:
			writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	}))
	mux.HandleFunc("/v1/responses", requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "OPTIONS":
			handleOptions(w, r)
		case "POST":
			handleResponses(w, r)
		default:
			writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
	}))
	// /v1/videos —— OpenAI(Sora)-shaped async video generation. POST creates a job, GET polls, GET .../content downloads the MP4.
	mux.HandleFunc("/v1/videos", requireAPIKey(handleCreateVideo))
	mux.HandleFunc("/v1/videos/", requireAPIKey(handleVideoItem))
	// Google native Gemini API shape (/v1beta/models/{model}:generateContent, etc.), for the Google SDK
	// and gateways' Google provider. The translation layer is in gemini_api.go; underneath it shares the same chain as the OpenAI interface.
	mux.HandleFunc("/v1beta/models", requireAPIKey(handleGeminiModels))
	mux.HandleFunc("/v1beta/models/", requireAPIKey(handleGeminiModelItem))
	mux.HandleFunc("/v1/models/", requireAPIKey(handleV1GeminiAction)) // google-genai 3.x defaults to v1
	// MCP over HTTP (Streamable HTTP): same process and port as the OpenAI interface, exposes web_search.
	// Authenticated with the same API key; clients set Authorization: Bearer <key> to connect to this URL.
	mux.HandleFunc("/mcp", requireAPIKey(handleMCPHTTP))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			handleRoot(w, r)
		} else {
			writeJSON(w, 404, map[string]string{"error": "not found"})
		}
	})

	// ─── Admin UI + API ────────────────────────────────────────────────
	if cfg.AdminEnabled {
		mux.HandleFunc("/admin", handleAdminUI)
		mux.HandleFunc("/admin/", handleAdminUI)
		mux.HandleFunc("/admin/api/login", handleAdminLogin)
		mux.HandleFunc("/admin/api/logout", handleAdminLogout)
		mux.HandleFunc("/admin/api/stats", requireAuth(handleAdminStats))
		mux.HandleFunc("/admin/api/timeseries", requireAuth(handleAdminTimeseries))
		mux.HandleFunc("/admin/api/requests", requireAuth(handleAdminRequests))
		mux.HandleFunc("/admin/api/proxies", requireAuth(handleAdminProxies))
		mux.HandleFunc("/admin/api/proxies/", requireAuth(handleAdminProxyItem))
		mux.HandleFunc("/admin/api/apikey", requireAuth(handleAdminAPIKey))
		mux.HandleFunc("/admin/api/usage", requireAuth(handleAdminUsage))
		mux.HandleFunc("/admin/api/config", requireAuth(handleAdminConfig))
		mux.HandleFunc("/admin/api/cookies", requireAuth(handleAdminCookies))
		mux.HandleFunc("/admin/api/cookies/", requireAuth(handleAdminCookieItem))
		mux.HandleFunc("/admin/api/cookies/sync", requireAuth(handleAdminCookieSync))
		mux.HandleFunc("/admin/api/test", requireAuth(handleAdminTest))
		mux.HandleFunc("/admin/api/video-quota", requireAuth(handleAdminVideoQuota))
		mux.HandleFunc("/admin/api/logs", requireAuth(handleAdminLogs))
		mux.HandleFunc("/admin/api/httpdump", requireAuth(handleAdminHTTPDump))
		mux.HandleFunc("/admin/api/ca", requireAuth(handleAdminCA))
		mux.HandleFunc("/admin/api/chat", requireAuth(handleAdminChat))
	}

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	server := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // streaming responses can be long
	}
	// 先绑定端口再打印横幅：端口被占时不会印出 Listening，印出来时端口已经能连，
	// 拉起本程序的父进程可以把 Listening 这一行当就绪信号（#101）。
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}

	cookieStatus := "none (anonymous)"
	if total, enabled := accountCount(); enabled > 0 {
		cookieStatus = fmt.Sprintf("%d/%d in pool", enabled, total)
	}
	proxyStatus := "none (direct)"
	if n := len(listProxies()); n > 0 {
		proxyStatus = fmt.Sprintf("%d in pool", n)
	}
	var modelNames []string
	for n := range availableModels() {
		modelNames = append(modelNames, n)
	}
	sort.Strings(modelNames)

	fmt.Printf("gemini-web2api-go v%s\n", Version)
	fmt.Printf("  Listening:   http://%s:%d\n", cfg.Host, ln.Addr().(*net.TCPAddr).Port)
	fmt.Printf("  Base URL:    http://localhost:%d/v1\n", cfg.Port)
	fmt.Printf("  API key:     %s%s\n", maskKey(resolvedAPIKey),
		map[bool]string{true: "  (locked by flag/env)", false: "  (mutable in admin UI)"}[apiKeyLocked])
	if cfg.AdminEnabled {
		authMode := "no auth (open)"
		if cfg.AdminToken != "" {
			authMode = "token auth"
		}
		fmt.Printf("  Admin UI:    http://localhost:%d/admin  (%s)\n", cfg.Port, authMode)
	}
	fmt.Printf("  DB:          %s\n", cfg.DBPath)
	fmt.Printf("  Models:      %v\n", modelNames)
	fmt.Printf("  Cookie:      %s\n", cookieStatus)
	fmt.Printf("  Proxy:       %s\n", proxyStatus)
	fmt.Printf("  Impersonate: %s\n", rtCfg().Impersonate)
	if keyLogPath != "" {
		fmt.Printf("  TLS keylog:  %s  ⚠ decrypts egress to Google; local only, never commit\n", keyLogPath)
	}
	tokInfo := "chars/4 (fallback)"
	if tokenizerOK {
		tokInfo = "tiktoken cl100k_base"
	}
	fmt.Printf("  Tokenizer:   %s\n", tokInfo)
	fmt.Printf("  Per-IP rate limit: concurrency=%d / RPM=%d / RPH=%d\n",
		rtCfg().PerIPConcurrent, rtCfg().PerIPRPM, rtCfg().PerIPRPH)
	fmt.Printf("  Retry:       %dx / %ds\n", rtCfg().RetryAttempts, rtCfg().RetryDelaySec)
	fmt.Println()
	warnEnvProxyIgnored()

	if err := server.Serve(ln); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
}

// warnEnvProxyIgnored prints a reminder when proxy environment variables are set
// but the proxy pool is empty.
//
// The convention on Linux is that HTTP clients automatically read HTTP_PROXY /
// ALL_PROXY (the Go standard library has http.ProxyFromEnvironment ready to use);
// we use explicit http.ProxyURL and read none of them. This is intentional: a
// casual export on the host would silently change the egress IP while the panel
// still shows a direct connection, misleading you during triage. But "not taking
// effect with no feedback" is equally hard to debug -- some users injected these
// variables the usual systemd drop-in way and spent a long time discovering it
// has to be configured in the panel. So, not reading them is fine, but say so.
func warnEnvProxyIgnored() {
	// Check both case forms but report only one name: Windows env vars are
	// case-insensitive, and listing them all would produce noise like
	// "HTTPS_PROXY / https_proxy" that looks like two variables.
	var set []string
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		if os.Getenv(k) != "" || os.Getenv(strings.ToLower(k)) != "" {
			set = append(set, k)
		}
	}
	if len(set) == 0 || len(listProxies()) > 0 {
		return
	}
	fmt.Printf("  ⚠ detected proxy env vars %s, but this program does **not** read them; currently using a direct connection.\n"+
		"    Add them in the panel's \"Proxy Pool\", or use the --proxy startup flag (it imports into the proxy pool at startup).\n\n",
		strings.Join(set, " / "))
}
