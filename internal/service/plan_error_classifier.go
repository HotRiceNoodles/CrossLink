package service

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
)

// Plan-pool error classification (design §8.2).
//
// The rule table of ErrorClassifier knows persistent-vs-transient and
// account-vs-model, which is all a single-key provider needs. A pool account
// needs one more answer: WHICH cooldown does this failure imply — a short
// burst on one model, an exhausted usage window on the whole account, a dead
// credential, or a model the plan does not include — because that decides
// whether the request should switch accounts and for how long the account is
// left alone. That answer depends on the route (its preset, its custom
// patterns, the account's quota config), so it is computed here, after the
// rule table, for account routes only.

// planFailure is the plan-pool verdict on one failed attempt. Class "" means
// "not a plan failure": the legacy per-provider recording applies.
type planFailure struct {
	Class    provider.QuotaClass
	Cooldown time.Duration
}

// burstCooldown bounds the cooldown of a rate-limit burst.
const (
	minBurstCooldown     = 10 * time.Second
	maxBurstCooldown     = 120 * time.Second
	defaultBurstCooldown = 30 * time.Second
	minWindowCooldown    = 30 * time.Second
	maxPlanCooldown      = 32 * 24 * time.Hour
)

// Window boundaries read off an upstream's Retry-After when nothing more
// specific is available: a plan vendor asking to wait minutes is throttling
// a burst, one asking for hours has exhausted the 5h window, days the week.
const (
	burstRetryAfterMax    = 120 * time.Second
	window5hRetryAfterMax = 6 * time.Hour
	weekRetryAfterMax     = 8 * 24 * time.Hour
)

var (
	// Window words, matched case-insensitively against the upstream message.
	weeklyWords   = regexp.MustCompile(`(?i)weekly|7[ -]?day|7 ?天|7d\b|每周|本周|一周|周限额|周配额`)
	monthlyWords  = regexp.MustCompile(`(?i)monthly|per[ -]?month|/month|每月|本月|月度|月配额|总额度`)
	window5hWords = regexp.MustCompile(`(?i)5[ -]?hour|5h\b|5 ?小时|五小时`)
	// Quota phrases that name an exhaustion without naming the window.
	quotaWords = regexp.MustCompile(`(?i)usage limit|usage cap|使用上限|额度用尽|insufficient[_ ]quota|quota (is )?exceeded|rate limit reached|allocation quota`)
	// Credential phrases: the account itself is refused.
	credentialWords = regexp.MustCompile(`(?i)invalid[ _-]?api[ _-]?key|invalidapikey|invalid authentication|authentication_error|` +
		`invalid access token|token expired|unable to verify membership|account not found|deactivated|` +
		`invalid subscription|free[ _-]?tier|unauthorized|overdue|欠费|余额不足|not (a )?token plan token`)
	// Model-entitlement phrases: the account is fine, the model is not in its plan.
	modelWords = regexp.MustCompile(`(?i)access denied|access_denied|no \S+( \S+)* access|speed model access|not support (the )?model|unsupported model|model not (be )?found|permission_error|模型未授权|不支持该模型`)
	// Account phrases of a 403 (outside the plan pool too): the account itself
	// is refused wherever it is used — a region the service does not serve, an
	// account or organization that was closed, suspended or disabled, one that
	// owes money. Every other 403 reads as being about the one model asked for.
	accountForbiddenWords = regexp.MustCompile(`(?i)country|region,? or territory|(account|organization|organisation|org)\b.{0,40}\b(deactivated|disabled|suspended|banned|closed|locked|blocked|not found|inactive|not active)|billing|封禁|停用|欠费`)
)

