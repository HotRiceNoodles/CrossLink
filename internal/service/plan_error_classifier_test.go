package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func poolRoute(preset, extra, quotaCfg string) *router.RouteResult {
	cfg, err := model.ParseAccountQuotaConfig([]byte(quotaCfg))
	if err != nil {
		panic(err)
	}
	return &router.RouteResult{
		Provider:      &mockProvider{name: "pool"},
		ProviderModel: "glm-5",
		ProviderRow:   &model.Provider{ID: 1, AdapterType: "openai_compatible"},
		IsPlanPool:    true, AccountID: 7, AccountName: "acc-7",
		PlanConfig:   provider.ParsePlanConfig([]byte(fmt.Sprintf(`{"plan_mode":true,"plan_preset":%q%s}`, preset, extra))),
		AccountQuota: cfg,
	}
}

func upstreamErr(status int, code, msg string, typ provider.ErrorType) *provider.ProviderError {
	return &provider.ProviderError{StatusCode: status, Code: code, Message: msg, ErrorType: typ}
}

func planErrType(status int) provider.ErrorType {
	switch status {
	case 429:
		return provider.ErrorRateLimit
	case 401, 403:
		return provider.ErrorAuth
	case 404:
		return provider.ErrorNotFound
	}
	return provider.ErrorServer
}

func TestPlanFailureOf_VendorPresets(t *testing.T) {
	cases := []struct {
		preset    string
		status    int
		code, msg string
		want      provider.QuotaClass
	}{
		// Zhipu: codes; 1308's message names the window.
		{"zhipu_coding", 429, "1302", "您的API调用频率过高", provider.QuotaClassRPMBurst},
		{"zhipu_coding", 429, "1305", "平台高峰负载", provider.QuotaClassRPMBurst},
		{"zhipu_coding", 429, "1308", "已达到 5小时 的使用上限", provider.QuotaClass5h},
		{"zhipu_coding", 429, "1308", "已达到 本周 的使用上限", provider.QuotaClassWeekly},
		// Bailian coding plan.
		{"bailian_coding", 429, "Throttling.RateQuota", "Requests rate limit exceeded", provider.QuotaClassRPMBurst},
		{"bailian_coding", 429, "Throttling.AllocationQuota", "Requests allocation quota exceeded", provider.QuotaClass5h},
		{"bailian_coding", 429, "insufficient_quota", "quota exhausted", provider.QuotaClass5h},
		{"bailian_coding", 401, "InvalidApiKey", "Invalid API-key provided.", provider.QuotaClassAuthInvalid},
		{"bailian_coding", 403, "AllocationQuota.FreeTierOnly", "free tier only", provider.QuotaClassAuthInvalid},
		{"bailian_coding", 403, "access_denied", "model not in plan", provider.QuotaClassModelScoped},
		// Volcengine.
		{"volcengine_coding", 429, "RateLimitExceeded.EndpointRPMExceeded", "rate limit", provider.QuotaClassRPMBurst},
		{"volcengine_coding", 429, "QuotaExceeded.AgentPlanQuotaExceeded", "The AgentPlan quota exceeded", provider.QuotaClass5h},
		{"volcengine_coding", 403, "InvalidSubscription", "subscription expired", provider.QuotaClassAuthInvalid},
		{"volcengine_coding", 404, "UnsupportedModel", "model not supported", provider.QuotaClassModelScoped},
		// MiniMax: base_resp codes, whatever the HTTP status.
		{"minimax_token", 200, "1002", "rate limit", provider.QuotaClassRPMBurst},
		{"minimax_token", 200, "2056", "usage limit exceeded", provider.QuotaClass5h},
		{"minimax_token", 401, "1004", "Invalid API key", provider.QuotaClassAuthInvalid},
		{"minimax_token", 403, "2061", "token plan not support model", provider.QuotaClassModelScoped},
		// Kimi: messages only, as its error reference quotes them.
		{"kimi_coding", 429, "", "Too many concurrent requests", provider.QuotaClassRPMBurst},
		{"kimi_coding", 429, "", "You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends.", provider.QuotaClass5h},
		{"kimi_coding", 429, "", "You've reached your weekly (7-day) usage limit. Your quota will reset when the current 7-day window ends.", provider.QuotaClassWeekly},
		{"kimi_coding", 429, "", "You've reached your monthly usage limit for this billing cycle. Your quota will be refreshed in the next cycle.", provider.QuotaClassMonthly},
		{"kimi_coding", 403, "", "We're unable to verify your membership benefits at this time. Please ensure your membership is active.", provider.QuotaClassAuthInvalid},
		{"kimi_coding", 403, "", "Your current subscription does not have access to k3.1-pro. Upgrade to higher-tier Kimi Code plans.", provider.QuotaClassModelScoped},
	}
	for _, tc := range cases {
		t.Run(tc.preset+"/"+tc.code+"/"+tc.msg, func(t *testing.T) {
			route := poolRoute(tc.preset, "", "")
			pf := planFailureOf(route, upstreamErr(tc.status, tc.code, tc.msg, planErrType(tc.status)), ClassifiedError{})
			assert.Equal(t, tc.want, pf.Class)
			if tc.want == provider.QuotaClassModelScoped {
				assert.Zero(t, pf.Cooldown, "a model-scoped failure uses the tracker's own persistent cooldown")
			} else {
				assert.Positive(t, pf.Cooldown, "every account cooldown carries its duration")
			}
		})
	}
}

