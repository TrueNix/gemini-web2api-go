package app

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ModelDowngradedError means that, with strict_model on, the upstream silently downgraded the request.
// It isn't an upstream failure: retrying on the same account only downgrades again, so the retry loop stops as soon as it sees this.
type ModelDowngradedError struct {
	Requested string // display name of the requested model (ModelConfig.Upstream)
	Reported  string // what the server reported it actually used
	AccountID int64  // the downgraded account, 0 = anonymous
	// RetryAfter is how long until the earliest account thaws when the whole pool is cooling down, 0 = unknown.
	RetryAfter time.Duration
}

func (e *ModelDowngradedError) Error() string {
	if e.Reported == "" {
		return fmt.Sprintf("every cookie account was recently downgraded on %s "+
			"(quota exhausted; strict_model is on), retry after %s", e.Requested, e.RetryAfter.Round(time.Second))
	}
	return fmt.Sprintf("requested %s but upstream answered with %s "+
		"(account quota for this model is likely exhausted; strict_model is on)", e.Requested, e.Reported)
}

// A downgraded account cools down per (account, model): quota is per tier, so once Argon is used up Flash
// still works, and we can't disable the whole account. Kept in memory only — after a restart each account
// gets re-recorded after at most one more downgrade.
type downgradeKey struct {
	accountID int64
	model     string // ModelConfig.Upstream
}

var (
	downgradeMu    sync.Mutex
	downgradeUntil = map[downgradeKey]time.Time{}
)

// quotaResetFn 查账号额度用完后的重置时间，便于测试替换。
var quotaResetFn = accountQuotaReset

// 冷却到重置时间之后再多等一会，免得刚好卡在重置那一秒又被降级。
const quotaResetMargin = time.Minute

// markDowngraded 先按 strict_model_cooldown_min 冷却，再异步查一次用量（jSf9Qc）：
// 有额度桶用完时改成冷却到它的重置时间（5 小时桶可能早于固定值，每周桶可能晚得多）；
// 没用完或查不到就维持固定值。降级时额度还有剩余的不放宽——号没有这个档位时（免费号
// 请求付费模型）额度一直有剩余、但每次都会降级。异步是为了不拖慢换号重试。
func markDowngraded(accountID int64, mc ModelConfig) {
	mins := rtCfg().StrictModelCooldownMin
	if accountID == 0 || mins <= 0 {
		return
	}
	key := downgradeKey{accountID, mc.Upstream}
	fixed := time.Now().Add(time.Duration(mins) * time.Minute)
	downgradeMu.Lock()
	downgradeUntil[key] = fixed
	downgradeMu.Unlock()

	go func() {
		reset, ok := quotaResetFn(accountID)
		if !ok {
			return
		}
		until := reset.Add(quotaResetMargin)
		downgradeMu.Lock()
		// 查的这段时间里又被标过一次（或被清掉）就不覆盖，以新的为准。
		if cur, exists := downgradeUntil[key]; exists && cur.Equal(fixed) {
			downgradeUntil[key] = until
		}
		downgradeMu.Unlock()
		logf("[strict_model] 账号 #%d 额度已用完，%s 冷却到 %s", accountID, mc.Upstream, until.Format(time.RFC3339))
	}()
}

// coolingAccounts returns the accounts currently cooling down for mc, plus how long until the earliest one thaws. It also clears expired entries.
func coolingAccounts(mc ModelConfig) (map[int64]bool, time.Duration) {
	out := map[int64]bool{}
	var soonest time.Duration
	now := time.Now()
	downgradeMu.Lock()
	defer downgradeMu.Unlock()
	for k, until := range downgradeUntil {
		left := until.Sub(now)
		if left <= 0 {
			delete(downgradeUntil, k)
			continue
		}
		if k.model != mc.Upstream {
			continue
		}
		out[k.accountID] = true
		if soonest == 0 || left < soonest {
			soonest = left
		}
	}
	return out, soonest
}

// pickAccountForModel picks an account, skipping exclude (those already downgraded in this request) and
// accounts currently cooling down for mc. The returned skip is the union of both; keep using it when re-picking.
//
// When the pool has accounts but all are skipped, it reports *ModelDowngradedError rather than returning nil
// and letting the request fall back to anonymous: anonymous is equally a downgrade for a logged-in model, which
// is exactly what turning on strict_model is meant to avoid.
func pickAccountForModel(mc ModelConfig, exclude map[int64]bool) (*CookieAccount, map[int64]bool, error) {
	skip := map[int64]bool{}
	for id := range exclude {
		skip[id] = true
	}
	var soonest time.Duration
	if rtCfg().StrictModel && mc.Upstream != "" {
		var cooling map[int64]bool
		cooling, soonest = coolingAccounts(mc)
		for id := range cooling {
			skip[id] = true
		}
	}
	if a, ok := pickCookieAccountExcept(skip); ok {
		return a, skip, nil
	}
	if len(skip) > 0 && hasCookie() {
		return nil, skip, &ModelDowngradedError{Requested: mc.Upstream, RetryAfter: soonest}
	}
	return nil, skip, nil
}