// planFailureOf classifies a failed attempt on an account route. base is the
// rule table's verdict (FallbackEngine.classify).
func planFailureOf(route *router.RouteResult, err error, base ClassifiedError) planFailure {
	if route == nil || !route.IsPlanPool || route.AccountID == 0 {
		return planFailure{}
	}
	var pe *provider.ProviderError
	if !errors.As(err, &pe) {
		return planFailure{} // network / timeout / cancellation: not the plan's verdict
	}
	msg := pe.Message + " " + pe.Code + " " + pe.Type

	// 1. An admin-authored classification rule keeps its say. It only knows
	// account-vs-model, so an account-scoped match is treated as an exhausted
	// window (the common case for a rule that parks an account), refined by
	// whatever window the error names.
	if base.RuleID != 0 {
		if base.Scope == "model" {
			return planFailure{Class: provider.QuotaClassModelScoped}
		}
		class := refineWindow(provider.QuotaClass5h, pe, msg, route.AccountUsage, route.AccountQuota)
		return planFailure{Class: class, Cooldown: planCooldown(class, pe, route.AccountQuota)}
	}
	// A page from a proxy or a WAF (provider.ProxyPage) says nothing about the
	// account — not which window ran out, not that the credential was refused.
	// Read as one, it opened every sibling's model circuit in turn (a 403
	// page is "model scoped", one that happens to say "unauthorized" parks the
	// account), from a single client's request. It is counted against no plan.
	if base.ProxyPage {
		return planFailure{}
	}

	// 2. The provider's custom patterns, then 3. its preset's built-in rules.
	if route.PlanConfig != nil {
		patterns := route.PlanConfig.CustomQuotaPatterns
		if preset := provider.PlanPresetByID(route.PlanConfig.PlanPreset); preset != nil {
			patterns = append(append([]provider.QuotaPattern{}, patterns...), preset.Rules...)
		}
		for _, p := range patterns {
			if !p.Matches(pe) {
				continue
			}
			class := p.Class
			if class == provider.QuotaClass5h {
				// A vendor code that does not say which window ran out.
				class = refineWindow(class, pe, msg, route.AccountUsage, route.AccountQuota)
			}
			return planFailure{Class: class, Cooldown: planCooldown(class, pe, route.AccountQuota)}
		}
	}

	// 4. Generic features: reset headers, Retry-After, message words, status.
	class, ok := genericPlanClass(pe, msg)
	if !ok {
		return planFailure{}
	}
	if class == provider.QuotaClass5h {
		class = refineWindow(class, pe, msg, route.AccountUsage, route.AccountQuota)
	}
	return planFailure{Class: class, Cooldown: planCooldown(class, pe, route.AccountQuota)}
}

// genericPlanClass is the classification every plan provider gets, whatever
// its vendor. The order matters: an explicit refusal of the credential
// outranks a quota phrase in the same message, a named window outranks the
// Retry-After heuristic.
func genericPlanClass(pe *provider.ProviderError, msg string) (provider.QuotaClass, bool) {
	switch pe.StatusCode {
	case 401:
		return provider.QuotaClassAuthInvalid, true
	case 403:
		if credentialWords.MatchString(msg) {
			return provider.QuotaClassAuthInvalid, true
		}
		if modelWords.MatchString(msg) {
			return provider.QuotaClassModelScoped, true
		}
	}
	if class, ok := namedWindow(pe, msg); ok {
		return class, true
	}
	switch pe.StatusCode {
	case 403, 404:
		// A 403 that names neither the credential nor a window, or an unknown
		// model: the least disruptive reading. Parking the whole account on an
		// ambiguous 403 would take a healthy account out over one model.
		return provider.QuotaClassModelScoped, true
	case 429:
		d := pe.RawRetryAfter
		switch {
		case d > weekRetryAfterMax:
			return provider.QuotaClassMonthly, true
		case d > window5hRetryAfterMax:
			return provider.QuotaClassWeekly, true
		case d > burstRetryAfterMax:
			return provider.QuotaClass5h, true
		}
		return provider.QuotaClassRPMBurst, true
	}
	return "", false
}

// namedWindow reads the exhausted window off what the upstream said: the
// unified reset headers first, then window words in the message, then a quota
// phrase without a window (taken as the 5h window, the common one).
func namedWindow(pe *provider.ProviderError, msg string) (provider.QuotaClass, bool) {
	switch pe.RateLimitWindow {
	case "5h":
		return provider.QuotaClass5h, true
	case "7d":
		return provider.QuotaClassWeekly, true
	case "30d":
		return provider.QuotaClassMonthly, true
	}
	if class, ok := windowFromMessage(msg); ok {
		return class, true
	}
	if quotaWords.MatchString(msg) {
		return provider.QuotaClass5h, true
	}
	return "", false
}

