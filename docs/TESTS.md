# Test documentation

Generated from the Go test suite (`internal/app/*_test.go`) by `scripts/gen_test_docs.py`; regeneratable.

Total tests: 287

## Cookie & proxy seeding

| # | Test | File | What it verifies |
|---|---|---|---|
| 1 | TestMigrateLegacyCookie | seed_test.go | Legacy single google_cookie kv value migrates into the account pool once, keeps the original kv value for rollback, and is not revived after the user deletes it. |
| 2 | TestMigrateLegacyCookieWithoutSAPISID | seed_test.go | A legacy cookie missing SAPISID is still admitted on migration (no silent downgrade to anonymous), yet a manual panel add of the same value is still rejected. |
| 3 | TestMigrateLegacyCookieBadValueKeepsRetrying | seed_test.go | A legacy cookie that fails to normalize does not enter the pool, is not marked migration-done, and its original value is preserved for a later retry. |
| 4 | TestProxySchemeCaseInsensitive | seed_test.go | An uppercase HTTP:// proxy scheme is accepted on upgrade (url.Parse lowercases it) so the proxy keeps working. |
| 5 | TestMigrateLegacyProxyRejectedKeepsRetrying | seed_test.go | A scheme-less legacy proxy is rejected without marking migration done or rewriting any byte of the runtime_config blob. |
| 6 | TestMigrateLegacyProxyOK | seed_test.go | A valid legacy proxy migrates into the pool once, is idempotent across restarts, and leaves runtime_config untouched. |
| 7 | TestSeededProxyReplacedOnChange | seed_test.go | Changing the --proxy startup arg replaces (not accumulates) the seeded entry, and removing it entirely takes the entry down. |
| 8 | TestSeededProxyRespectsPanelEdits | seed_test.go | When the startup proxy arg is unchanged, seeding leaves the pool alone, so a panel-disabled seeded proxy is not re-enabled on restart. |
| 9 | TestSeededProxySkipsExistingURL | seed_test.go | Seeding a proxy URL the user already added manually does not create a duplicate. |
| 10 | TestSeededCookieFileRotates | seed_test.go | --cookie-file seeding trims whitespace, skips re-insert on unchanged content, and replaces (not accumulates) the entry when the file content rotates. |
| 11 | TestSeededCookieFileMissingKeepsPool | seed_test.go | When the cookie file can't be read (e.g. unmounted volume), the existing seeded cookie is kept rather than taken down. |
| 12 | TestMigrateLegacyCookieJSONForm | seed_test.go | A JSON-form legacy cookie is normalized to a bare cookie string before entering the pool, so SAPISID extraction works. |
| 13 | TestSeedNoop | seed_test.go | With no legacy config, seeding creates no accounts or proxies and hasCookie stays false. |

## Cookie auth guard

| # | Test | File | What it verifies |
|---|---|---|---|
| 14 | TestAutoDisableAfterAuthFailures | cookie_guard_test.go | An account auto-disables only after maxCookieAuthFailures consecutive auth failures, not before. |
| 15 | TestNonAuthFailureDoesNotDisable | cookie_guard_test.go | Non-auth failures (302 / network errors) never increment fail_count or disable the account. |
| 16 | TestSuccessResetsFailCount | cookie_guard_test.go | A success resets the consecutive-failure count so later sporadic failures don't accumulate to the disable threshold. |
| 17 | TestUpdateAccountCookieIdentityGuard | cookie_guard_test.go | A refreshed cookie is written back only when SAPISID and __Secure-1PSID match the stored identity; a changed identity is discarded. |
| 18 | TestXSRFErrBlamesCookie | cookie_guard_test.go | xsrfErrBlamesCookie counts only cookie-caused failures (401/403/login-302/'no SNlM0e') and excludes /sorry-302, 429/502, EOF, and network errors. |
| 19 | TestAppPageStatusErrorText | cookie_guard_test.go | The app-page status error renders the exact 'fetch /app: HTTP <code>[ -> host/path]' text relied on by downstream substring matching. |
| 20 | TestExplainCookieFailureSorry | cookie_guard_test.go | A /sorry 302 is explained as upstream rate-limiting (try another proxy), while a login 302 is explained as an invalid cookie. |
| 21 | TestAppPageErrorMissingOSID | cookie_guard_test.go | A login 302 for a cookie lacking OSID is flagged MissingOSID, blamed on the cookie, and explained as needing a re-export from a gemini.google.com page; OSID present, __Secure-OSID only, /sorry redirects and anonymous requests are handled correctly. |
| 22 | TestAccountAuthUser | cookie_guard_test.go | An account's authuser index defaults to 0, is settable/readable, and out-of-range values (<0 or >maxAuthUser) are rejected leaving the prior value intact. |

## Cookie refresh

| # | Test | File | What it verifies |
|---|---|---|---|
| 23 | TestMergeSetCookie | cookie_refresh_test.go | mergeSetCookie applies refreshed SIDCC/__Secure-1PSIDCC values, keeps cookies not sent down, and drops the old values. |
| 24 | TestMergeSetCookieAddsNew | cookie_refresh_test.go | A brand-new cookie key in the Set-Cookie response is appended rather than dropped. |
| 25 | TestMergeSetCookieIgnoresDeletion | cookie_refresh_test.go | A deletion directive (empty value + 1970 expiry) is ignored rather than wiping a good cookie. |
| 26 | TestMergeSetCookieNoop | cookie_refresh_test.go | With no (or unparseable) Set-Cookie, the cookie string is returned byte-identical so content-comparison callers don't see spurious changes. |
| 27 | TestMergeSetCookieKeepsEquals | cookie_refresh_test.go | A '=' inside a cookie value (base64 padding) is preserved, not mangled by splitting. |

## Cookie parsing

| # | Test | File | What it verifies |
|---|---|---|---|
| 28 | TestNormalizeCookieForms | cookie_parse_test.go | normalizeCookie passes raw strings through and assembles JSON templates into a canonical cookie string regardless of key order, skipping blanks and appending extra fields sorted by name. |
| 29 | TestNormalizeCookieExportArrays | cookie_parse_test.go | Browser-extension cookie arrays and Playwright storageState JSON are normalized into a cookie string that keeps only Google cookies, drops empty values, and lets the more specific gemini.google.com OSID win; empty or non-Google arrays are rejected. |
| 30 | TestAccountAddRejectsBlankTemplate | cookie_parse_test.go | A JSON template with all-empty values is rejected (criterion is a non-empty SAPISID value, not mere presence of the field name). |
| 31 | TestAccountAddAcceptsTemplate | cookie_parse_test.go | A filled JSON template enters the pool stored as the assembled raw cookie string with an extractable SAPISID. |
| 32 | TestCookiePairsWithoutSpaces | cookie_parse_test.go | SAPISID extraction and cookie-name counting work for cookie strings without spaces or with newlines, splitting values only at the first '='. |
| 33 | TestAccountAddAcceptsNoSpaceCookie | cookie_parse_test.go | A space-less cookie string is admitted to the pool and its SAPISID is still extractable. |

## Multi-account (authuser)