// Each vendor's two editions against the strings its own documentation
// quotes, plus the codes the first pass of the catalog had left out.
func TestPlanFailureOf_RegionalEditions(t *testing.T) {
	cases := []struct {
		name      string
		preset    string
		status    int
		code, msg string
		want      provider.QuotaClass
	}{
		// GLM Coding Plan: one code table, a Chinese and an English wording.
		{"Zhipu plan expired", "zhipu_coding", 429, "1309", "您的 GLM Coding Plan 套餐已到期，暂无法使用", provider.QuotaClassAuthInvalid},
		{"Z.ai plan expired", "zhipu_coding_intl", 429, "1309", "Your GLM Coding Plan package has expired and is temporarily unavailable.", provider.QuotaClassAuthInvalid},
		{"Zhipu 1310 weekly", "zhipu_coding", 429, "1310", "您已达到每周/每月使用上限，您的限额将在 `2026-12-08 14:00:00` 重置", provider.QuotaClassWeekly},
		{"Z.ai 1310 weekly", "zhipu_coding_intl", 429, "1310", "Weekly/Monthly Limit Exhausted. Your limit will reset at `2026-12-08 14:00:00`", provider.QuotaClassWeekly},
		{"Zhipu 7-day cap", "zhipu_coding", 429, "1317", "已达到 7 天使用上限。主账号余额不足，无法使用超额按量付费。", provider.QuotaClassWeekly},
		{"Z.ai 5-hour cap", "zhipu_coding_intl", 429, "1316", "Usage limit reached for the past 5 hours. Insufficient balance for extra usage.", provider.QuotaClass5h},
		{"Zhipu 5-hour cap", "zhipu_coding", 429, "1316", "已达到 5 小时使用上限。主账号余额不足", provider.QuotaClass5h},
		{"Zhipu model outside the plan", "zhipu_coding", 429, "1311", "当前订阅套餐暂未开放`glm-x`权限", provider.QuotaClassModelScoped},
		{"Z.ai in arrears", "zhipu_coding_intl", 429, "1113", "Insufficient balance or no resource package. Please recharge.", provider.QuotaClassAuthInvalid},
		{"Zhipu fair-use throttle", "zhipu_coding", 429, "1313", "您的账户当前使用模式不符合公平使用策略，请求频率已受到限制。", provider.QuotaClassAuthInvalid},
		{"Zhipu 1308 names its window", "zhipu_coding", 429, "1308", "已达到 `2000 credits` 的使用上限。您的限额将在 `2026-12-03 18:00:00` 重置", provider.QuotaClass5h},
		// Bailian Coding Plan: the limits its own FAQ names.
		{"Bailian 5-hour cap", "bailian_coding", 429, "", "hour allocated quota exceeded", provider.QuotaClass5h},
		{"Bailian intl weekly cap", "bailian_coding_intl", 429, "", "week allocated quota exceeded", provider.QuotaClassWeekly},
		{"Bailian intl monthly cap", "bailian_coding_intl", 429, "", "month allocated quota exceeded", provider.QuotaClassMonthly},
		{"Bailian short limit", "bailian_coding", 429, "", "usage allocated quota exceeded", provider.QuotaClassRPMBurst},
		{"Bailian intl concurrency", "bailian_coding_intl", 429, "", "concurrency allocated quota exceeded", provider.QuotaClassRPMBurst},
		// Token Plan: a monthly credit allowance.
		{"Token Plan intl exhausted", "bailian_token", 429, "insufficient_quota", "insufficient_quota: Your token-plan quota has been exhausted.", provider.QuotaClassMonthly},
		{"Token Plan cn exhausted", "bailian_token_cn", 429, "insufficient_quota", "insufficient_quota: Your token-plan quota has been exhausted.", provider.QuotaClassMonthly},
		{"Token Plan throttle", "bailian_token", 429, "", "Requests rate limit exceeded", provider.QuotaClassRPMBurst},
		{"Token Plan key on a Coding endpoint", "bailian_token_cn", 401, "", "invalid access token or token expired", provider.QuotaClassAuthInvalid},
		{"Token Plan team-only model", "bailian_token", 403, "AccessDenied.Unpurchased", "AccessDenied.Unpurchased: Access to model denied.", provider.QuotaClassModelScoped},
		// MiniMax M Plan: a rate limit is a burst, spent credits the month.
		{"MiniMax intl rate limit", "minimax_token", 429, "2062", "M Plan rate limit reached", provider.QuotaClassRPMBurst},
		{"MiniMax cn rate limit", "minimax_token_cn", 200, "2062", "超出 M Plan 速率限制", provider.QuotaClassRPMBurst},
		{"MiniMax cn 5-hour cap", "minimax_token_cn", 200, "2056", "超出M Plan资源限制", provider.QuotaClass5h},
		{"MiniMax code riding in the message", "minimax_token", 429, "", "usage limit exceeded", provider.QuotaClass5h},
		{"MiniMax credits spent", "minimax_token", 429, "2053", "insufficient credit", provider.QuotaClassMonthly},
		{"MiniMax pay-as-you-go key", "minimax_token_cn", 429, "2057", "非 M Plan 订阅 Key", provider.QuotaClassAuthInvalid},
		{"MiniMax grade without the model", "minimax_token", 403, "2068", "The current plan tier does not support this model", provider.QuotaClassModelScoped},
		// Kimi Code.
		{"Kimi intl legacy weekly cap", "kimi_coding_intl", 429, "", "You've reached your weekly (7-day) usage limit. Your quota will reset when the current 7-day window ends.", provider.QuotaClassWeekly},
		{"Kimi cn monthly pool", "kimi_coding", 429, "", "You've reached your monthly usage limit for this billing cycle.", provider.QuotaClassMonthly},
		{"Kimi intl credits", "kimi_coding_intl", 429, "", "Your credit balance is insufficient. To continue, purchase extra usage or upgrade your plan", provider.QuotaClassMonthly},
		{"Kimi intl concurrent requests", "kimi_coding_intl", 429, "", "You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again.", provider.QuotaClassRPMBurst},
		{"Kimi intl dead key", "kimi_coding_intl", 401, "", "The API Key appears to be invalid or may have expired.", provider.QuotaClassAuthInvalid},
		{"Kimi cn 1M entitlement", "kimi_coding", 403, "", "Your current plan supports only k3.1-pro up to 256K context.", provider.QuotaClassModelScoped},
		// Ark Coding Plan: one English table for both editions.
		{"Ark plan limit", "volcengine_coding", 429, "QuotaExceeded", "You have exceeded the 5-hour/weekly/monthly usage quota. It will reset at 2026-12-03 18:00:00.", provider.QuotaClass5h},
		{"ModelArk plan limit", "volcengine_coding_intl", 429, "QuotaExceeded", "You have exceeded the 5-hour/weekly/monthly usage quota. It will reset at 2026-12-03 18:00:00.", provider.QuotaClass5h},
		{"Ark free trial", "volcengine_coding", 429, "QuotaExceeded", "Your account [acc] has exhausted its free trial quota for the [doubao-seed-2.1-pro] model.", provider.QuotaClassModelScoped},
		{"Ark concurrency", "volcengine_coding", 429, "ModelAccountConcurrentRequestsLimitExceeded", "The account-level concurrent requests limit for this model has been exceeded.", provider.QuotaClassRPMBurst},
		{"ModelArk concurrency", "volcengine_coding_intl", 429, "InflightBatchsizeExceeded", "The Inflight Batchsize limit has been exceeded.", provider.QuotaClassRPMBurst},
		{"Ark subscription", "volcengine_coding", 400, "InvalidSubscription", "does not have a valid coding plan subscription", provider.QuotaClassAuthInvalid},
		{"ModelArk account status", "volcengine_coding_intl", 401, "InvalidAccountStatus", "There is an issue with your account status.", provider.QuotaClassAuthInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route := poolRoute(tc.preset, "", "")
			pf := planFailureOf(route, upstreamErr(tc.status, tc.code, tc.msg, planErrType(tc.status)), ClassifiedError{})
			assert.Equal(t, tc.want, pf.Class)
		})
	}
}

