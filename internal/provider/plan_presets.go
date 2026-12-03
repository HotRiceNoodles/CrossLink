package provider

import "github.com/crosslink/internal/model"

// Built-in vendor presets of the plan pool (design §8.2, §9.4). Pure data: the
// admin catalog serves them as form defaults, and the quota classifier runs a
// preset's Rules once the provider's custom_quota_patterns have had their say.
// Every endpoint, price and error string here was read off the vendor's own
// documentation on 2026-12-03; §9.4 lists the sources and what the vendors do
// not publish.
//
// A vendor that sells one plan through separate China and international
// editions gets one preset per edition: the editions have separate endpoints
// and keys, and differ in price and in the language of their messages. Where
// the vendor documents the same error codes for both editions they share one
// rule set.
//
// Base URLs are stored the way the adapters consume them: without a trailing
// slash, including the version path for openai_compatible (the adapter
// appends /chat/completions; anthropic appends /v1/messages).

// PlanPresetAdapter is one endpoint a preset can be created with.
type PlanPresetAdapter struct {
	Type        string `json:"type"`
	BaseURL     string `json:"base_url"`
	Recommended bool   `json:"recommended,omitempty"`
}

// PlanPresetTier is one grade of a plan with what the vendor publishes for
// it. ID is what an account's plan_tier stores. Quota seeds the account's
// quota_config the way the preset's template does; for the plans metered in a
// unit CrossLink cannot count (credits, prompts) it carries only the published
// monthly price, which feeds the pool's cost accounting.
type PlanPresetTier struct {
	ID     string                   `json:"id"`
	Name   string                   `json:"name"`
	NameEn string                   `json:"name_en,omitempty"`
	Quota  model.AccountQuotaConfig `json:"quota"`
}

// The editions a vendor's plan is sold in.
const (
	PlanRegionCN   = "cn"
	PlanRegionIntl = "intl"
)

type PlanPreset struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	NameEn string `json:"name_en"`
	// Vendor groups the editions of one vendor's plan; Region is the market
	// an edition serves. Both are empty where the vendor has a single
	// edition.
	Vendor            string              `json:"vendor,omitempty"`
	Region            string              `json:"region,omitempty"`
	Adapters          []PlanPresetAdapter `json:"adapters"`
	AllowedExtensions []string            `json:"allowed_extensions"`
	// KeyPrefix is what a plan key of this vendor starts with, where the
	// vendor publishes one ("" = none published).
	KeyPrefix string `json:"key_prefix,omitempty"`
	// QuotaTemplate seeds an account's quota_config with the limits the
	// vendor publishes; everything it leaves at 0 is tracked only through
	// upstream errors. For a plan sold in several grades it carries what
	// holds for every grade; the grade's own limits and price are its tier's.
	QuotaTemplate model.AccountQuotaConfig `json:"quota_template"`
	// Tiers are the grades on sale, lowest first; a grade the vendor has
	// closed to new buyers is left out. Prices are the monthly list prices,
	// without the new-customer, quarterly and yearly discounts.
	Tiers []PlanPresetTier `json:"tiers,omitempty"`
	// Currency is the ISO 4217 unit of the published prices in Tiers and
	// QuotaTemplate: CNY for a China edition, USD for an international one.
	Currency string `json:"currency,omitempty"`
	// Rules classify the vendor's quota errors. A rule yielding quota_5h is
	// window-agnostic: the classifier refines it to weekly / monthly from the
	// error message before a cooldown is chosen.
	Rules []QuotaPattern `json:"quota_rules"`
}

// PlanPresetCustom is the preset of a provider whose vendor has no built-in
// rules: the admin writes custom_quota_patterns, or relies on the generic
// features (reset headers, Retry-After, message keywords).
const PlanPresetCustom = "custom_plan"