| # | Test | File | What it verifies |
|---|---|---|---|
| 34 | TestGeminiBase | authuser_test.go | geminiBase maps account index 0 to the bare host and N>0 to the /u/N path prefix. |
| 35 | TestXSRFCachePerAuthUser | authuser_test.go | XSRF tokens are cached per (cookie, account index) key, and invalidating a cookie clears every index's token together. |
| 36 | TestSetAuthUserHeaders | authuser_test.go | Index 0 leaves Referer/X-Goog-AuthUser untouched; N>0 rewrites both to the /u/N account. |
| 37 | TestUploadStartURL | authuser_test.go | The upload-start URL carries no param for account 0 and ?authuser=N for account N. |
| 38 | TestWithAuthUserQuery | authuser_test.go | Artifact download URLs are unchanged for account 0 and get authuser=N appended (preserving existing query params) for N>0. |

## Cookie rotation & keep-alive

| # | Test | File | What it verifies |
|---|---|---|---|
| 39 | TestRotate1PSIDTSBodyIsJSPBSentinel | rotate_test.go | The 1PSIDTS rotation payload is the exact JSPB sentinel [000,'-0000000000000000000'], not a json.Marshal output (which would collapse 000 to 0). |
| 40 | TestCookieSubsetKeepsOnlyNamed | rotate_test.go | cookieSubset keeps only the named cookies, in order. |
| 41 | TestCookieSubsetSkipsEmptyAndDup | rotate_test.go | cookieSubset skips empty values and keeps the first occurrence of a duplicate name. |
| 42 | TestCookieValue | rotate_test.go | cookieValue returns a named cookie's value (including a trailing '==') and empty string when absent. |
| 43 | TestMergeSetCookieRefreshes1PSIDTS | rotate_test.go | Set-Cookie refreshes __Secure-1PSIDTS, appends __Secure-3PSIDTS, drops the old timestamp, and keeps other cookies. |
| 44 | TestAllow1PSIDTSRotateThrottle | rotate_test.go | 1PSIDTS rotation is allowed once then throttled within the minimum interval, reporting the remaining wait. |
| 45 | TestNote1PSIDTSAttemptSkipsNetworkError | rotate_test.go | A network-error rotation attempt doesn't count toward throttling; an HTTP 401 attempt does. |
| 46 | TestUniqueKeepOrder | rotate_test.go | uniqueKeepOrder dedupes while preserving order and dropping empties. |
| 47 | TestMin1PSIDTSInterval | rotate_test.go | The minimum 1PSIDTS rotation interval is at least 60s to avoid 429s. |
| 48 | TestRotateRetryAfter | rotate_test.go | rotateRetryAfter takes the wait seconds from identity.hfcr, falling back to the default interval when absent or out of range. |
| 49 | TestSIDCCBackoff | rotate_test.go | SIDCC backoff is zero for a fresh account, set for ~the given duration after a 429, and cleared once the deadline passes. |
| 50 | TestRotateErrIsAuth | rotate_test.go | Only RotateCookies 401/403 failures count as auth errors; 429 throttling, keep-alive rate limiting, network errors and nil do not. |

## Upstream Gemini protocol

| # | Test | File | What it verifies |
|---|---|---|---|
| 51 | TestModelHeader | gemini_test.go | Each model name resolves to its correct hex id and x-goog-ext-525001261-jspb header; @think=N is stripped, unknown/removed aliases error, and exactly 5 distinct real hexes exist each with a thinking variant. |
| 52 | TestEmptyFrameDetection | gemini_test.go | A rejected response (end frame only, no content frame) parses to empty text while a normal response extracts the body text. |
| 53 | TestUsageUsesTokenizer | gemini_test.go | buildUsage counts prompt/completion tokens via tiktoken (not chars/4) for both chat and responses shapes, with correct totals and field names. |
| 54 | TestToolChoice | gemini_test.go | parseToolChoice maps tool_choice values to (mode,name) and the prompt is built accordingly (none omits tools, required/specific force a call, auto stays lenient). |
| 55 | TestDeltaTrackerAccumulates | gemini_test.go | The streaming delta tracker emits each cumulative frame's new suffix exactly once, ignores duplicate/shorter/non-prefix frames, and remainingText fills the skipped tail. |
| 56 | TestExtractUpstreamModel | gemini_test.go | The upstream self-reported model name is extracted fully (including suffixes) from a normal frame and returns empty for a rejected response. |
| 57 | TestProHiddenWithoutCookie | gemini_test.go | Login-only models (3.8 Flash, thinking variants) are hidden without a cookie with an actionable error, and exposed/resolvable once a cookie is present; unknown models still report 'unknown model'. |
| 58 | TestRetiredModels | gemini_test.go | Retired models (3.1 Pro) never appear in the list with or without a cookie and resolve to a retirement error naming the replacement. |
| 59 | TestPro31IsNeonAlias | gemini_test.go | gemini-3.1-pro and its thinking variant are listed and resolve to the same upstream mode as gemini-4-neon. |
| 60 | TestReplaceRetiredDefault | gemini_test.go | A retired default model is replaced with the fallback default while other RuntimeConfig fields are untouched. |
| 61 | TestModelNeedsLogin | gemini_test.go | modelNeedsLogin is pinned per model (only plaintext non-thinking 3.6/3.5-lite are anonymous) and agrees with availableModels' no-cookie exclusion set. |
| 62 | TestCookieHealthView | gemini_test.go | cookieAcctView derives panel health: fail_count>0 = dead, manually disabled with no failures = disabled, never-succeeded = unknown, otherwise ok. |
| 63 | TestPickCookieConcurrentDistinct | gemini_test.go | pickCookieAccount serializes SELECT+UPDATE so N concurrent pickers each get a distinct account. |
| 64 | TestAnonFirstEligible | gemini_test.go | anon-first is always off when the switch is off; when on, only plaintext no-attachment non-thinking anonymous-capable requests go anonymous. |
| 65 | TestClassifyError | gemini_test.go | classifyError buckets error strings into actionable categories (upstream_rejected, rate_limited_local, blocked_sorry, upstream_429/http_error, bad_request, network). |
| 66 | TestFailureReplyInLine | gemini_test.go | A truthy inner[31] marks an upstream error-boilerplate reply, and a short inner array doesn't go out of bounds. |
| 67 | TestAnonWireMode | gemini_test.go | Each model uses the correct upstream wire mode for anonymous versus signed-in requests. |
| 68 | TestDeltaTrackerAutoLinkRewriteNoTruncation | gemini_test.go | The streaming delta tracker holds back half-written URLs that Gemini later rewrites into markdown links, so the streamed output matches the final text without truncation, and a genuine rewrite of already-sent text is flagged as diverged. |
| 69 | TestStripCiteMarkers | gemini_test.go | Gemini [cite_start], [cite_end] and [cite: N] markers are stripped from reply text but left intact inside code blocks. |
| 70 | TestDeltaTrackerHoldsPartialCite | gemini_test.go | The streaming delta tracker holds a partially received [cite...] marker until it can be stripped, so no citation fragments leak into the stream. |

## Native Gemini API (/v1beta)