// Ark's plan limit names all three windows in one message: the account's own
// accounting says which one ran out, and an untracked account keeps the
// shortest cooldown.
func TestPlanFailureOf_MessageNamingSeveralWindows(t *testing.T) {
	pe := upstreamErr(429, "QuotaExceeded", "You have exceeded the 5-hour/weekly/monthly usage quota.", provider.ErrorRateLimit)
	route := poolRoute("volcengine_coding", "", `{"limit_5h_requests":1200,"limit_weekly_requests":9000,"limit_monthly_requests":18000,"weekly_mode":"calendar_week"}`)
	for _, tc := range []struct {
		name  string
		usage router.AccountUsage
		want  provider.QuotaClass
	}{
		{"5-hour", router.AccountUsage{Requests5h: 1150}, provider.QuotaClass5h},
		{"week", router.AccountUsage{Requests5h: 300, RequestsWeek: 8700}, provider.QuotaClassWeekly},
		{"month", router.AccountUsage{Requests5h: 300, RequestsWeek: 4000, RequestsMonth: 17600}, provider.QuotaClassMonthly},
		{"nothing near a limit", router.AccountUsage{Requests5h: 100}, provider.QuotaClass5h},
	} {
		route.AccountUsage = tc.usage
		assert.Equal(t, tc.want, planFailureOf(route, pe, ClassifiedError{}).Class, tc.name)
	}
	route.AccountUsage = router.AccountUsage{Requests7d: 9999}
	assert.Equal(t, provider.QuotaClass5h, planFailureOf(poolRoute("volcengine_coding", "", ""), pe, ClassifiedError{}).Class, "an untracked account")

	// The generic path reads the same message the same way: no window is
	// named, so a quota phrase falls back to the 5-hour window.
	custom := poolRoute(provider.PlanPresetCustom, "", "")
	assert.Equal(t, provider.QuotaClass5h, planFailureOf(custom, upstreamErr(429, "", "usage limit reached for the 5-hour/weekly/monthly quota", provider.ErrorRateLimit), ClassifiedError{}).Class)
	// A message naming one window still names it.
	assert.Equal(t, provider.QuotaClassMonthly, planFailureOf(custom, upstreamErr(429, "", "monthly limit reached", provider.ErrorRateLimit), ClassifiedError{}).Class)
	assert.Equal(t, provider.QuotaClassWeekly, planFailureOf(custom, upstreamErr(429, "", "7 天使用上限", provider.ErrorRateLimit), ClassifiedError{}).Class)
	assert.Equal(t, provider.QuotaClass5h, planFailureOf(custom, upstreamErr(429, "", "已达到 5 小时使用上限", provider.ErrorRateLimit), ClassifiedError{}).Class)
}