// GLM Coding Plan: open.bigmodel.cn and api.z.ai document the same codes;
// only the message language differs (Chinese / English). Every limit carries
// the reset instant inside the message text, in a format the vendor does not
// publish, so the cooldown falls back to the account's own defaults.
var zhipuPlanRules = concatRules(
	// Request rate (1302) and platform overload (1305).
	codeRules(QuotaClassRPMBurst, "1302", "1305"),
	// 1308 is the usage cap of whichever window its message names; 1316
	// names the 5-hour cap; 1318 and 1320 add a spend limit on top of it.
	codeRules(QuotaClass5h, "1308", "1316", "1318", "1320"),
	// 1310 says "weekly/monthly" without saying which: the plans on sale
	// publish a weekly cap only, so the shorter window is the safe reading.
	// 1317, 1319 and 1321 name the 7-day cap.
	codeRules(QuotaClassWeekly, "1310", "1317", "1319", "1321"),
	// The subscription itself is unusable: in arrears (1113), expired (1309),
	// the enterprise plan gone (1314), a key of another product type (1315),
	// or throttled under the fair-use policy until it is lifted (1313).
	codeRules(QuotaClassAuthInvalid, "1113", "1309", "1313", "1314", "1315"),
	codeRules(QuotaClassModelScoped, "1311"),
)

// Bailian Coding Plan: the China and the international FAQ publish the same
// English strings. The plan FAQ tags only "usage allocated quota exceeded" as
// a 429; the others arrive without a documented status.
var bailianCodingRules = concatRules(
	messageRules(QuotaClassWeekly, "week allocated quota exceeded"),
	messageRules(QuotaClassMonthly, "month allocated quota exceeded"),
	messageRules(QuotaClass5h, "hour allocated quota exceeded"),
	messageRules(QuotaClassRPMBurst, "usage allocated quota exceeded", "concurrency allocated quota exceeded"),
	// Model Studio's general codes, which its plan endpoints answer as well.
	codeRules(QuotaClassRPMBurst, "Throttling.RateQuota"),
	codeRules(QuotaClass5h, "Throttling.AllocationQuota"),
	codeRules(QuotaClassAuthInvalid, "InvalidApiKey", "AllocationQuota.FreeTierOnly"),
	codeRules(QuotaClassModelScoped, "access_denied"),
)

// Token Plan is metered in credits against a monthly allowance only, so its
// exhaustion is the monthly window. The same strings are published for
// token-plan.cn-beijing and token-plan.ap-southeast-1.
var bailianTokenRules = concatRules(
	messageRules(QuotaClassRPMBurst, "Requests rate limit exceeded"),
	messageRules(QuotaClassMonthly, "token-plan quota has been exhausted"),
	codeRules(QuotaClassRPMBurst, "Throttling.RateQuota"),
	codeRules(QuotaClassMonthly, "insufficient_quota"),
	// A plan key pointed at another plan's endpoint, or a pay-as-you-go key
	// at the plan's.
	messageRules(QuotaClassAuthInvalid, "invalid access token or token expired", "Incorrect API key provided"),
	codeRules(QuotaClassAuthInvalid, "InvalidApiKey"),
	// A model of the Team edition, called with a Personal key.
	codeRules(QuotaClassModelScoped, "AccessDenied.Unpurchased", "model_not_found"),
)