| # | Test | File | What it verifies |
|---|---|---|---|
| 71 | TestGeminiAPIToMessagesFunctionCalling | gemini_api_test.go | A /v1beta request with function declarations, a prior functionCall and a functionResponse translates into a prompt with system instruction, forced tool, prior-call fence and tool result, with allowedFunctionNames filtering other tools out. |
| 72 | TestGeminiAPIToMessagesModes | gemini_api_test.go | functionCallingConfig mode maps NONE/ANY/AUTO/'' to none/required/auto/auto tool choice. |
| 73 | TestGeminiAPIToMessagesMedia | gemini_api_test.go | inlineData image and fileData video parts become image_url/video_url parts, while a PDF inlineData or a files/ fileUri is rejected. |
| 74 | TestGenerateContentResponse | gemini_api_test.go | generateContent returns a model candidate with thought+text+functionCall parts, STOP finish reason, correct modelVersion, and summed usage metadata including thoughtsTokenCount. |
| 75 | TestGenerateContentHidesThoughtsAndReturnsInlineData | gemini_api_test.go | Without includeThoughts the thought summary is omitted and media is returned as inlineData, not a data-URL in text. |
| 76 | TestGenerateContentErrors | gemini_api_test.go | generateContent maps a downgrade to 429 RESOURCE_EXHAUSTED, an unknown model to 400 INVALID_ARGUMENT, and an unsupported action to 404. |
| 77 | TestGeminiModelsAndCountTokens | gemini_api_test.go | The models list, single-model get (advertising streamGenerateContent), and countTokens endpoints all return their expected 200 bodies. |
| 78 | TestStreamGenerateContentSSEWithFunctionCall | gemini_api_test.go | SSE streaming emits the thought first, streams only body text (tool_call fence never leaks), and the final chunk carries the functionCall, STOP and usage metadata. |
| 79 | TestStreamGenerateContentJSONArray | gemini_api_test.go | Without alt=sse the stream is a single JSON array and thoughts are omitted when includeThoughts isn't requested. |
| 80 | TestStreamGenerateContentErrors | gemini_api_test.go | An error before the stream opens returns the HTTP error status + Google body; an error after opening is delivered as the last in-stream chunk with status 200. |
| 81 | TestV1GeminiAction | gemini_api_test.go | /v1/models/{model}:action is handled like /v1beta (google-genai 3.x default), while /v1/models/{id} without a colon 404s. |

## WebChannel transport

| # | Test | File | What it verifies |
|---|---|---|---|
| 82 | TestWCReadFrames | webchannel_test.go | wcReadFrames parses length-prefixed frames without relying on the JS string length, classifies noop/content/end, and extracts the wrapped body text and model name. |
| 83 | TestWCClassify | webchannel_test.go | wcClassify distinguishes done-with-body (flag 1), not-done (flag 0), ack, close/end, and maps __sm__ status codes to the right error code and HTTP status. |
| 84 | TestWCModelHeaderBin | webchannel_test.go | wcModelHeaderBin produces the exact base64 protobuf model header for given hex/mode/think values. |
| 85 | TestWCHTTPHeadersAuth | webchannel_test.go | No Authorization header is added without a cookie; a logged-in request includes the SAPISIDHASH auth header and X-Goog-AuthUser index, plus the required API-key/bin/content-type headers. |
| 86 | TestWCInnerWithoutPrompt | webchannel_test.go | wcInnerWithoutPrompt clears the prompt slot in a copy without mutating the original array. |
| 87 | TestWCSendRedactsURL | webchannel_test.go | On connection failure, wcSend error text keeps the path but never leaks the SAPISIDHASH query string, on both direct and proxy paths. |

## bl version auto-fetch

| # | Test | File | What it verifies |
|---|---|---|---|
| 88 | TestBLValueShape | bl_test.go | blValueRe accepts well-formed boq bl version strings (including the service rename) and rejects malformed/short/injection values. |
| 89 | TestCfb2hExtract | bl_test.go | cfb2hRe precisely extracts the cfb2h bl value from the inline JSON blob of a real page. |

## Hydrogen model mapping

| # | Test | File | What it verifies |
|---|---|---|---|
| 90 | TestHydrogenRouting | hydrogen_test.go | gemini-4-hydrogen(-thinking) routes onto the 3.8 Flash hex/mode, requires login, and produces the correct StreamGenerate and WebChannel model headers per think wire value. |
| 91 | TestHydrogenCookieGateAndModelLists | hydrogen_test.go | Hydrogen models resolve only when signed in (anonymous selection explains the cookie requirement) and appear in /v1/models and /v1beta/models listings only when signed in. |

## HTTP client & fingerprint

| # | Test | File | What it verifies |
|---|---|---|---|
| 92 | TestBrowserHeadersProfileSwitch | client_test.go | applyChromeHeaders sets Chrome UA + Sec-CH-UA for chrome_146, swaps to Firefox UA and wipes Sec-CH-UA headers for firefox_147, and maps the 'zen' profile to Firefox. |
| 93 | TestFirefoxFingerprintToggle | client_test.go | The experimental Firefox-fingerprint toggle overrides impersonate: off keeps Chrome, on forces Firefox across both effectiveImpersonate and the header layer. |
| 94 | TestFetchSite | client_test.go | Sec-Fetch-Site is computed as same-origin, same-site or cross-site per target host (case-insensitive, no lookalike-domain matches), and download links are sent as cross-site. |
| 95 | TestChromeVersionFollowsProfile | client_test.go | The User-Agent and Sec-CH-UA Chrome version follow the configured impersonation profile, falling back to 146 for unknown or empty profiles. |

## Client timeout

| # | Test | File | What it verifies |
|---|---|---|---|
| 96 | TestClientCacheFollowsTimeout | client_timeout_test.go | A panel change to request_timeout_sec is reflected immediately by the cached stdlib client (no stale timeout). |

## Timeout retry

| # | Test | File | What it verifies |
|---|---|---|---|
| 97 | TestIsUpstreamTimeout | timeout_retry_test.go | isUpstreamTimeout recognizes header-stall and mid-body-read timeouts for both HTTP clients plus the wrapped new-protocol timeout, and excludes nil/EOF/no-content/connection-refused. |

## Stream keep-alive

| # | Test | File | What it verifies |
|---|---|---|---|
| 98 | TestStreamKeepalive | keepalive_test.go | Keepalive pings only after a full idle interval, never while the body streams, and stops after Stop (idempotent, nil-safe). |
| 99 | TestStartKeepaliveOffByDefault | keepalive_test.go | stream_keepalive_sec=0 starts no keepalive. |
| 100 | TestStreamGenerateContentKeepalive | keepalive_test.go | /v1beta SSE streaming sends empty keepalive chunks while upstream is slow, reassembles the body identically, and delivers a post-open failure as an in-stream error chunk (not HTTP 502). |
| 101 | TestSSEWriterPing | keepalive_test.go | The chat SSE writer's Ping opens the stream with a single role chunk then emits SSE comment ping lines. |

## Upload probe

| # | Test | File | What it verifies |
|---|---|---|---|
| 102 | TestUploadProbe | upload_probe_test.go | Opt-in live connectivity probe (GW2A_UPLOAD_PROBE) that uploads bytes through a real proxy and checks the returned reference path shape; skipped otherwise. |

## Tool gating