func TestPlanFailureOf_GenericFeatures(t *testing.T) {
	route := poolRoute(provider.PlanPresetCustom, "", "")

	t.Run("status verdicts", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			msg    string
			want   provider.QuotaClass
		}{
			{"401 is always the credential", 401, "anything", provider.QuotaClassAuthInvalid},
			{"403 naming the credential", 403, "Invalid API key", provider.QuotaClassAuthInvalid},
			{"403 free tier", 403, "This key is on the FreeTierOnly mode", provider.QuotaClassAuthInvalid},
			{"403 naming the model", 403, "HighSpeed model access denied", provider.QuotaClassModelScoped},
			{"403 ambiguous keeps the account", 403, "forbidden", provider.QuotaClassModelScoped},
			{"403 naming a window", 403, "insufficient_quota", provider.QuotaClass5h},
			{"404 unknown model", 404, "model not found", provider.QuotaClassModelScoped},
			{"429 with a quota phrase", 429, "usage limit reached", provider.QuotaClass5h},
			{"429 bare", 429, "rate limit", provider.QuotaClassRPMBurst},
			{"5xx is not a plan verdict", 500, "internal error", ""},
			{"400 is not a plan verdict", 400, "invalid parameter", ""},
			{"200 with a quota phrase", 200, "quota exceeded", provider.QuotaClass5h},
		}
		for _, tc := range cases {
			pf := planFailureOf(route, upstreamErr(tc.status, "", tc.msg, provider.ClassifyError(upstreamErr(tc.status, "", tc.msg, ""))), ClassifiedError{})
			assert.Equal(t, tc.want, pf.Class, tc.name)
		}
	})

	t.Run("Retry-After tiers", func(t *testing.T) {
		for _, tc := range []struct {
			after time.Duration
			want  provider.QuotaClass
		}{
			{0, provider.QuotaClassRPMBurst},
			{20 * time.Second, provider.QuotaClassRPMBurst},
			{2 * time.Hour, provider.QuotaClass5h},
			{2 * 24 * time.Hour, provider.QuotaClassWeekly},
			{10 * 24 * time.Hour, provider.QuotaClassMonthly},
		} {
			pe := upstreamErr(429, "", "rate limit exceeded", provider.ErrorRateLimit)
			pe.RawRetryAfter = tc.after
			pf := planFailureOf(route, pe, ClassifiedError{})
			assert.Equal(t, tc.want, pf.Class, "retry-after %s", tc.after)
		}
	})

	t.Run("unified reset headers name the window", func(t *testing.T) {
		for window, want := range map[string]provider.QuotaClass{
			"5h": provider.QuotaClass5h, "7d": provider.QuotaClassWeekly, "30d": provider.QuotaClassMonthly,
		} {
			pe := upstreamErr(429, "", "rate_limit_error", provider.ErrorRateLimit)
			pe.RateLimitWindow = window
			pe.RateLimitReset = time.Now().Add(3 * time.Hour)
			pf := planFailureOf(route, pe, ClassifiedError{})
			assert.Equal(t, want, pf.Class, window)
			assert.Greater(t, pf.Cooldown, 2*time.Hour+50*time.Second, "the cooldown follows the advertised reset")
		}
	})

	t.Run("message words beat Retry-After", func(t *testing.T) {
		pe := upstreamErr(429, "", "Weekly quota exhausted", provider.ErrorRateLimit)
		pe.RawRetryAfter = 30 * time.Second
		assert.Equal(t, provider.QuotaClassWeekly, planFailureOf(route, pe, ClassifiedError{}).Class)
	})
}