// MiniMax M Plan: one error table for both editions, with the message
// translated. The native endpoints put the code in base_resp.status_code; the
// OpenAI- and Anthropic-compatible ones answer with their own error body,
// where the code may ride inside the message, so both are matched.
var minimaxPlanRules = concatRules(
	messageRules(QuotaClassRPMBurst,
		"rate limit", "conn limit", "task concurrency", "rate growth limit", "token growth limit", "conn growth limit",
		"请求频率超限", "连接数限制", "任务并发数超限", "请求频率增长超限", "Token 用量增长超限", "连接数增长超限", "速率限制"),
	// 2056 and 2067 do not say which window ran out.
	messageRules(QuotaClass5h, "usage limit exceeded", "usage limit reached", "超出M Plan资源限制", "套餐额度已用完"),
	// The plan's credits are spent as well.
	messageRules(QuotaClassMonthly, "insufficient credit", "积分不足"),
	messageRules(QuotaClassAuthInvalid,
		"not authorized", "invalid API key", "insufficient balance", "not token plan token",
		"无效的 API Key", "未授权", "余额不足", "非 M Plan 订阅 Key"),
	messageRules(QuotaClassModelScoped,
		"token plan not support model", "plan tier does not support this model", "当前套餐不支持该模型", "当前套餐等级不支持该模型"),
	// 1039 (token limit) is a request-parameter error, not a limit of the
	// plan: it gets no rule.
	codeRules(QuotaClassRPMBurst, "1002", "1041", "1045", "2045", "2046", "2047", "2062"),
	codeRules(QuotaClass5h, "2056", "2067"),
	codeRules(QuotaClassMonthly, "2053"),
	codeRules(QuotaClassAuthInvalid, "1004", "1008", "2049", "2057"),
	codeRules(QuotaClassModelScoped, "2061", "2068"),
)

// Ark Coding Plan (Volcengine Ark, BytePlus ModelArk): one English error table
// for both editions, the international one a subset of the China codes.
var volcenginePlanRules = concatRules(
	// QuotaExceeded carries several meanings. The plan's own limit names all
	// three windows in one breath, so which one ran out is left to the
	// account's accounting; a used-up free trial is the model's, not the
	// account's.
	messageRules(QuotaClass5h, "5-hour/weekly/monthly usage quota"),
	messageRules(QuotaClassModelScoped, "free trial quota"),
	codeRules(QuotaClassRPMBurst,
		"RateLimitExceeded.EndpointRPMExceeded", "RateLimitExceeded.EndpointTPMExceeded", "RateLimitExceeded.EndpointFlexTPMExceeded",
		"ModelAccountRpmRateLimitExceeded", "ModelAccountTpmRateLimitExceeded", "ModelAccountFlexTpmRateLimitExceeded",
		"APIAccountRpmRateLimitExceeded", "AccountRateLimitExceeded",
		"ModelAccountConcurrentRequestsLimitExceeded", "InflightBatchsizeExceeded",
		"ServerOverloaded", "RequestBurstTooFast"),
	// The plan limit without its full message, the queued-tasks limit and the
	// Agent Plan's quota.
	codeRules(QuotaClass5h, "QuotaExceeded", "QuotaExceeded.AgentPlanQuotaExceeded", "AccountQuotaExceeded"),
	// InvalidSubscription is published with HTTP 400, which no status rule
	// would read as the credential's.
	codeRules(QuotaClassAuthInvalid, "InvalidSubscription", "InvalidAccountStatus", "AccountOverdueError"),
	codeRules(QuotaClassModelScoped, "UnsupportedModel"),
)

// Kimi Code publishes no machine codes; every rule is a message test, and the
// China and the international docs quote the same English strings.
var kimiCodeRules = concatRules(
	messageRules(QuotaClassRPMBurst,
		"concurrent request limit", "too many requests at the moment", "engine is currently overloaded",
		// Wordings of the same three limits in older revisions of the docs.
		"Too many concurrent requests", "Inference engine overloaded"),
	// The weekly cap applies to the legacy plans only.
	messageRules(QuotaClass5h, "5-hour usage limit"),
	messageRules(QuotaClassWeekly, "weekly (7-day) usage limit"),
	// The monthly credit pool, and the Extra Usage bought on top of it.
	messageRules(QuotaClassMonthly,
		"monthly usage limit", "credit balance is insufficient", "Extra Usage balance has run out", "Extra Usage limit set for your account"),
	messageRules(QuotaClassAuthInvalid,
		"API Key appears to be invalid", "Invalid Authentication", "was not found or is no longer active", "unable to verify your membership benefits"),
	// Entitlements of the grade. "k3-256k supports only 256K context" is a
	// request too long for the model, not a missing entitlement, and gets no
	// rule.
	messageRules(QuotaClassModelScoped, "does not have access to", "plan supports only"),
)