| # | Test | File | What it verifies |
|---|---|---|---|
| 103 | TestToolFenceGate | toolgate_test.go | The tool-fence gate holds back a ```tool_call``` fence while streaming surrounding text, chunking-independently, leaving plain code blocks intact including fenced-argument and malformed-JSON cases. |
| 104 | TestToolFenceGateMatchesParse | toolgate_test.go | The gate's streamed output plus parseToolCalls' final text reassemble into the same body (streaming / non-streaming agreement). |
| 105 | TestToolCallWithFencedArgs | toolgate_test.go | ``` inside tool-call arguments doesn't truncate the call; full arguments parse, no half-JSON leaks, and streamed output matches the final body. |
| 106 | TestToolFenceGateUnclosed | toolgate_test.go | An unclosed fence is held back during streaming and refilled by remainingOf at end-of-stream so no content is lost. |
| 107 | TestToolFenceGateBrokenFenceTail | toolgate_test.go | A tool_call fence with unparseable JSON yields no call, is removed from the final text, and streamed output plus the tail still equals the final text. |
| 108 | TestToolCallFencedArgsNeedsRepair | toolgate_test.go | A tool call whose string argument contains its own ``` fence (e.g. mermaid) is repaired and parsed correctly, and the arguments never leak into the streamed text. |
| 109 | TestToolCallFencedArgsUnparseable | toolgate_test.go | An unparseable fenced tool call with nested fences is dropped from the text and parseToolCallsDiag reports a drop reason. |
| 110 | TestPartialPrefixLen | toolgate_test.go | partialPrefixLen returns the length of a trailing partial fence match, cutting only on ASCII boundaries (never splitting a multibyte char). |
| 111 | TestParseToolCallsArgsShapes | toolgate_test.go | parseToolCalls shapes missing/null/renamed/flattened/double-encoded arguments into a JSON object (never 'null') and discards a name-less fence. |
| 112 | TestParseToolCallsOnlyBadFenceIsEmpty | toolgate_test.go | A reply that is only an unparseable fence returns empty body and no calls (treated as failure, not 200 + content:null). |

## Strict model validation

| # | Test | File | What it verifies |
|---|---|---|---|
| 113 | TestStrictLineCheck | strict_model_test.go | strictLineCheck returns nil when strict_model is off or the model has no Upstream, else reports ModelDowngradedError (reported name + account id) when the response line self-reports a different tier. |
| 114 | TestPickAccountForModelSkipsCooling | strict_model_test.go | pickAccountForModel skips an account cooling down for the downgraded tier (but not other tiers), and a fully-cooling pool reports a downgrade error with a thaw time. |
| 115 | TestCooldownZeroStillExcludesWithinRequest | strict_model_test.go | With cooldown=0 no persistent cooldown is recorded, but a downgraded account is still excluded within the same request via the exclude set. |
| 116 | TestRetryOnAnotherAccountGuards | strict_model_test.go | retryOnAnotherAccount refuses when there's no account to switch to, when content was already emitted, or for a non-downgrade error. |
| 117 | TestReadBodyStopsOnCallbackError | strict_model_test.go | readBody stops immediately on a callback error and does not invoke the callback for later lines. |
| 118 | TestModelDowngraded | strict_model_test.go | modelDowngraded accepts the upstream Argon/Carbon and Flash/Hydrogen renames as same-tier but flags genuine downgrades, breaking the name prefix on a word boundary. |
| 119 | TestEveryChatModelHasUpstream | strict_model_test.go | Every non-media model registers an Upstream so strict_model doesn't silently fail for it. |
| 120 | TestModelDowngradedIgnoresMediaBackend | strict_model_test.go | Media backends (Nano Banana, Lyria) reported as the upstream model are not treated as a downgrade and do not abort strict mode, while Flash-Lite still is. |
| 121 | TestReportedMediaTool | strict_model_test.go | Upstream model names are mapped to the right media tool (Nano Banana to image, Lyria to music), with text models and near-miss names mapping to none. |

## Video input handling

| # | Test | File | What it verifies |
|---|---|---|---|
| 122 | TestInputReferenceSrc | video_input_test.go | inputReferenceSrc extracts the source URL/data-URL from the various input_reference shapes and empty for none. |
| 123 | TestCreateVideoAcceptsInputReference | video_input_test.go | /v1/videos accepts input_reference as a JSON data URL and as a multipart file upload, and a bad reference fails the POST with 400 (not the job). |
| 124 | TestVideoSize | video_input_test.go | videoSize maps size/aspect_ratio aliases to pixel dimensions and rejects unsupported ratios (e.g. 1:1). |
| 125 | TestHistoryTurnScopesToRid | video_input_test.go | historyTurn isolates the response turn matching a given rid and returns not-found for an unknown rid. |
| 126 | TestExtendRequiresCompletedParentWithConvRef | video_input_test.go | /v1/videos/{id}/extend returns 409 when the parent lacks conversation references or wasn't kept upstream, and 404 for an unknown parent. |
| 127 | TestMP4Duration | video_input_test.go | mp4Duration reads the duration from an mvhd box's timescale/duration. |
| 128 | TestTurnReplyTextDetectsRefusal | video_input_test.go | turnReplyText extracts a text-only Gemini refusal from a real history fixture and reports ok=false for a turn with no reply. |

## Video quota cooldown

| # | Test | File | What it verifies |
|---|---|---|---|
| 129 | TestVideoJobMovesPastAnExhaustedAccount | video_cooldown_test.go | A quota-exhausted account is skipped within the same job (moving to the next account) and by the next video, and is marked cooling. |
| 130 | TestVideoPoolExhausted | video_cooldown_test.go | When every account is exhausted the job fails with the pool error + retry time and new creates return 429 with Retry-After, attempting no generation while cooling. |
| 131 | TestVideoCooldownExpiresAndLearnsReset | video_cooldown_test.go | Cooldowns expire on their own, an implausible reset falls back to the default, a plausible refusal-carried reset replaces it, and videoQuotaError matches errVideoQuotaUsed. |
| 132 | TestVideoJobMovesPastASignedOutAccount | video_cooldown_test.go | A signed-out account (matched by error type, not message text) causes an in-job account switch and is not put into the quota cooldown. |

## Video quota

| # | Test | File | What it verifies |
|---|---|---|---|
| 133 | TestClassifyVideoTurns | video_quota_test.go | classifyVideoTurns extracts quota-refused events (with reset time) and completed-video events (response_data download link) from history turns. |
| 134 | TestSummarizeQuota | video_quota_test.go | summarizeQuota computes exhausted/available status, reset time and source (google vs estimated), and videos-in-window count, including recovery after a later successful video. |

## Video account selection

| # | Test | File | What it verifies |
|---|---|---|---|
| 135 | TestPickVideoArtifact | video_pick_test.go | pickVideoArtifact prefers the bare MP4 over the larger protobuf envelope, unwraps the nested MP4 from an envelope, and falls back unchanged for non-video data. |

## Video accept/ack

| # | Test | File | What it verifies |
|---|---|---|---|
| 136 | TestVideoAckIsAccepted | video_ack_test.go | A video-generation acknowledgement (keyed-object frames, conversation id, no text content frame) counts as accepted, while a non-video tool or a response without a conversation id does not. |

## Image upscale

| # | Test | File | What it verifies |
|---|---|---|---|
| 137 | TestFindImageGenBlocks | image_upscale_test.go | findImageGenBlocks returns one block per distinct image (preferring the later frame of a re-sent image, in placeholder order) and ignores blocks lacking a token. |
| 138 | TestBuildUpscaleParams | image_upscale_test.go | buildUpscaleParams builds the exact upscale request payload, placing the token and conversation ids in the capture-matched positions. |
| 139 | TestUpscaleDownloadURL | image_upscale_test.go | upscaleDownloadURL rewrites a gg-dl image link (with or without a size suffix) to the full-resolution download form. |