func windowFromMessage(msg string) (provider.QuotaClass, bool) {
	classes := []provider.QuotaClass{provider.QuotaClassMonthly, provider.QuotaClassWeekly, provider.QuotaClass5h}
	words := []*regexp.Regexp{monthlyWords, weeklyWords, window5hWords}
	found, named := provider.QuotaClass(""), 0
	for i, re := range words {
		if re.MatchString(msg) {
			found, named = classes[i], named+1
		}
	}
	// A message naming several windows ("5-hour/weekly/monthly") names none:
	// the caller then asks the account's accounting, or assumes the shortest.
	if named == 1 {
		return found, true
	}
	return "", false
}

// refineWindow settles a window-agnostic quota verdict (a vendor code that
// fires for every window) from, in order, the message's window words and the
// account's own accounting: when usage sits at or above 80% of exactly one
// tracked window, that window is the one that ran out. Otherwise the 5h
// window is assumed — it is the shortest, so a wrong guess costs the least
// idle time.
func refineWindow(base provider.QuotaClass, pe *provider.ProviderError, msg string, usage router.AccountUsage, cfg model.AccountQuotaConfig) provider.QuotaClass {
	if base != provider.QuotaClass5h {
		return base
	}
	if class, ok := windowFromMessage(msg); ok {
		return class
	}
	if class, ok := windowFromUsage(usage, cfg); ok {
		return class
	}
	return base
}

func windowFromUsage(usage router.AccountUsage, cfg model.AccountQuotaConfig) (provider.QuotaClass, bool) {
	ratio := func(used, limit int64) float64 {
		if limit <= 0 {
			return 0
		}
		return float64(used) / float64(limit)
	}
	best, bestRatio := provider.QuotaClass5h, ratio(usage.Requests5h, cfg.Limit5hRequests)
	if r := ratio(usage.Tokens5h, cfg.Limit5hTokens); r > bestRatio {
		bestRatio = r
	}
	weeklyR, weeklyT := usage.Requests7d, usage.Tokens7d
	if cfg.WeeklyMode == model.WeeklyModeCalendarWeek {
		weeklyR, weeklyT = usage.RequestsWeek, usage.TokensWeek
	}
	if r := ratio(weeklyR, cfg.LimitWeeklyRequests); r > bestRatio {
		best, bestRatio = provider.QuotaClassWeekly, r
	}
	if r := ratio(weeklyT, cfg.LimitWeeklyTokens); r > bestRatio {
		best, bestRatio = provider.QuotaClassWeekly, r
	}
	if r := ratio(usage.RequestsMonth, cfg.LimitMonthlyRequests); r > bestRatio {
		best, bestRatio = provider.QuotaClassMonthly, r
	}
	if r := ratio(usage.TokensMonth, cfg.LimitMonthlyTokens); r > bestRatio {
		best, bestRatio = provider.QuotaClassMonthly, r
	}
	return best, bestRatio >= 0.8
}

// planCooldown is how long the account (or the account+model circuit) is left
// alone for a class. For a window the upstream's own reset instant is the
// best answer, then its Retry-After, then the account's configured default.
func planCooldown(class provider.QuotaClass, pe *provider.ProviderError, cfg model.AccountQuotaConfig) time.Duration {
	var d time.Duration
	switch class {
	case provider.QuotaClassRPMBurst:
		d = pe.RawRetryAfter
		if d <= 0 {
			d = defaultBurstCooldown
		}
		if d < minBurstCooldown {
			d = minBurstCooldown
		}
		if d > maxBurstCooldown {
			d = maxBurstCooldown
		}
		return d
	case provider.QuotaClassAuthInvalid:
		return model.AuthInvalidCooldown
	case provider.QuotaClassModelScoped:
		return 0 // the tracker's own persistent cooldown
	case provider.QuotaClassWeekly:
		d = cfg.CooldownWeekly()
	case provider.QuotaClassMonthly:
		d = cfg.CooldownMonthly()
	default:
		d = cfg.Cooldown5h()
	}
	if pe != nil {
		if until := time.Until(pe.RateLimitReset); !pe.RateLimitReset.IsZero() && until > minWindowCooldown {
			return minPlan(until, maxPlanCooldown)
		}
		if pe.RawRetryAfter > minWindowCooldown {
			return minPlan(pe.RawRetryAfter, maxPlanCooldown)
		}
	}
	return minPlan(d, maxPlanCooldown)
}