func TestPlanFailureOf_Precedence(t *testing.T) {
	burst := upstreamErr(429, "1302", "frequency", provider.ErrorRateLimit)

	t.Run("a classification rule outranks the preset", func(t *testing.T) {
		route := poolRoute("zhipu_coding", "", "")
		pf := planFailureOf(route, burst, ClassifiedError{RuleID: 5, Scope: "account", Persistent: true})
		assert.Equal(t, provider.QuotaClass5h, pf.Class, "an account-scoped rule is read as an exhausted window")
		pf = planFailureOf(route, burst, ClassifiedError{RuleID: 5, Scope: "model", Persistent: true})
		assert.Equal(t, provider.QuotaClassModelScoped, pf.Class)
	})

	t.Run("custom patterns outrank the preset", func(t *testing.T) {
		route := poolRoute("zhipu_coding", `,"custom_quota_patterns":[{"class":"quota_monthly","match_field":"code","pattern":"1302"}]`, "")
		assert.Equal(t, provider.QuotaClassMonthly, planFailureOf(route, burst, ClassifiedError{}).Class)
	})

	t.Run("a custom regex on the message", func(t *testing.T) {
		route := poolRoute(provider.PlanPresetCustom, `,"custom_quota_patterns":[{"class":"auth_invalid","match_field":"message","pattern":"account .* deactivated","regex":true}]`, "")
		pe := upstreamErr(403, "", "Account acme was deactivated", provider.ErrorAuth)
		assert.Equal(t, provider.QuotaClassAuthInvalid, planFailureOf(route, pe, ClassifiedError{}).Class)
	})

	t.Run("only account routes get a plan verdict", func(t *testing.T) {
		plain := makeRoute("pool")
		plain.PlanConfig = provider.ParsePlanConfig([]byte(`{"plan_mode":true,"plan_preset":"zhipu_coding"}`))
		assert.Equal(t, planFailure{}, planFailureOf(plain, burst, ClassifiedError{}))
		assert.Equal(t, planFailure{}, planFailureOf(nil, burst, ClassifiedError{}))
		route := poolRoute("zhipu_coding", "", "")
		assert.Equal(t, planFailure{}, planFailureOf(route, errors.New("dial tcp: connection refused"), ClassifiedError{}), "a network error is not the plan's verdict")
		assert.Equal(t, planFailure{}, planFailureOf(route, context.DeadlineExceeded, ClassifiedError{}))
	})
}