## MCP media tools

| # | Test | File | What it verifies |
|---|---|---|---|
| 140 | TestMCPListsMediaTools | mcp_media_test.go | tools/list returns exactly the expected media tool names in order. |
| 141 | TestMCPMediaToolNeedsPrompt | mcp_media_test.go | generate_image with a blank prompt returns a tool error. |
| 142 | TestMCPMediaContent | mcp_media_test.go | mcpMediaContent maps image/audio mimes to native content types and others to an embedded base64 resource. |
| 143 | TestMCPVideoTools | mcp_media_test.go | create_video_task rejects an unsupported size, get_video_status errors on an unknown id, returns status-only text by default, and attaches the MP4 resource when include_video is set. |

## Prompt length limit

| # | Test | File | What it verifies |
|---|---|---|---|
| 144 | TestPromptOverLimitErrors | prompt_limit_test.go | An over-budget prompt yields a PromptTooLongError whose message explains tail-truncation, suggesting importing a cookie only when none is present (shortening when one is). |
| 145 | TestPromptUnderLimitUntouched | prompt_limit_test.go | An under-budget prompt is byte-identical to the plain build with no injected truncation note and the latest question intact. |
| 146 | TestPromptLimitDisabled | prompt_limit_test.go | Budget 0 disables the check and sends the full prompt untrimmed. |
| 147 | TestPromptLimitCountsToolDefs | prompt_limit_test.go | The byte budget counts tool definitions, so a large tool schema alone can push the prompt over the limit. |

## Caller traffic logging

| # | Test | File | What it verifies |
|---|---|---|---|
| 148 | TestCaptureClientOffReturnsNil | clientinfo_test.go | With log_client off, captureClient records nothing. |
| 149 | TestCaptureClientHeadersExcludeCredentials | clientinfo_test.go | captureClient records peer IP/port, UA and allowlisted x-stainless headers while never storing Authorization/x-api-key/x-goog-api-key/Cookie or non-allowlisted headers. |
| 150 | TestInsertRequestStoresClientColumns | clientinfo_test.go | insertRequest round-trips the client_* columns and stores NULL when the client fields are empty. |
| 151 | TestResolveClientIP | clientinfo_test.go | resolveClientIP honors trust_proxy mode: TCP peer by default, X-Real-IP / rightmost-XFF only from a private peer, CF-Connecting-IP in cf mode, with garbage falling back to peer and spoofable public-peer headers ignored. |

## Proxy env-var credentials

| # | Test | File | What it verifies |
|---|---|---|---|
| 152 | TestExpandProxyEnv | proxy_env_test.go | expandProxyEnv expands ${VAR} proxy credentials, passes a dollar-less URL through unchanged, and treats an unset variable as a hard error returning the raw template (not an empty expansion). |

## Proxy pool exhaustion

| # | Test | File | What it verifies |
|---|---|---|---|
| 153 | TestProxyCircuitBreakerDoesNotReportRPH | proxy_exhaustion_test.go | A tripped circuit breaker returns a proxy_unavailable error, not a RateLimitError. |
| 154 | TestProxyConcurrencyLimitReportsConcurrent | proxy_exhaustion_test.go | Hitting the per-IP concurrency limit returns a RateLimitError with reason 'concurrent'. |
| 155 | TestProxyCircuitBreakerReturnsHTTP502Not429 | proxy_exhaustion_test.go | A tripped circuit breaker surfaces as HTTP 502 proxy_unavailable on /v1/chat/completions, not 429. |

## Temporary chat

| # | Test | File | What it verifies |
|---|---|---|---|
| 156 | TestTemporaryChatEligible | temporary_chat_test.go | temporaryChatEligible is true only when temporary_chat is on and multi_turn is off (multi-turn always suppresses it). |
| 157 | TestTemporaryChatForSkipsHistoryTools | temporary_chat_test.go | With temporary chat on, plain text and image requests use a temporary chat while video and music (which need history) do not; with it off, nothing does. |

## Web search

| # | Test | File | What it verifies |
|---|---|---|---|
| 158 | TestExtractGrounding | search_test.go | extractGrounding parses non-empty web-search grounding sources from a captured response, each with a URL stripped of the #:~:text= fragment (skipped if the fixture is absent). |

## API key auth

| # | Test | File | What it verifies |
|---|---|---|---|
| 159 | TestRequireAPIKeyAcceptsGoogleSDKForms | apikey_test.go | requireAPIKey accepts the key via Bearer, x-api-key, x-goog-api-key and ?key= query, and rejects wrong/missing keys with 401. |

## Admin UI markup

| # | Test | File | What it verifies |
|---|---|---|---|
| 160 | TestRenderUIMarkup | ui_markup_test.go | renderUIMarkup converts Gemini UI tags (Sequence/Step, Carousel video, TemplateWidget checklist, FollowUp, ElicitationsGroup) into the expected Markdown. |
| 161 | TestRenderUIMarkupStreamingPrefix | ui_markup_test.go | Fed byte-by-byte, each streaming render is a tag-free prefix of the final render, and the full input equals the final output. |
| 162 | TestRenderUIMarkupLeavesOtherTagsAlone | ui_markup_test.go | Tags inside code fences, unknown tags, and mid-line tags are left untouched. |
| 163 | TestRenderUIMarkupMalformedKept | ui_markup_test.go | Malformed/unclosed UI blocks are kept as-is (not swallowing the body in between) and held back in streaming mode until closed. |
| 164 | TestRenderUIMarkupCarouselWithoutVideos | ui_markup_test.go | A carousel whose video can't be matched to data drops the whole block, leaving no blank-line pile. |
| 165 | TestVideosInLine | ui_markup_test.go | videosInLine extracts YouTube video (title/url/channel) entries from the nested response line structure. |
| 166 | TestStripImagePlaceholders | ui_markup_test.go | stripImagePlaceholders removes image-generation placeholder links anywhere, emits no half-link while streaming (each step a prefix), and leaves plain links untouched. |
| 167 | TestRenderUIMarkupSteps | ui_markup_test.go | <Steps>/<Step> UI markup renders identically to <Sequence> markup, leaving no raw <Step tags in the output. |

## Other