func minPlan(d, cap time.Duration) time.Duration {
	if d > cap {
		return cap
	}
	return d
}

// ── runtime shared with the per-request engine ──

// PlanPoolRuntime is the plan-pool state the per-request engines and the
// settlement path share. Engines are built per request, so it is wired once
// at startup (SetPlanPoolRuntime), the way the stream and attempt caps are.
// nil until wired: every plan-pool behavior then degrades to "none".
type PlanPoolRuntime struct {
	Cooldowns *router.AccountCooldownStore
	Quota     *router.AccountQuotaTracker
	Affinity  *router.AccountAffinity
	// Touch stamps an account's last-used time (throttled); nil skips it.
	Touch PlanPoolToucher
	// Allocations counts each allocated subject's monthly spend inside the
	// account that served it (000140); nil = not counted, so no limit applies.
	Allocations *router.AccountAllocationTracker
	// PrevKeyStamper records that a rotation's previous key had to serve
	// (throttled); nil skips it. It serves providers' own keys too.
	PrevKeyStamper PrevKeyStamper
	// touched is the throttle behind Touch: when each account was last
	// stamped (see plan_settle.go).
	touched touchThrottle
	// prevKeyStamps is the throttle behind PrevKeyStamper.
	prevKeyStamps prevKeyThrottle
}

// PrevKeyStamper records when the previous key of a rotation last had to
// serve. accountID 0 names the provider's own key. Implemented by
// repository.ProviderCredentialRepo.
type PrevKeyStamper interface {
	StampPrevKeyUsed(ctx context.Context, providerID, accountID int64, at time.Time) error
}

var planPool atomic.Pointer[PlanPoolRuntime]

// SetPlanPoolRuntime wires the shared plan-pool state.
func SetPlanPoolRuntime(rt *PlanPoolRuntime) { planPool.Store(rt) }

// PlanPool returns the wired runtime, or nil.
func PlanPool() *PlanPoolRuntime { return planPool.Load() }

// recordPlanFailure opens the account's circuit for the failure's class and
// mirrors an account-wide cooldown into the shared store and onto the row.
// The provider-level circuits are untouched: a plan failure says nothing
// about the endpoint, which the sibling accounts share.
func (e *FallbackEngine) recordPlanFailure(ctx context.Context, route *router.RouteResult, pf planFailure, errType provider.ErrorType, err error) {
	key, model := route.HealthKey(), route.ProviderModel
	detail := ""
	if pe, ok := err.(*provider.ProviderError); ok {
		detail = truncatePlanDetail(pe.Message)
	}
	if e.health != nil {
		switch pf.Class {
		case provider.QuotaClassRPMBurst:
			e.health.RecordBurstCooldown(key, model, "model", pf.Cooldown)
		case provider.QuotaClassModelScoped:
			e.health.RecordPersistentFailure(key, model, "model", pf.Cooldown)
		case provider.QuotaClassAuthInvalid:
			e.health.RecordPersistentFailure(key, "", "account", pf.Cooldown)
		default:
			e.health.RecordQuotaWindowCooldown(key, "", "account", pf.Cooldown)
		}
		// After the circuit exists, so the cause lands on the key that is open.
		e.health.RecordCause(key, model, string(errType), err.Error())
	}
	if !pf.Class.AccountWide() {
		return
	}
	rt := PlanPool()
	if rt == nil {
		return
	}
	rt.Cooldowns.SetAsync(ctx, route.AccountID, router.AccountCooldown{
		Until:  time.Now().Add(pf.Cooldown),
		Class:  pf.Class,
		Detail: detail,
	})
	slog.Warn("plan pool: account taken out of rotation",
		"provider", route.Provider.Name(), "account_id", route.AccountID, "account", route.AccountName,
		"quota_class", string(pf.Class), "cooldown", pf.Cooldown, "status", upstreamStatusOf(err))
}

// truncatePlanDetail bounds the upstream message kept on the account row.
func truncatePlanDetail(s string) string {
	if len(s) > 256 {
		return s[:256]
	}
	return s
}