// retryOnAnotherAccount decides whether a downgrade should be retried on another account, and if so first records
// this account into the cooldown and exclude sets.
// An anonymous downgrade has no account to switch to; one that has already emitted content can't be retried (the client would receive it twice).
func retryOnAnotherAccount(res *StreamResult, err error, mc ModelConfig, exclude map[int64]bool) bool {
	var mde *ModelDowngradedError
	if !errors.As(err, &mde) || mde.AccountID == 0 {
		return false
	}
	markDowngraded(mde.AccountID, mc)
	exclude[mde.AccountID] = true
	logf("[strict_model] account #%d on %s was downgraded to %s", mde.AccountID, mc.Upstream, mde.Reported)
	return res == nil || (res.Emitted == "" && res.EmittedReasoning == "")
}

// writeModelDowngraded returns 429 insufficient_quota: the same shape as OpenAI's quota-exhausted error,
// which agent clients already treat as "switch account / wait a bit" rather than success.
func writeModelDowngraded(w http.ResponseWriter, e *ModelDowngradedError) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(e.RetryAfter.Seconds()))))
	}
	writeJSON(w, 429, map[string]interface{}{"error": map[string]string{
		"message": e.Error(),
		"type":    "insufficient_quota",
		"code":    "model_downgraded",
	}})
}

// strictLineCheck returns a function that checks each line for a downgrade; it returns nil when the switch is off
// or the model has no Upstream registered.
// Each line passes through it before the body is forwarded: the display name appears on the same line as the first
// chunk of body text or earlier (verified line by line in testing on 2026-10-24), so checking before sending lets us
// cut off before the first character goes out.
func strictLineCheck(mc ModelConfig, accountID func() int64) func(line string) error {
	if !rtCfg().StrictModel || mc.Upstream == "" {
		return nil
	}
	return func(line string) error {
		if name := extractUpstreamModel(line); name != "" && modelDowngraded(mc, name) {
			return &ModelDowngradedError{Requested: mc.Upstream, Reported: name, AccountID: accountID()}
		}
		return nil
	}
}

// modelNameFoldRe folds everything other than alphanumerics and dots into a space: hyphens and full-width
// suffixes ("扩展") are wiped out alike, so that "3.5 Flash-Lite" and "3.5 flash lite" compare equal.
var modelNameFoldRe = regexp.MustCompile(`[^a-z0-9.]+`)

func foldModelName(s string) string {
	return strings.TrimSpace(modelNameFoldRe.ReplaceAllString(strings.ToLower(s), " "))
}

// modelDowngraded decides whether the display name the server reports is the model that was requested.
//
// Compared as a "whole-word prefix": the thinking tier appends a suffix to the name ("3.1 Pro High", "3.6 Flash 扩展"),
// and the suffix has been renamed (扩展 -> High), so only the prefix is recognized; but it must break on a word
// boundary, otherwise "3.5 Flash" would treat "3.5 Flash-Lite" as itself.
//
// If it can't be seen, don't judge: no self-report (reported empty) or a model with no Upstream registered always
// counts as not downgraded — a false positive makes users who turned the switch on lose requests for nothing, which
// is worse than a miss.
// A confirmed in-place rename can be allowed through by UpstreamAliases (old Flash -> Hydrogen); an explicit Hydrogen
// entry has no old-name alias, so returning 3.8 Flash still reports a downgrade.
func modelDowngraded(mc ModelConfig, reported string) bool {
	want := foldModelName(mc.Upstream)
	got := foldModelName(reported)
	if want == "" || got == "" {
		return false
	}
	// 上游切到了生图 / 音乐后端：不是额度降级，换号只会重复生成（#105）
	if reportedMediaTool(reported) != 0 {
		return false
	}
	if got == want || strings.HasPrefix(got, want+" ") {
		return false
	}
	for _, alias := range mc.UpstreamAliases {
		if name := foldModelName(alias); name != "" && (got == name || strings.HasPrefix(got, name+" ")) {
			return false
		}
	}
	return true
}

// classifyDowngrade is the three-way version recorded per request, independent of the strict_model
// switch: "" when it can't be judged (no self-report, unknown model, or no Upstream registered),
// "ok" when the served model matches what was requested, "rename" when it matches a confirmed
// upstream rename (UpstreamAliases), and "downgrade" when the server silently served something else
// (classically 3.5 Flash-Lite when quota is spent). Uses the same folding as modelDowngraded.
func classifyDowngrade(modelName, reported string) string {
	if reported == "" {
		return ""
	}
	_, mc, err := resolveModel(modelName)
	if err != nil || mc.Upstream == "" {
		return ""
	}
	want := foldModelName(mc.Upstream)
	got := foldModelName(reported)
	if want == "" || got == "" {
		return ""
	}
	if got == want || strings.HasPrefix(got, want+" ") {
		return "ok"
	}
	for _, alias := range mc.UpstreamAliases {
		if name := foldModelName(alias); name != "" && (got == name || strings.HasPrefix(got, name+" ")) {
			return "rename"
		}
	}
	return "downgrade"
}