var PlanPresets = []PlanPreset{
	{
		ID: "zhipu_coding", Name: "智谱 GLM Coding Plan（国内站）", NameEn: "Zhipu GLM Coding Plan (China)",
		Vendor: "zhipu", Region: PlanRegionCN,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://open.bigmodel.cn/api/anthropic", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://open.bigmodel.cn/api/coding/paas/v4"},
		},
		// Metered in credits per 5 hours and per week, which no quota_config
		// can count: the windows are tracked through the errors alone.
		Currency: "CNY",
		Tiers: []PlanPresetTier{
			{ID: "lite", Name: "Lite", NameEn: "Lite", Quota: model.AccountQuotaConfig{MonthlyFee: 118}},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: model.AccountQuotaConfig{MonthlyFee: 538}},
			{ID: "max", Name: "Max", NameEn: "Max", Quota: model.AccountQuotaConfig{MonthlyFee: 1078}},
		},
		Rules: zhipuPlanRules,
	},
	{
		ID: "zhipu_coding_intl", Name: "智谱 GLM Coding Plan（Z.ai 国际站）", NameEn: "GLM Coding Plan by Z.ai (International)",
		Vendor: "zhipu", Region: PlanRegionIntl,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://api.z.ai/api/anthropic", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://api.z.ai/api/coding/paas/v4"},
		},
		Currency: "USD",
		Tiers: []PlanPresetTier{
			{ID: "lite", Name: "Lite", NameEn: "Lite", Quota: model.AccountQuotaConfig{MonthlyFee: 18}},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: model.AccountQuotaConfig{MonthlyFee: 80}},
			{ID: "max", Name: "Max", NameEn: "Max", Quota: model.AccountQuotaConfig{MonthlyFee: 168}},
		},
		Rules: zhipuPlanRules,
	},
	{
		ID: "bailian_coding", Name: "阿里云百炼 Coding Plan（国内站）", NameEn: "Alibaba Cloud Bailian Coding Plan (China)",
		Vendor: "bailian", Region: PlanRegionCN,
		Adapters: []PlanPresetAdapter{
			{Type: "openai_compatible", BaseURL: "https://coding.dashscope.aliyuncs.com/v1", Recommended: true},
			{Type: "anthropic", BaseURL: "https://coding.dashscope.aliyuncs.com/apps/anthropic"},
		},
		KeyPrefix: "sk-sp-",
		// The Pro grade is the only one on sale: 6,000 requests per rolling
		// 5h, 45,000 per week (resets Monday 00:00 UTC+8) and 90,000 per
		// month (resets on the subscription day). Lite is closed to new
		// buyers and publishes no numbers.
		Currency:      "CNY",
		QuotaTemplate: requestQuota(6000, 45000, 90000, 200),
		Tiers:         []PlanPresetTier{{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: requestQuota(6000, 45000, 90000, 200)}},
		Rules:         bailianCodingRules,
	},
	{
		ID: "bailian_coding_intl", Name: "阿里云百炼 Coding Plan（国际站）", NameEn: "Alibaba Cloud Model Studio Coding Plan (International)",
		Vendor: "bailian", Region: PlanRegionIntl,
		Adapters: []PlanPresetAdapter{
			{Type: "openai_compatible", BaseURL: "https://coding-intl.dashscope.aliyuncs.com/v1", Recommended: true},
			{Type: "anthropic", BaseURL: "https://coding-intl.dashscope.aliyuncs.com/apps/anthropic"},
		},
		KeyPrefix:     "sk-sp-",
		Currency:      "USD",
		QuotaTemplate: requestQuota(6000, 45000, 90000, 50),
		Tiers:         []PlanPresetTier{{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: requestQuota(6000, 45000, 90000, 50)}},
		Rules:         bailianCodingRules,
	},
	{
		ID: "bailian_token_cn", Name: "阿里云百炼 Token Plan（国内站）", NameEn: "Alibaba Cloud Bailian Token Plan (China)",
		Vendor: "bailian", Region: PlanRegionCN,
		Adapters: []PlanPresetAdapter{
			{Type: "openai_compatible", BaseURL: "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", Recommended: true},
			{Type: "anthropic", BaseURL: "https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic"},
		},
		KeyPrefix: "sk-sp-",
		// Credits per subscription month, with no 5-hour or weekly cap: not
		// countable in requests or tokens.
		Currency: "CNY",
		Tiers: []PlanPresetTier{
			{ID: "lite", Name: "Lite", NameEn: "Lite", Quota: model.AccountQuotaConfig{MonthlyFee: 39}},
			{ID: "essential", Name: "Essential", NameEn: "Essential", Quota: model.AccountQuotaConfig{MonthlyFee: 79}},
			{ID: "standard", Name: "Standard", NameEn: "Standard", Quota: model.AccountQuotaConfig{MonthlyFee: 139}},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: model.AccountQuotaConfig{MonthlyFee: 312}},
			// The Team edition bills per seat, one key to a seat.
			{ID: "team-standard", Name: "团队版 标准坐席", NameEn: "Team Standard seat", Quota: model.AccountQuotaConfig{MonthlyFee: 150}},
			{ID: "team-advanced", Name: "团队版 高级坐席", NameEn: "Team Advanced seat", Quota: model.AccountQuotaConfig{MonthlyFee: 550}},
			{ID: "team-premium", Name: "团队版 尊享坐席", NameEn: "Team Premium seat", Quota: model.AccountQuotaConfig{MonthlyFee: 1298}},
		},
		Rules: bailianTokenRules,
	},
	{
		ID: "bailian_token", Name: "阿里云百炼 Token Plan（国际站）", NameEn: "Alibaba Cloud Model Studio Token Plan (International)",
		Vendor: "bailian", Region: PlanRegionIntl,
		Adapters: []PlanPresetAdapter{
			{Type: "openai_compatible", BaseURL: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1", Recommended: true},
			{Type: "anthropic", BaseURL: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/apps/anthropic"},
		},
		KeyPrefix: "sk-sp-",
		Currency:  "USD",
		Tiers: []PlanPresetTier{
			{ID: "lite", Name: "Lite", NameEn: "Lite", Quota: model.AccountQuotaConfig{MonthlyFee: 6}},
			{ID: "essential", Name: "Essential", NameEn: "Essential", Quota: model.AccountQuotaConfig{MonthlyFee: 10}},
			{ID: "standard", Name: "Standard", NameEn: "Standard", Quota: model.AccountQuotaConfig{MonthlyFee: 18}},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: model.AccountQuotaConfig{MonthlyFee: 43}},
			{ID: "team-standard", Name: "Team Standard seat", NameEn: "Team Standard seat", Quota: model.AccountQuotaConfig{MonthlyFee: 20}},
			{ID: "team-advanced", Name: "Team Advanced seat", NameEn: "Team Advanced seat", Quota: model.AccountQuotaConfig{MonthlyFee: 75}},
			{ID: "team-premium", Name: "Team Premium seat", NameEn: "Team Premium seat", Quota: model.AccountQuotaConfig{MonthlyFee: 180}},
		},
		Rules: bailianTokenRules,
	},
	{
		ID: "volcengine_coding", Name: "火山方舟 Coding Plan（国内站）", NameEn: "Volcengine Ark Coding Plan (China)",
		Vendor: "volcengine", Region: PlanRegionCN,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://ark.cn-beijing.volces.com/api/coding", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://ark.cn-beijing.volces.com/api/coding/v3"},
		},
		Currency: "CNY",
		// The vendor's figures are estimates for one model (Doubao Seed 2.0
		// Lite in Claude Code); a model with a higher deduction coefficient
		// uses them up faster.
		Tiers: []PlanPresetTier{
			{ID: "lite", Name: "Lite", NameEn: "Lite", Quota: requestQuota(1200, 9000, 18000, 40)},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: requestQuota(6000, 45000, 90000, 200)},
		},
		Rules: volcenginePlanRules,
	},
	{
		ID: "volcengine_coding_intl", Name: "BytePlus ModelArk Coding Plan（国际站）", NameEn: "BytePlus ModelArk Coding Plan (International)",
		Vendor: "volcengine", Region: PlanRegionIntl,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://ark.ap-southeast.bytepluses.com/api/coding", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://ark.ap-southeast.bytepluses.com/api/coding/v3"},
		},
		Currency: "USD",
		Tiers: []PlanPresetTier{
			{ID: "lite", Name: "Lite", NameEn: "Lite", Quota: requestQuota(1900, 12000, 24000, 10)},
			// The Pro grade's price is not published.
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: requestQuota(9500, 60000, 120000, 0)},
			// The Team edition bills per seat, each with a personal grade's
			// quota.
			{ID: "team-lite", Name: "Team Lite seat", NameEn: "Team Lite seat", Quota: requestQuota(1900, 12000, 24000, 20)},
			{ID: "team-pro", Name: "Team Pro seat", NameEn: "Team Pro seat", Quota: requestQuota(9500, 60000, 120000, 100)},
		},
		Rules: volcenginePlanRules,
	},
	{
		ID: "minimax_token_cn", Name: "MiniMax M Plan（国内站）", NameEn: "MiniMax M Plan (China)",
		Vendor: "minimax", Region: PlanRegionCN,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://api.minimax.cn/anthropic", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://api.minimax.cn/v1"},
		},
		KeyPrefix: "sk-cp-",
		// Metered in windows the vendor describes only as a multiple of the
		// Go grade: not countable in requests or tokens.
		Currency: "CNY",
		Tiers: []PlanPresetTier{
			{ID: "go", Name: "Go", NameEn: "Go", Quota: model.AccountQuotaConfig{MonthlyFee: 49}},
			{ID: "explore", Name: "Explore", NameEn: "Explore", Quota: model.AccountQuotaConfig{MonthlyFee: 119}},
			{ID: "build", Name: "Build", NameEn: "Build", Quota: model.AccountQuotaConfig{MonthlyFee: 469}},
		},
		Rules: minimaxPlanRules,
	},
	{
		// The id predates the vendor's renames (Coding Plan, then Token Plan,
		// now M Plan).
		ID: "minimax_token", Name: "MiniMax M Plan（国际站）", NameEn: "MiniMax M Plan (International)",
		Vendor: "minimax", Region: PlanRegionIntl,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://api.minimax.io/anthropic", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://api.minimax.io/v1"},
		},
		KeyPrefix: "sk-cp-",
		Currency:  "USD",
		Tiers: []PlanPresetTier{
			{ID: "go", Name: "Go", NameEn: "Go", Quota: model.AccountQuotaConfig{MonthlyFee: 22}},
			{ID: "explore", Name: "Explore", NameEn: "Explore", Quota: model.AccountQuotaConfig{MonthlyFee: 55}},
			{ID: "build", Name: "Build", NameEn: "Build", Quota: model.AccountQuotaConfig{MonthlyFee: 132}},
		},
		Rules: minimaxPlanRules,
	},
	{
		ID: "kimi_coding", Name: "Kimi Code 会员套餐（国内站）", NameEn: "Kimi Code Membership (China)",
		Vendor: "kimi", Region: PlanRegionCN,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://api.kimi.com/coding", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://api.kimi.com/coding/v1"},
		},
		// Kimi publishes no allowance figures and no key format.
		AllowedExtensions: []string{"prompt_cache_key"},
		Currency:          "CNY",
		// The Go grade carries no Kimi Code quota at all.
		Tiers: []PlanPresetTier{
			{ID: "plus", Name: "Plus", NameEn: "Plus", Quota: model.AccountQuotaConfig{MonthlyFee: 99}},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: model.AccountQuotaConfig{MonthlyFee: 199}},
			{ID: "max", Name: "Max", NameEn: "Max", Quota: model.AccountQuotaConfig{MonthlyFee: 699}},
			{ID: "ultra", Name: "Ultra", NameEn: "Ultra", Quota: model.AccountQuotaConfig{MonthlyFee: 1399}},
		},
		Rules: kimiCodeRules,
	},
	{
		ID: "kimi_coding_intl", Name: "Kimi Code 会员套餐（国际站）", NameEn: "Kimi Code Membership (International)",
		Vendor: "kimi", Region: PlanRegionIntl,
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://api.kimi.ai/coding", Recommended: true},
			{Type: "openai_compatible", BaseURL: "https://api.kimi.ai/coding/v1"},
		},
		AllowedExtensions: []string{"prompt_cache_key"},
		Currency:          "USD",
		Tiers: []PlanPresetTier{
			{ID: "plus", Name: "Plus", NameEn: "Plus", Quota: model.AccountQuotaConfig{MonthlyFee: 19}},
			{ID: "pro", Name: "Pro", NameEn: "Pro", Quota: model.AccountQuotaConfig{MonthlyFee: 39}},
			{ID: "max", Name: "Max", NameEn: "Max", Quota: model.AccountQuotaConfig{MonthlyFee: 99}},
			{ID: "ultra", Name: "Ultra", NameEn: "Ultra", Quota: model.AccountQuotaConfig{MonthlyFee: 199}},
		},
		Rules: kimiCodeRules,
	},
	{
		ID: "claude_plan", Name: "Anthropic API（官方或兼容端点）", NameEn: "Anthropic API (official or compatible endpoint)",
		Vendor: "anthropic",
		Adapters: []PlanPresetAdapter{
			{Type: "anthropic", BaseURL: "https://api.anthropic.com", Recommended: true},
		},
		// Plan windows are announced only through the unified reset headers,
		// which the classifier reads as a generic feature.
	},
	{
		ID: PlanPresetCustom, Name: "自定义厂商", NameEn: "Custom vendor",
	},
}