func TestRefineWindow(t *testing.T) {
	cfg := model.AccountQuotaConfig{
		Limit5hRequests: 100, LimitWeeklyRequests: 1000, LimitMonthlyRequests: 5000,
	}.WithDefaults()
	pe := upstreamErr(429, "Throttling.AllocationQuota", "allocation quota exceeded", provider.ErrorRateLimit)
	route := poolRoute("bailian_coding", "", "")

	t.Run("message words", func(t *testing.T) {
		weekly := upstreamErr(429, "Throttling.AllocationQuota", "每周额度已用尽", provider.ErrorRateLimit)
		assert.Equal(t, provider.QuotaClassWeekly, planFailureOf(route, weekly, ClassifiedError{}).Class)
	})

	t.Run("the window closest to its limit", func(t *testing.T) {
		route.AccountQuota = cfg
		route.AccountUsage = router.AccountUsage{Requests5h: 40, Requests7d: 870}
		assert.Equal(t, provider.QuotaClassWeekly, planFailureOf(route, pe, ClassifiedError{}).Class)
		route.AccountUsage = router.AccountUsage{Requests5h: 95, Requests7d: 870}
		assert.Equal(t, provider.QuotaClass5h, planFailureOf(route, pe, ClassifiedError{}).Class, "5h is the closer of two exhausted windows")
		route.AccountUsage = router.AccountUsage{RequestsMonth: 4600}
		assert.Equal(t, provider.QuotaClassMonthly, planFailureOf(route, pe, ClassifiedError{}).Class)
	})

	t.Run("below the threshold the 5h window is assumed", func(t *testing.T) {
		route.AccountQuota = cfg
		route.AccountUsage = router.AccountUsage{Requests5h: 10, Requests7d: 100}
		assert.Equal(t, provider.QuotaClass5h, planFailureOf(route, pe, ClassifiedError{}).Class)
	})

	t.Run("an untracked account", func(t *testing.T) {
		route.AccountQuota = model.AccountQuotaConfig{}
		route.AccountUsage = router.AccountUsage{Requests7d: 9999}
		assert.Equal(t, provider.QuotaClass5h, planFailureOf(route, pe, ClassifiedError{}).Class)
	})
}