| # | Test | File | What it verifies |
|---|---|---|---|
| 168 | TestModelCatalogOrderAndGroups | admin_catalog_test.go | The admin model catalog lists every non-retired model, grouped (Gemini 3.6+, Gemini 4, Thinking, Media & tools, Older & aliases) and ordered 3.6 → 3.8 → 4 Hydrogen → Neon → Carbon. |
| 169 | TestModelCatalogMarksLoginOnlyUnavailableWithoutCookie | admin_catalog_test.go | Without a cookie, login-only models such as 4 Carbon are listed but marked unavailable, while 3.6 Flash stays available. |
| 170 | TestAdminChatBridgesLocalAPI | admin_chat_test.go | The admin chat endpoint proxies a non-streaming request to the local OpenAI-compatible API and returns its response. |
| 171 | TestAdminChatStreams | admin_chat_test.go | The admin chat endpoint relays a streaming request as text/event-stream, including the [DONE] terminator. |
| 172 | TestAdminChatRejectsEmptyMessages | admin_chat_test.go | The admin chat endpoint rejects a request with an empty messages array with HTTP 400. |
| 173 | TestHTTPDumpExportCSV | admin_httpdump_export_test.go | The HTTP Dump CSV export returns 200 with a text/csv content type and an http-dump attachment filename. |
| 174 | TestHTTPDumpExportCSVFormulaSafe | admin_httpdump_export_test.go | CSV export escapes captured values that start with a formula character, so a spreadsheet does not evaluate them. |
| 175 | TestSplitDumpTextAndDecodeBody | admin_httpdump_export_test.go | splitDumpText separates a raw dump into headers and body, and decodeDumpBody form-decodes the body into the readable prompt payload. |
| 176 | TestHTTPDumpExportHTML | admin_httpdump_export_test.go | The HTML export is a self-contained report that includes source and exit IPs and HTML-escapes captured content. |
| 177 | TestHTTPDumpExportRawIncludesIPs | admin_httpdump_export_test.go | The raw text export prefixes each request with its metadata, including source and exit IP. |
| 178 | TestNormalizeCAPEMAndDER | ca_test.go | A custom CA certificate is accepted in both PEM and DER form and normalized to the same certificate. |
| 179 | TestNormalizeCARejectsGarbage | ca_test.go | Input that is not a certificate is rejected as a custom CA. |
| 180 | TestApplyCAPoolAndStatus | ca_test.go | Applying a custom CA installs a versioned cert pool and reports loaded status with subject, SHA-256 and expiry. |
| 181 | TestStdlibClientUsesCustomCA | ca_test.go | After a custom CA is applied, the stdlib HTTP client's transport trusts it via RootCAs. |
| 182 | TestExtractUpstreamModelID | content_signals_test.go | The upstream model ID hash is extracted from the raw Gemini response, and an empty string is returned when no model frame is present. |
| 183 | TestClassifyDowngrade | content_signals_test.go | Upstream self-reported models are classified as ok, rename (known alias) or downgrade, with unknown when there is no report or the model is unknown. |
| 184 | TestLooksRefused | content_signals_test.go | Common refusal phrasings are detected as refusals while normal answers and empty text are not. |
| 185 | TestInsertRequestStoresDerivedSignals | content_signals_test.go | Derived signals (upstream model ID, downgrade class, refused flag) are stored on the request row and read back unchanged. |
| 186 | TestCanonicalMessagesTracksToolIdentity | conversation_test.go | Tool-call histories that differ in call ID, function name or arguments produce different conversation fingerprints. |
| 187 | TestCanonicalMessagesTracksToolResultAssociation | conversation_test.go | Tool results with the same content but a different tool name or tool_call_id produce different conversation fingerprints. |
| 188 | TestCanonicalMessagesDoesNotConfuseMessageBoundaries | conversation_test.go | Message text containing the internal separator characters cannot collide with a different multi-message history. |
| 189 | TestCanonicalMessagesNormalizesOnlyToolArguments | conversation_test.go | Conversation fingerprints ignore JSON formatting and key order in tool arguments only, keep plain-text whitespace significant, and preserve large-integer precision. |
| 190 | TestCanonicalMessagesCoalescesAssistantReplay | conversation_test.go | Assistant text and tool calls sent as one message or as separate items in either order produce the same conversation fingerprint. |
| 191 | TestConversationScopeSeparatesModelToolsAndRequests | conversation_test.go | A change in model mode, thinking level, tool schema, tool_choice or request scope yields a different conversation scope key. |
| 192 | TestConversationTakeSelectsLongestProperPrefixAndCopiesState | conversation_test.go | Conversation lookup picks the longest proper-prefix entry, returns a copy of the state as stored, and consumes only that entry. |
| 193 | TestConversationTakeRejectsExpiredState | conversation_test.go | An expired conversation entry is not reused (the request cold-starts) and is removed from the store. |
| 194 | TestConversationTakeHasOneConcurrentOwner | conversation_test.go | Among concurrent requests for the same stored conversation, exactly one takes ownership of it. |
| 195 | TestCallGeminiConvSendsAllNewToolAndUserMessages | conversation_test.go | A continuation turn reuses the same upstream conversation, account and proxy, sends all new tool results and user messages, and does not resend the system prompt, original question or tool list. |
| 196 | TestCallGeminiConvPlainChatAndConsumedHeads | conversation_test.go | A plain follow-up chat continues the stored conversation once, and replaying the same history again cold-starts because the head was consumed. |
| 197 | TestCallGeminiConvChangedHistoryOrScopeStartsFresh | conversation_test.go | Changing the system prompt, model, tools, tool_choice or request scope makes the next turn start a fresh upstream conversation. |
| 198 | TestCallGeminiConvFailedContinuationIsNotReused | conversation_test.go | A failed continuation invalidates the consumed conversation head, so the retry starts a fresh upstream conversation. |
| 199 | TestCallGeminiConvEmptyContinuationIsNotReused | conversation_test.go | An empty upstream reply on a continuation returns an error and invalidates the head, so the retry starts fresh. |
| 200 | TestGeminiConversationFingerprintNormalizesOptionalWireIDs | conversation_test.go | For Gemini-format requests, tool call/result IDs that are regenerated or missing on replay still match the same conversation, while OpenAI histories keep IDs significant, and fingerprinting does not mutate the input messages. |
| 201 | TestGeminiConversationFingerprintKeepsExplicitResultAssociation | conversation_test.go | For Gemini-format requests, swapping which explicit call ID a tool result belongs to produces a different conversation fingerprint. |
| 202 | TestCallGeminiConvSwitchesAccountWhenXSRFFails | conversation_test.go | When an account's XSRF fetch fails, the request switches to another account and does not retry the failing account within that request. |
| 203 | TestCallGeminiConvAllAccountsUnusable | conversation_test.go | When every account fails to fetch XSRF, the error reports the account as unusable (not a downgrade) and no more than maxCookieTries accounts are tried. |
| 204 | TestCallGeminiConvAppendsUnrequestedMedia | conversation_test.go | Media artifacts Gemini returns unasked in a text conversation are appended to the reply as data-URL images. |
| 205 | TestParseConvIDsCandidateInWrappedPayload | conversation_test.go | Conversation, response and response-candidate IDs are parsed from a wrapped Gemini payload. |
| 206 | TestAccountSync | cookie_sync_test.go | Cookie sync adds, updates or leaves accounts unchanged by matching on session or label (case-insensitive), keeps /u/N accounts separate, re-enables auto-disabled accounts but not manually disabled ones, and rejects cookies without SAPISID or with an out-of-range index. |
| 207 | TestHandleAdminCookieSync | cookie_sync_test.go | The admin cookie-sync endpoint accepts cookie arrays or strings, filters out non-Google cookies, reports added or updated, and returns 400 when the cookie is missing. |
| 208 | TestDumpHTTPRequestRedactsAndKeepsAllHeadersAndBody | debug_http_test.go | HTTP request dumps include the request line, all headers and the body, redact cookie, authorization and API-key values, and leave the request body intact for sending. |
| 209 | TestDumpHTTPRequestSecretsFlagRevealsValues | debug_http_test.go | With the secrets flag on, HTTP request dumps show cookie and authorization values unredacted. |
| 210 | TestDumpHTTPRequestBodyTruncation | debug_http_test.go | HTTP request dumps truncate the body to the configured limit with a size banner, and the full body is still sent. |
| 211 | TestDumpHTTPRequestHeadersOnlyWhenBodyLimitZero | debug_http_test.go | With a body limit of zero, HTTP request dumps show headers only and the body is not consumed. |
| 212 | TestDebugTransportForwardsAndDumps | debug_http_test.go | The debug transport forwards the request unchanged (headers and body) to the server and writes a redacted dump. |
| 213 | TestDebugTransportLiveToggle | debug_http_test.go | The debug transport respects the runtime debug toggle, starting to dump as soon as it is enabled without a rebuild. |
| 214 | TestCaptureStoresRawTextInRing | debug_http_test.go | A captured request is stored in the ring buffer with correct metadata and redacted text, and listings omit the text unless the full view is requested. |
| 215 | TestRingCapacityKeepsNewest | debug_http_test.go | The HTTP capture ring buffer is capped at its capacity, keeping the newest entries and evicting the oldest. |
| 216 | TestCaptureDoesNotRequireConsoleOutput | debug_http_test.go | Requests are still captured to the ring buffer when console dump output is turned off. |
| 217 | TestAdminHTTPDumpAPI | debug_http_test.go | The admin HTTP-dump API lists captures without text, returns full detail by ID, serves plain text for copy-all, clears on DELETE, and handles unknown IDs. |
| 218 | TestDebugTLSClientDumpsAndForwards | debug_http_test.go | The debug TLS client forwards the same request and body and writes a redacted dump that omits the Header-Order pseudo-header. |
| 219 | TestDebugDisabledStillForwards | debug_http_test.go | With debugging disabled, the debug TLS client still forwards requests and writes no dump. |
| 220 | TestGetTLSClientCacheKeepsDumpWrapper | debug_http_test.go | A cached TLS client is still wrapped in the debug dump client, so cache hits don't skip dumping. |
| 221 | TestSetupDebugHTTPWritesFile | debug_http_test.go | With a dump file path configured, HTTP request dumps are written to that file. |
| 222 | TestFetchEgressIP | egress_test.go | fetchEgressIP returns the public egress IP reported by the probe endpoint, trimmed of whitespace. |
| 223 | TestProbeEgressCaches | egress_test.go | probeEgress caches the detected egress IP so cachedEgress and egressDisplay return it. |
| 224 | TestEgressDisplayProxyFallback | egress_test.go | egressDisplay shows the proxy host until an egress IP has been probed, then shows the cached IP. |
| 225 | TestNativeDocumentPair | file_input_test.go | Inline text documents are collected as native file attachments with original name, MIME type and exact bytes, and their contents are not pasted into the text prompt. |
| 226 | TestResponsesPreservesNativeDocumentsAndMedia | file_input_test.go | Responses API input_file and input_image parts are kept as native attachments and the text prompt is unchanged. |
| 227 | TestNativeDocumentValidation | file_input_test.go | Invalid file inputs (missing data, bad base64, remote URLs, file IDs, path or control characters in names, empty files, bad or conflicting MIME, unencoded data URLs) are rejected rather than silently accepted. |
| 228 | TestNativeBinaryAndTextFormatsPreserveBytes | file_input_test.go | Binary documents, audio, images and video keep their exact bytes and get the right MIME and kind from the filename whether sent as raw base64, a typed data URL or an octet-stream data URL; unknown types pass through unchanged. |
| 229 | TestMixedAttachmentLimits | file_input_test.go | The combined attachment count limit applies across mixed file types and across messages, and the total inline byte limit is enforced. |
| 230 | TestChatInputAudio | file_input_test.go | Chat input_audio parts are accepted and forwarded as audio with exact bytes, while missing, unknown-format or bad-base64 audio is rejected. |
| 231 | TestGeminiGenerateContentBinaryFile | file_input_test.go | Gemini generateContent inlineData files (PDF, audio) reach upstream with the correct name, MIME, kind and bytes, and the text prompt is unchanged. |
| 232 | TestReadAPIBodyLimit | file_input_test.go | API request bodies over the size limit return HTTP 413, while normal bodies are read intact. |
| 233 | TestGeminiHandlerContinuesToolHistoryWithoutCallIDs | gemini_conversation_test.go | The Gemini-native handler keeps a multi-turn tool conversation on one upstream thread when the client replays function calls without IDs and switches between generateContent and streamGenerateContent, sending only new content each turn. |
| 234 | TestHTTPDumpPersistenceRoundTrip | httpdump_persist_test.go | Captured requests persisted to http_dumps are reloaded into the panel ring on startup, with IDs continuing after the persisted ones. |
| 235 | TestReadBodyWithIdle_Fires | idle_timeout_test.go | The idle watchdog cuts a stream that goes silent after the first frame within roughly the idle window, returning the partial data received. |
| 236 | TestReadBodyWithIdle_NoFalseTrip | idle_timeout_test.go | A stream that keeps sending frames within the idle window is never cut by the idle watchdog. |
| 237 | TestReadBodyWithIdle_Disabled | idle_timeout_test.go | An idle timeout of zero disables the watchdog and the full body is read. |
| 238 | TestIdleTimeoutRetrySemantics | idle_timeout_test.go | An idle timeout is not treated as an upstream timeout (so retry_on_timeout=off doesn't block it) and is always retried. |
| 239 | TestTLSKeyLogKeepsClientHello | keylog_test.go | Enabling the TLS key log does not change the ClientHello, and the proxied path still offers h2. |
| 240 | TestTLSKeyLogWiring | keylog_test.go | The TLS key log file is written with 0600 permissions, and both the proxied stdlib client and the direct TLS client are built with the key log attached. |
| 241 | TestLogRingBuffer_AddAndCapacity | logger_test.go | The log ring buffer keeps only its capacity of newest entries with increasing IDs. |
| 242 | TestLogRingBuffer_MetaParsing | logger_test.go | Log lines are parsed into source tag, level (WARN/ERROR inferred from keywords, ignoring numbers that only look like status codes) and message, defaulting to general/INFO. |
| 243 | TestLogRingBuffer_Filtering | logger_test.go | Log queries filter by source, level, case-insensitive text and since-ID. |
| 244 | TestHandleAdminLogs_JSONAndText | logger_test.go | The admin logs endpoint returns recent entries as JSON or as plain text. |
| 245 | TestLogRingBuffer_TailClampsToCapacity | logger_test.go | A log tail larger than the buffer returns every entry, and the default tail is 100. |
| 246 | TestMediaReplyImage | media_reply_test.go | Image replies return refusal text as-is when no image was started, error when an image was started but not fetched (even with intro text), and append a data URL when the image is retrieved. |
| 247 | TestMediaReplyMusicNoArtifactStillErrors | media_reply_test.go | Music and video requests return an error when no artifact was retrieved, even if there is text. |
| 248 | TestImageGenStarted | media_reply_test.go | Image generation is detected as started from the placeholder link in the response, and refusal text is not. |
| 249 | TestApplyNoHangSlots | nohang_test.go | The no-hang slot 49 is set only for the right combinations of mode, sign-in, paid tier and thinking level. |
| 250 | TestExhaustedQuotaReset | quota_reset_test.go | An exhausted quota bucket (zero, null or at least 99% used) is detected from the quota payload and its reset time returned, taking the later reset when both buckets are exhausted. |
| 251 | TestMarkDowngradedUsesQuotaReset | quota_reset_test.go | When quota is exhausted, a downgrade cooldown lasts until the quota reset plus a margin; otherwise the configured cooldown applies. |
| 252 | TestResponsesInputStandaloneFunctionCalls | responses_input_test.go | Responses API standalone function_call, function_call_output and assistant message items become one assistant turn with Chat-style tool calls plus correctly named tool results, and the cold-start prompt keeps them all. |
| 253 | TestResponsesInputAssistantReplayGrouping | responses_input_test.go | Assistant replays sent as standalone items or nested inside one message normalize to the same message with text blocks merged. |
| 254 | TestResponsesInputToolNamesAndExtraMessages | responses_input_test.go | Responses input keeps every real message in order, resolves tool names from calls that come later, flattens structured tool output, and skips reasoning and unknown items without adding phantom user turns. |
| 255 | TestResponsesInputStringAndExplicitToolName | responses_input_test.go | A plain string Responses input with instructions becomes system plus user messages, and an explicit tool name on a function_call_output is kept. |
| 256 | TestResponsesHandlerToolReplayContinuesConversation | responses_input_test.go | The /v1/responses handler continues the same upstream conversation when tool results are replayed, sending only new results and messages without resending the system prompt, question or tool list. |
| 257 | TestResponsesRequestNamespaceIsolation | responses_input_test.go | The Responses conversation namespace is a stable digest that never contains the raw credential and differs by credential, session and user. |
| 258 | TestRequestTimeoutBounds | runtime_test.go | request_timeout_sec is accepted only between 5 and 1200 seconds. |
| 259 | TestClientIP | source_ip_test.go | clientIP resolves the caller address per trust_proxy mode: TCP peer by default, rightmost X-Forwarded-For or X-Real-IP only from a private peer, CF-Connecting-IP under cf, and falls back to the peer on invalid headers. |
| 260 | TestDebugTransportCapturesSourceIPFromContext | source_ip_test.go | The debug transport records the caller source IP from the request context on the dump entry without leaking it into upstream headers or the dump text. |
| 261 | TestAdminChatForwardsSourceIP | source_ip_test.go | Admin chat forwards the panel caller's IP to the local API as X-Forwarded-For. |
| 262 | TestStrictBindingKeepsBoundProxy | strict_proxy_binding_test.go | With strict proxy binding, a full or cooling bound proxy returns a bound rate-limit error instead of switching proxies, while a disabled bound proxy falls back to another. |
| 263 | TestNonStrictBindingFallsBackToOtherProxy | strict_proxy_binding_test.go | Without strict binding, a full bound proxy falls back to another proxy. |
| 264 | TestStrictBoundElsewhere | strict_proxy_binding_test.go | With strict binding, an account bound to one enabled proxy can't borrow another; unbound accounts, disabled bound proxies and strict mode off are not blocked. |
| 265 | TestStrictBindingSwitchesAccountNotProxy | strict_proxy_binding_test.go | With strict binding, the request switches to an account bound to an available proxy rather than moving the account to another proxy, and returns a bound 429 when no such account remains. |
| 266 | TestPatchAccountProxyID | strict_proxy_binding_test.go | The admin account PATCH sets, keeps or clears (0) the proxy binding, and rejects unknown proxy IDs with 400 without changing the binding. |
| 267 | TestParseTierPayload | tier_test.go | The account tier is parsed from the quota payload, and an empty payload is an error. |
| 268 | TestAccountTierCachesAndRetries | tier_test.go | Account tier lookups are cached per account, paid status is only true for a paid tier, failed lookups count as unknown (not paid), and no lookup is made without a cookie or XSRF token. |
| 269 | TestParseToolCallsRepairsCommonJSONSlips | tool_repair_test.go | Common model JSON slips in tool calls (cite markers around or after the JSON, raw newlines or tabs in strings, invalid escapes, incomplete \u) are repaired, and valid escapes are left alone. |
| 270 | TestParseToolCallsKeepsCiteInsideString | tool_repair_test.go | A [cite: N] string inside tool-call arguments is preserved rather than stripped. |
| 271 | TestParseToolCallsRepairStillRejectsBroken | tool_repair_test.go | Truncated JSON, a missing tool name and genuine syntax errors in tool calls are still rejected after repair. |
| 272 | TestRepairToolJSONLeavesValidJSONUnchanged | tool_repair_test.go | Already-valid JSON passes through the tool JSON repair byte for byte. |
| 273 | TestParseToolCallsDiagReportsDropReason | tool_repair_test.go | Tool-call parse diagnostics report body size and error offset for syntax errors, a missing tool name or a non-object body, without echoing body content. |
| 274 | TestRequireAPIKeySetsTrace | trace_test.go | Every /v1 call passing through the API-key middleware gets a 16-hex trace id in its request context. |
| 275 | TestCaptureClientCarriesTraceWhenLogClientOff | trace_test.go | With log_client off, captureClient still returns the trace id but no caller data. |
| 276 | TestInsertRequestStoresTraceID | trace_test.go | insertRequest round-trips the trace_id column. |
| 277 | TestHTTPDumpPersistsWithTrace | trace_test.go | A captured upstream request is persisted to http_dumps with its trace id, redacted headers, raw and decoded body, and no cookie value. |
| 278 | TestHTTPDumpOmitsBodyWhenLogContentOff | trace_test.go | With log_content off, http_dumps keeps the headers but stores no body, decoded body or raw text. |
| 279 | TestHTTPDumpSourceIPFollowsLogClient | trace_test.go | http_dumps stores the caller source IP only when log_client is on. |
| 280 | TestRedactFormTokens | trace_test.go | redactFormTokens masks the at= XSRF form token anywhere in a dump body or raw text, without touching other fields such as format=. |
| 281 | TestHTTPDumpLogMasksCredentialsEvenWithSecretsFlag | trace_test.go | With --debug-http-secrets on, the research history (http_dump_log) still stores cookie values masked. |
| 282 | TestRedactDumpHeaders | trace_test.go | redactDumpHeaders masks Cookie and Authorization values in a raw dump and leaves other headers and the body unchanged. |
| 283 | TestResumableUploadPreservesMIMEAndBytes | upload_mime_test.go | Resumable upload sends the original filename, MIME type and byte length at start and the exact bytes at finalize, returning the upload reference. |
| 284 | TestUploadWithoutLegacyXSRF | upload_tokens_test.go | Upload tokens (Push-ID and optional pctx) are fetched from the right /u/N page even when the page has no legacy XSRF token, without making legacy XSRF validation succeed. |
| 285 | TestUploadRefreshesIncompleteLegacyCache | upload_tokens_test.go | A cached app-token entry missing upload parameters is refreshed once for uploads and reused afterwards, without disturbing the cached legacy XSRF token. |
| 286 | TestUploadParameterErrors | upload_tokens_test.go | Fetching upload tokens fails with an error (fetch errors preserved) when the page lacks a Push-ID or returns 401, 302, 429 or a transport error. |
| 287 | TestGetXSRFRefreshAhead | xsrf_refresh_test.go | A cached XSRF token older than 15 minutes is refreshed in the background exactly once while callers keep getting the old token, is replaced on success, and stays usable with refresh re-armed on failure. |