var planPresetsByID = func() map[string]*PlanPreset {
	m := make(map[string]*PlanPreset, len(PlanPresets))
	for i := range PlanPresets {
		m[PlanPresets[i].ID] = &PlanPresets[i]
	}
	return m
}()

// PlanPresetByID returns the built-in preset with the given id, or nil.
func PlanPresetByID(id string) *PlanPreset {
	return planPresetsByID[id]
}

func concatRules(groups ...[]QuotaPattern) []QuotaPattern {
	var out []QuotaPattern
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func codeRules(class QuotaClass, codes ...string) []QuotaPattern {
	out := make([]QuotaPattern, 0, len(codes))
	for _, c := range codes {
		out = append(out, QuotaPattern{Class: class, MatchField: MatchCode, Pattern: c})
	}
	return out
}

func messageRules(class QuotaClass, substrings ...string) []QuotaPattern {
	out := make([]QuotaPattern, 0, len(substrings))
	for _, s := range substrings {
		out = append(out, QuotaPattern{Class: class, MatchField: MatchMessage, Pattern: s})
	}
	return out
}

// requestQuota is a plan grade metered in requests: per 5 hours, per week and
// per month, and the monthly price (0 where none is published). The week
// resets Monday 00:00 in both plans that use it, Bailian and Ark.
func requestQuota(per5h, perWeek, perMonth int64, fee float64) model.AccountQuotaConfig {
	return model.AccountQuotaConfig{
		Limit5hRequests: per5h, LimitWeeklyRequests: perWeek, LimitMonthlyRequests: perMonth,
		WeeklyMode: model.WeeklyModeCalendarWeek, SoftThreshold: model.DefaultSoftThreshold,
		MonthlyFee: fee,
	}
}