func TestPlanCooldown(t *testing.T) {
	cfg, err := model.ParseAccountQuotaConfig([]byte(`{"cooldown_5h_minutes":45,"cooldown_weekly_hours":24,"cooldown_monthly_hours":48}`))
	require.NoError(t, err)

	t.Run("account defaults", func(t *testing.T) {
		assert.Equal(t, 45*time.Minute, planCooldown(provider.QuotaClass5h, nil, cfg))
		assert.Equal(t, 24*time.Hour, planCooldown(provider.QuotaClassWeekly, nil, cfg))
		assert.Equal(t, 48*time.Hour, planCooldown(provider.QuotaClassMonthly, nil, cfg))
		assert.Equal(t, model.AuthInvalidCooldown, planCooldown(provider.QuotaClassAuthInvalid, nil, cfg))
		assert.Equal(t, time.Duration(0), planCooldown(provider.QuotaClassModelScoped, nil, cfg))
		assert.Equal(t, model.DefaultCooldown5h, planCooldown(provider.QuotaClass5h, nil, model.AccountQuotaConfig{}))
	})

	t.Run("the upstream's reset instant wins, then Retry-After", func(t *testing.T) {
		pe := upstreamErr(429, "", "", provider.ErrorRateLimit)
		pe.RateLimitReset = time.Now().Add(3 * time.Hour)
		pe.RawRetryAfter = 2 * time.Hour
		assert.Greater(t, planCooldown(provider.QuotaClassWeekly, pe, cfg), 3*time.Hour-time.Second)
		pe.RateLimitReset = time.Time{}
		assert.Equal(t, 2*time.Hour, planCooldown(provider.QuotaClassWeekly, pe, cfg))
		// A reset instant already past (clock skew) says nothing: the default
		// applies once the Retry-After is gone too.
		pe.RateLimitReset = time.Now().Add(-time.Minute)
		pe.RawRetryAfter = 0
		assert.Equal(t, 24*time.Hour, planCooldown(provider.QuotaClassWeekly, pe, cfg))
	})

	t.Run("bursts are clamped", func(t *testing.T) {
		pe := upstreamErr(429, "", "", provider.ErrorRateLimit)
		pe.RawRetryAfter = 500 * time.Second
		assert.Equal(t, maxBurstCooldown, planCooldown(provider.QuotaClassRPMBurst, pe, cfg))
		pe.RawRetryAfter = 3 * time.Second
		assert.Equal(t, minBurstCooldown, planCooldown(provider.QuotaClassRPMBurst, pe, cfg))
		assert.Equal(t, defaultBurstCooldown, planCooldown(provider.QuotaClassRPMBurst, upstreamErr(429, "", "", ""), cfg))
	})

	t.Run("capped", func(t *testing.T) {
		pe := upstreamErr(429, "", "", provider.ErrorRateLimit)
		pe.RateLimitReset = time.Now().Add(60 * 24 * time.Hour)
		assert.Equal(t, maxPlanCooldown, planCooldown(provider.QuotaClassMonthly, pe, cfg))
	})
}

// capturingPersister records the cooldown writes the store mirrors onto rows.
type capturingPersister struct {
	mu    sync.Mutex
	calls []capturedCooldown
}

type capturedCooldown struct {
	id             int64
	until          *time.Time
	reason, detail string
}

func (p *capturingPersister) SetCooldown(_ context.Context, id int64, until *time.Time, reason, detail string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, capturedCooldown{id: id, until: until, reason: reason, detail: detail})
	return nil
}

func (p *capturingPersister) snapshot() []capturedCooldown {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]capturedCooldown(nil), p.calls...)
}

// TestFallbackEngine_RecordsPlanFailureOnTheAccount drives the engine over a
// pool account that fails with a plan error: the account's own circuit opens
// on the right key, the provider-level circuit its siblings share stays
// closed, and an account-wide cooldown reaches the shared store and the row.
func TestFallbackEngine_RecordsPlanFailureOnTheAccount(t *testing.T) {
	cases := []struct {
		name      string
		err       *provider.ProviderError
		wantClass provider.QuotaClass
		// which of the account's two circuits opens
		accountKey, modelKey bool
		shared               bool
	}{
		{"exhausted window opens the account", upstreamErr(429, "1308", "已达到 5小时 的使用上限", provider.ErrorRateLimit), provider.QuotaClass5h, true, false, true},
		{"dead credential opens the account", upstreamErr(401, "", "Invalid API key", provider.ErrorAuth), provider.QuotaClassAuthInvalid, true, false, true},
		{"burst opens the account for this model only", upstreamErr(429, "1302", "frequency", provider.ErrorRateLimit), provider.QuotaClassRPMBurst, false, true, false},
		{"model outside the plan opens this model only", upstreamErr(404, "", "model not found", provider.ErrorNotFound), provider.QuotaClassModelScoped, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			health := provider.NewHealthTracker()
			persister := &capturingPersister{}
			SetPlanPoolRuntime(&PlanPoolRuntime{Cooldowns: router.NewAccountCooldownStore(nil, persister)})
			t.Cleanup(func() { SetPlanPoolRuntime(nil) })

			engine := NewFallbackEngine(health, router.FallbackConfig{RetryOn: []string{"rate_limit", "auth", "not_found"}})
			first, sibling := poolRoute("zhipu_coding", "", ""), poolRoute("zhipu_coding", "", "")
			first.AccountID, sibling.AccountID = 7, 8
			sibling.AccountName = "acc-8"

			var attempts []int64
			result := engine.ExecuteNonStream(context.Background(), []*router.RouteResult{first, sibling}, func(_ context.Context, route *router.RouteResult) (any, error) {
				attempts = append(attempts, route.AccountID)
				if route.AccountID == 7 {
					return nil, tc.err
				}
				return "ok", nil
			})
			require.Nil(t, result.FinalError)
			assert.Equal(t, []int64{7, 8}, attempts, "the request moves on to the sibling account")
			assert.Equal(t, sibling, result.Route)

			key := provider.AccountHealthKey("pool", 7)
			assert.Equal(t, provider.CircuitOpen, health.CircuitState(key, "glm-5"), "the account's circuit is open")
			if tc.accountKey {
				assert.Equal(t, provider.CircuitOpen, health.CircuitState(key, "other-model"), "account-wide: every model")
				assert.Contains(t, health.OpenCircuitDescription(key, ""), tc.err.Message, "the recorded cause explains the skip")
			} else {
				assert.Equal(t, provider.CircuitClosed, health.CircuitState(key, "other-model"), "model-scoped: sibling models keep serving")
			}
			assert.Equal(t, provider.CircuitClosed, health.CircuitState("pool", "glm-5"), "the provider-level circuit is untouched")
			assert.Equal(t, provider.CircuitClosed, health.CircuitState(provider.AccountHealthKey("pool", 8), "glm-5"), "the sibling account is untouched")

			if !tc.shared {
				assert.Empty(t, persister.snapshot(), "a model-scoped failure is not an account cooldown")
				return
			}
			var writes []capturedCooldown
			require.Eventually(t, func() bool {
				writes = persister.snapshot()
				return len(writes) == 1
			}, 3*time.Second, 10*time.Millisecond)
			assert.Equal(t, int64(7), writes[0].id)
			assert.Equal(t, string(tc.wantClass), writes[0].reason)
			assert.Equal(t, tc.err.Message, writes[0].detail)
			require.NotNil(t, writes[0].until)
			assert.True(t, time.Now().Before(*writes[0].until))
		})
	}
}

func TestFallbackEngine_NonPoolRoutesKeepTheLegacyRecording(t *testing.T) {
	health := provider.NewHealthTracker()
	persister := &capturingPersister{}
	SetPlanPoolRuntime(&PlanPoolRuntime{Cooldowns: router.NewAccountCooldownStore(nil, persister)})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	// Without a classifier the legacy transient path applies: the provider
	// circuit opens on the third consecutive failure, as it always did.
	engine := NewFallbackEngine(health, router.FallbackConfig{})
	route := makeRoute("plain")
	fail := func(context.Context, *router.RouteResult) (any, error) {
		return nil, upstreamErr(401, "", "Invalid API key", provider.ErrorAuth)
	}
	for i := 0; i < 2; i++ {
		require.Error(t, engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, fail).FinalError)
		assert.Equal(t, provider.CircuitClosed, health.CircuitState("plain", ""))
	}
	require.Error(t, engine.ExecuteNonStream(context.Background(), []*router.RouteResult{route}, fail).FinalError)
	assert.Equal(t, provider.CircuitOpen, health.CircuitState("plain", ""))
	assert.Empty(t, persister.snapshot(), "no plan failure was recorded")
}
