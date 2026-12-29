package service

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// linesOf builds the usage row of entry the way the ledger does and splits
// its cost into lines.
func linesOf(t *testing.T, entry *UsageEntry) []*model.UsageBillingLine {
	t.Helper()
	lines, ok := BuildBillingLines(buildUsageLog(entry), entry)
	require.True(t, ok, "the lines must derive")
	return lines
}

type lineTotals struct{ supplier, customer int64 }

// totals sums a line set in ledger units (1e-8), and asserts the sums are the
// row's: the rule every test here is an instance of.
func totalsOf(t *testing.T, entry *UsageEntry, lines []*model.UsageBillingLine) lineTotals {
	t.Helper()
	var sum lineTotals
	for _, l := range lines {
		sum.supplier += toUnits(l.SupplierAmount)
		sum.customer += toUnits(l.CustomerAmount)
	}
	assert.Equal(t, toUnits(entry.cost()), sum.supplier, "the supplier amounts add up to the row's cost")
	assert.Equal(t, toUnits(buildUsageLog(entry).BillableCost), sum.customer, "the customer amounts add up to the row's billable cost")
	return sum
}

func lineByMeter(t *testing.T, lines []*model.UsageBillingLine, meter string) *model.UsageBillingLine {
	t.Helper()
	var found []*model.UsageBillingLine
	for _, l := range lines {
		if l.Meter == meter {
			found = append(found, l)
		}
	}
	require.Len(t, found, 1, "exactly one %s line", meter)
	return found[0]
}

func attrsOf(t *testing.T, l *model.UsageBillingLine) map[string]any {
	t.Helper()
	if len(l.Attrs) == 0 {
		return nil
	}
	var m map[string]any
	require.NoError(t, json.Unmarshal(l.Attrs, &m))
	return m
}

func unattributed(lines []*model.UsageBillingLine) bool {
	for _, l := range lines {
		if l.Meter == model.BillingMeterUnattributed {
			return true
		}
	}
	return false
}

func TestBuildBillingLines_PlainTokens(t *testing.T) {
	t.Parallel()
	entry := &UsageEntry{
		EventID: "e-plain", OrgID: 7, APIKeyID: 9, ModelUsed: "m", RouteType: "openai",
		InputTokens: 1000, OutputTokens: 500, InputPrice: 2, OutputPrice: 10, PriceMultiplier: 1.5,
	}
	lines := linesOf(t, entry)
	require.Len(t, lines, 2)
	assert.False(t, unattributed(lines))
	totalsOf(t, entry, lines)

	in, out := lines[0], lines[1]
	assert.Equal(t, model.BillingMeterInput, in.Meter)
	assert.Equal(t, "token", in.Unit)
	assert.Equal(t, float64(1000), in.Quantity)
	assert.Equal(t, 2.0, in.SupplierUnitPrice)
	require.NotNil(t, in.ListUnitPrice)
	assert.Equal(t, 2.0, *in.ListUnitPrice, "no rule, no cache: the list price is the effective price")
	assert.Equal(t, 3.0, in.CustomerUnitPrice)
	assert.Equal(t, 2.0, in.SupplierAmount)
	assert.Equal(t, 3.0, in.CustomerAmount)

	assert.Equal(t, model.BillingMeterOutput, out.Meter)
	assert.Equal(t, 5.0, out.SupplierAmount)
	assert.Equal(t, 7.5, out.CustomerAmount)

	// The attribution is the row's, as a snapshot.
	assert.Equal(t, int64(7), in.OrgID)
	assert.Equal(t, int64(9), in.APIKeyID)
	assert.Equal(t, "m", in.ModelUsed)
	assert.Equal(t, "e-plain", in.EventID)
	assert.Equal(t, int16(1), in.LineNo)
	assert.Equal(t, int16(2), out.LineNo)
}

func TestBuildBillingLines_CachePricing(t *testing.T) {
	t.Parallel()
	cache := AnthropicCachePricing
	entry := &UsageEntry{
		EventID: "e-cache", InputTokens: 10000, OutputTokens: 500,
		CacheReadTokens: 8000, CacheCreationTokens: 1000, CacheCreation1hTokens: 400,
		InputPrice: 2, OutputPrice: 10,
		PricingInputs: TokenPricingInputs(cache, 1),
	}
	cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost, &cc.Discount

	lines := linesOf(t, entry)
	require.Len(t, lines, 5)
	assert.False(t, unattributed(lines))
	totalsOf(t, entry, lines)

	want := map[string]struct {
		quantity float64
		price    float64
		amount   float64
	}{
		model.BillingMeterInput:        {1000, 2.0, 2},
		model.BillingMeterCacheRead:    {8000, 0.2, 1.6},
		model.BillingMeterCacheWrite:   {600, 2.5, 1.5},
		model.BillingMeterCacheWrite1h: {400, 4.0, 1.6},
		model.BillingMeterOutput:       {500, 10.0, 5},
	}
	for i, meter := range []string{model.BillingMeterInput, model.BillingMeterCacheRead, model.BillingMeterCacheWrite, model.BillingMeterCacheWrite1h, model.BillingMeterOutput} {
		l := lines[i]
		assert.Equal(t, meter, l.Meter, "line %d", i)
		assert.Equal(t, int16(i+1), l.LineNo)
		w := want[meter]
		assert.Equal(t, w.quantity, l.Quantity, "%s quantity", meter)
		assert.InDelta(t, w.price, l.SupplierUnitPrice, 1e-12, "%s price", meter)
		assert.Equal(t, w.amount, l.SupplierAmount, "%s amount", meter)
	}
	// The cache meters' list price is the plain input price.
	for _, meter := range []string{model.BillingMeterCacheRead, model.BillingMeterCacheWrite, model.BillingMeterCacheWrite1h} {
		l := lineByMeter(t, lines, meter)
		require.NotNil(t, l.ListUnitPrice)
		assert.Equal(t, 2.0, *l.ListUnitPrice)
	}
	// The discount the row records is the list-price cost less the lines'.
	var listCost float64
	for _, l := range lines {
		price := l.SupplierUnitPrice
		if l.ListUnitPrice != nil {
			price = *l.ListUnitPrice
		}
		listCost += l.Quantity * price / 1000
	}
	assert.InDelta(t, *entry.CacheDiscount, listCost-cc.Cost, 1e-12)
}

func TestBuildBillingLines_ServiceTier(t *testing.T) {
	t.Parallel()
	for _, tier := range []float64{0.5, 1, 2} {
		entry := &UsageEntry{
			EventID: "e-tier", InputTokens: 3000, OutputTokens: 200, CacheReadTokens: 1000,
			InputPrice: 2, OutputPrice: 10, ServiceTier: "priority",
		}
		cache := DefaultCachePricing("openai")
		cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, 0, 0, entry.InputPrice, entry.OutputPrice)
		entry.PrecomputedCost, entry.CacheDiscount = cc.Cost*tier, costPtrOf(cc.Discount*tier)
		entry.PricingInputs = TokenPricingInputs(cache, tier)

		lines := linesOf(t, entry)
		require.False(t, unattributed(lines), "tier %v", tier)
		totalsOf(t, entry, lines)
		in := lineByMeter(t, lines, model.BillingMeterInput)
		assert.InDelta(t, 2.0*tier, in.SupplierUnitPrice, 1e-12, "tier %v: the effective price carries the tier", tier)
		require.NotNil(t, in.ListUnitPrice)
		assert.Equal(t, 2.0, *in.ListUnitPrice, "tier %v: the list price is before the tier", tier)
	}
}

func TestBuildBillingLines_ListPricesComeFromPricingDetail(t *testing.T) {
	t.Parallel()
	// A time-window rule cut the mapping's prices by a tenth: the entry's
	// prices are the effective ones, pricing_detail keeps the list ones.
	entry := &UsageEntry{
		EventID: "e-rule", InputTokens: 1000, OutputTokens: 100, InputPrice: 1.8, OutputPrice: 9,
		PricingDetail: datatypes.JSON(`{"list_input_price":2,"list_output_price":10,"input_price":1.8,"output_price":9,"hits":[{"kind":"time_window","rule_id":3,"name":"night","input_multiplier":0.9,"output_multiplier":0.9}]}`),
	}
	lines := linesOf(t, entry)
	require.Len(t, lines, 2)
	assert.Len(t, lines[0].Rules, len(entry.PricingDetail), "the token lines carry the rule detail")
	in, out := lines[0], lines[1]
	assert.Equal(t, 1.8, in.SupplierUnitPrice)
	require.NotNil(t, in.ListUnitPrice)
	assert.Equal(t, 2.0, *in.ListUnitPrice)
	require.NotNil(t, out.ListUnitPrice)
	assert.Equal(t, 10.0, *out.ListUnitPrice)

	// A spool line from before the entry carried the detail, or a request no
	// rule applied to: the list price is the entry's price.
	plain := &UsageEntry{EventID: "e-norule", InputTokens: 1000, OutputTokens: 100, InputPrice: 2, OutputPrice: 10}
	for _, l := range linesOf(t, plain) {
		require.NotNil(t, l.ListUnitPrice)
		assert.Equal(t, l.SupplierUnitPrice, *l.ListUnitPrice)
	}

	// A playground row under a rule: it records no pricing detail, so the
	// mapping's list prices are said on the inputs — and they win over the
	// entry's effective prices. A zero list price is a price, not "unsaid".
	said := &UsageEntry{EventID: "e-said", InputTokens: 1000, OutputTokens: 100, InputPrice: 1.8, OutputPrice: 9,
		PricingInputs: (&PricingInputs{}).WithListPrices(2, 0)}
	saidLines := linesOf(t, said)
	require.Len(t, saidLines, 2)
	require.NotNil(t, saidLines[0].ListUnitPrice)
	assert.Equal(t, 2.0, *saidLines[0].ListUnitPrice)
	assert.Equal(t, 1.8, saidLines[0].SupplierUnitPrice)
	require.NotNil(t, saidLines[1].ListUnitPrice)
	assert.Equal(t, 0.0, *saidLines[1].ListUnitPrice, "a free mapping's list price is kept, not replaced by the effective one")
	// Where a pricing detail is on the entry as well, both name the mapping's
	// prices: what is said outright is what the record would have said.
	withDetail := &UsageEntry{EventID: "e-said-detail", InputTokens: 1000, OutputTokens: 100, InputPrice: 1.8, OutputPrice: 9,
		PricingDetail: datatypes.JSON(`{"list_input_price":2,"list_output_price":10}`),
		PricingInputs: (&PricingInputs{}).WithListPrices(2, 10)}
	withDetailLines := linesOf(t, withDetail)
	require.Len(t, withDetailLines, 2)
	require.NotNil(t, withDetailLines[0].ListUnitPrice)
	assert.Equal(t, 2.0, *withDetailLines[0].ListUnitPrice)
	require.NotNil(t, withDetailLines[1].ListUnitPrice)
	assert.Equal(t, 10.0, *withDetailLines[1].ListUnitPrice)
}

func TestBuildBillingLines_ResponsesBuiltinTools(t *testing.T) {
	t.Parallel()
	entry := &UsageEntry{
		EventID: "e-tools", RouteType: "responses", InputTokens: 1000, OutputTokens: 100,
		InputPrice: 2, OutputPrice: 10, ServiceTier: "priority",
	}
	cache := DefaultCachePricing("responses")
	cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, 0, 0, 0, entry.InputPrice, entry.OutputPrice)
	toolCost := 0.03
	entry.PrecomputedCost = cc.Cost*2 + toolCost
	entry.CacheDiscount = costPtrOf(cc.Discount * 2)
	entry.PricingInputs = TokenPricingInputs(cache, 2).
		WithTools(BuiltinToolFees([]string{"web_search_call", "web_search_call", "function_call"}, map[string]float64{"web_search_call": 0.03, "function_call": 0}))

	lines := linesOf(t, entry)
	require.Len(t, lines, 3)
	totalsOf(t, entry, lines)
	tool := lineByMeter(t, lines, model.BillingMeterBuiltinTool)
	assert.Equal(t, "call", tool.Unit)
	assert.Equal(t, float64(1), tool.Quantity)
	assert.Equal(t, 0.03, tool.SupplierUnitPrice, "a tool fee is not scaled by the service tier")
	assert.Equal(t, "web_search_call", attrsOf(t, tool)["tool"])
}

func TestBuildBillingLines_ResponseCacheHit(t *testing.T) {
	t.Parallel()
	const hitMultiplier = 0.5
	entry := &UsageEntry{
		EventID: "e-hit", CacheHit: true, InputTokens: 1000, OutputTokens: 500, InputPrice: 2, OutputPrice: 10,
	}
	entry.PrecomputedCost = (2*1 + 10*0.5) * hitMultiplier
	entry.CacheDiscount = costPtrOf((2*1 + 10*0.5) * (1 - hitMultiplier))

	lines := linesOf(t, entry)
	require.Len(t, lines, 2)
	totalsOf(t, entry, lines)
	in := lineByMeter(t, lines, model.BillingMeterInput)
	assert.InDelta(t, 1.0, in.SupplierUnitPrice, 1e-12, "the HIT multiplier is in the effective price")
	require.NotNil(t, in.ListUnitPrice)
	assert.Equal(t, 2.0, *in.ListUnitPrice, "and not in the list price")
	assert.Equal(t, true, attrsOf(t, in)["cache_hit"])
	assert.Equal(t, 1.0, in.SupplierAmount)
	out := lineByMeter(t, lines, model.BillingMeterOutput)
	assert.InDelta(t, 5.0, out.SupplierUnitPrice, 1e-12)
	assert.Equal(t, 2.5, out.SupplierAmount)
}

func TestBuildBillingLines_Meters(t *testing.T) {
	t.Parallel()
	list := 0.04
	entry := &UsageEntry{
		EventID: "e-image", RouteType: "images", PrecomputedCost: 0.12, PriceMultiplier: 1.25,
		Meters: []Meter{{Meter: model.BillingMeterImage, Unit: "image", Quantity: 3, SupplierUnitPrice: 0.04,
			Attrs: map[string]any{"size": "1024x1024", "quality": "hd"}}},
	}
	entry.Meters[0].ListUnitPrice = &list

	lines := linesOf(t, entry)
	require.Len(t, lines, 1)
	totalsOf(t, entry, lines)
	l := lines[0]
	assert.Equal(t, model.BillingMeterImage, l.Meter)
	assert.Equal(t, "image", l.Unit)
	assert.Equal(t, float64(3), l.Quantity)
	assert.Equal(t, 0.04, l.SupplierUnitPrice)
	assert.Equal(t, 0.05, l.CustomerUnitPrice)
	assert.Equal(t, 0.12, l.SupplierAmount)
	assert.Equal(t, 0.15, l.CustomerAmount)
	assert.Equal(t, "1024x1024", attrsOf(t, l)["size"])
	assert.Nil(t, l.Rules, "a non-token meter carries no pricing-rule detail")
}

func TestBuildBillingLines_Unattributed(t *testing.T) {
	t.Parallel()
	t.Run("a total with no meters", func(t *testing.T) {
		t.Parallel()
		entry := &UsageEntry{EventID: "e-whole", RouteType: "video", PrecomputedCost: 0.5}
		lines := linesOf(t, entry)
		require.Len(t, lines, 1)
		totalsOf(t, entry, lines)
		l := lines[0]
		assert.Equal(t, model.BillingMeterUnattributed, l.Meter)
		assert.Equal(t, float64(1), l.Quantity)
		assert.Equal(t, 0.5, l.SupplierUnitPrice)
		assert.Nil(t, l.ListUnitPrice, "there is no list price for an unexplained cost")
	})
	t.Run("a cache-priced cost whose pricing was not attached", func(t *testing.T) {
		t.Parallel()
		cache := AnthropicCachePricing
		entry := &UsageEntry{EventID: "e-nopricing", InputTokens: 10000, OutputTokens: 0, CacheReadTokens: 8000, InputPrice: 2}
		cc := cache.CostWithTTL(entry.InputTokens, 0, entry.CacheReadTokens, 0, 0, entry.InputPrice, 0)
		entry.PrecomputedCost, entry.CacheDiscount = cc.Cost, &cc.Discount

		lines := linesOf(t, entry)
		require.True(t, unattributed(lines), "the missing pricing shows as a line, not as a wrong sum")
		totalsOf(t, entry, lines)
		rest := lineByMeter(t, lines, model.BillingMeterUnattributed)
		assert.InDelta(t, -cc.Discount, rest.SupplierAmount, 1e-12, "the line carries what the meters do not explain")
	})
}

func TestBuildBillingLines_RoundingStaysOnTheLargestLine(t *testing.T) {
	t.Parallel()
	// Prices that do not divide evenly at the ledger's precision: rounding
	// each line leaves a few ledger units against rounding the total. That
	// difference is rounding, not an unexplained cost — it goes to the
	// largest line, and no unattributed line appears.
	entry := &UsageEntry{
		EventID: "e-round", InputTokens: 100003, OutputTokens: 7777, CacheReadTokens: 33331, CacheCreationTokens: 777, CacheCreation1hTokens: 111,
		InputPrice: 2.333333333333, OutputPrice: 9.876543210987,
		PricingInputs: TokenPricingInputs(AnthropicCachePricing, 1.37),
	}
	cc := AnthropicCachePricing.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost*1.37, costPtrOf(cc.Discount*1.37)

	// The numbers do leave something to settle, or the test proves nothing.
	var sumOfRounded int64
	for _, c := range tokenComponents(entry) {
		sumOfRounded += toUnits(c.amount())
	}
	require.NotEqual(t, toUnits(entry.cost()), sumOfRounded, "pick numbers whose rounded lines do not already add up")

	lines := linesOf(t, entry)
	require.Len(t, lines, 5)
	assert.False(t, unattributed(lines))
	totalsOf(t, entry, lines)
	// Exactly one line carries the difference.
	var adjusted int
	for i, c := range tokenComponents(entry) {
		if toUnits(lines[i].SupplierAmount) != toUnits(c.amount()) {
			adjusted++
		}
	}
	assert.Equal(t, 1, adjusted, "the difference sits on one line")
}

func TestBuildBillingLines_NothingConsumedHasNoLines(t *testing.T) {
	t.Parallel()
	for name, entry := range map[string]*UsageEntry{
		"failed request":      {EventID: "e-fail", StatusCode: 502, ErrorType: "provider_error"},
		"rejected request":    {EventID: "e-reject", StatusCode: 429, ErrorType: "rate_limit"},
		"zero-priced tokens":  {EventID: "e-free", InputTokens: 100, OutputTokens: 10},
		"image not delivered": {EventID: "e-noimg", Meters: []Meter{{Meter: model.BillingMeterImage, Unit: "image", Quantity: 3, SupplierUnitPrice: 0}}},
	} {
		entry := entry
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lines, ok := BuildBillingLines(buildUsageLog(entry), entry)
			require.True(t, ok)
			switch name {
			case "zero-priced tokens", "image not delivered":
				// Consumed, not charged: the quantity is on record at 0.
				require.NotEmpty(t, lines)
				totalsOf(t, entry, lines)
				for _, l := range lines {
					assert.Zero(t, l.SupplierAmount)
				}
			default:
				assert.Empty(t, lines)
			}
		})
	}
}

func TestBuildBillingLines_EstimatedAndReasoningAttrs(t *testing.T) {
	t.Parallel()
	estimated := &UsageEntry{EventID: "e-est", InputTokens: 100, OutputTokens: 20, InputPrice: 1, OutputPrice: 1, TokensEstimated: true, ReasoningTokens: 15}
	lines := linesOf(t, estimated)
	assert.Equal(t, true, attrsOf(t, lineByMeter(t, lines, model.BillingMeterInput))["estimated"], "a gateway-estimated count is marked on its line")
	outAttrs := attrsOf(t, lineByMeter(t, lines, model.BillingMeterOutput))
	assert.Equal(t, true, outAttrs["estimated"])
	assert.EqualValues(t, 15, outAttrs["reasoning_tokens"], "the reasoning tokens ride on the output line, which prices them")

	exact := &UsageEntry{EventID: "e-exact", InputTokens: 100, OutputTokens: 20, InputPrice: 1, OutputPrice: 1, ReasoningTokens: 0}
	for _, l := range linesOf(t, exact) {
		assert.Nil(t, attrsOf(t, l), "nothing to say about a line whose counts the upstream reported")
	}
}

func TestBuildBillingLines_ClampsOutOfRangeCacheCounts(t *testing.T) {
	t.Parallel()
	cache := AnthropicCachePricing
	entry := &UsageEntry{
		EventID: "e-clamp", InputTokens: 100, OutputTokens: 10,
		CacheReadTokens: 500, CacheCreationTokens: 60, CacheCreation1hTokens: 10, InputPrice: 2, OutputPrice: 10,
		PricingInputs: TokenPricingInputs(cache, 1),
	}
	cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost, &cc.Discount

	lines := linesOf(t, entry)
	totalsOf(t, entry, lines)
	for _, l := range lines {
		assert.NotEqual(t, model.BillingMeterInput, l.Meter, "every input token was a cache read")
		assert.NotEqual(t, model.BillingMeterCacheWrite, l.Meter)
	}
	assert.Equal(t, float64(100), lineByMeter(t, lines, model.BillingMeterCacheRead).Quantity)
}

func TestBuildBillingLines_CustomerSide(t *testing.T) {
	t.Parallel()
	for _, mult := range []float64{0, -1, 0.3, 1, 1.3, 7} {
		entry := &UsageEntry{
			EventID: "e-mult", InputTokens: 3333, OutputTokens: 777, CacheReadTokens: 1111, CacheCreationTokens: 97, CacheCreation1hTokens: 31,
			InputPrice: 0.071, OutputPrice: 3.333, PriceMultiplier: mult,
			PricingInputs: TokenPricingInputs(AnthropicCachePricing, 1.7),
		}
		cache := AnthropicCachePricing
		cc := cache.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
		entry.PrecomputedCost, entry.CacheDiscount = cc.Cost*1.7, costPtrOf(cc.Discount*1.7)

		lines := linesOf(t, entry)
		require.False(t, unattributed(lines))
		totalsOf(t, entry, lines)
		want := mult
		if mult <= 0 {
			want = 1
		}
		for _, l := range lines {
			assert.InDelta(t, l.SupplierUnitPrice*want, l.CustomerUnitPrice, 1e-9)
		}
	}
}

func TestBuildBillingLines_DropsUnusableInputs(t *testing.T) {
	t.Parallel()
	bad := map[string]*UsageEntry{
		// A CacheDiscount makes the entry's cost its PrecomputedCost, the
		// unusable number.
		"NaN cost":            {EventID: "x", PrecomputedCost: math.NaN(), CacheDiscount: costPtrOf(0)},
		"infinite cost":       {EventID: "x", PrecomputedCost: math.Inf(1), CacheDiscount: costPtrOf(0)},
		"infinite price":      {EventID: "x", InputTokens: 1, InputPrice: math.Inf(1), CacheDiscount: costPtrOf(0)},
		"negative cost":       {EventID: "x", Meters: []Meter{{Meter: model.BillingMeterVideo, Unit: "video", Quantity: 1, SupplierUnitPrice: -1}}},
		"NaN multiplier":      {EventID: "x", InputTokens: 1, InputPrice: 1, PriceMultiplier: math.NaN()},
		"negative quantity":   {EventID: "x", Meters: []Meter{{Meter: model.BillingMeterImage, Unit: "image", Quantity: -1, SupplierUnitPrice: 1}}},
		"meter name too long": {EventID: "x", Meters: []Meter{{Meter: string(make([]byte, 33)), Unit: "image", Quantity: 1, SupplierUnitPrice: 1}}},
		"unit too long":       {EventID: "x", Meters: []Meter{{Meter: model.BillingMeterImage, Unit: string(make([]byte, 17)), Quantity: 1, SupplierUnitPrice: 1}}},
		"no meter name":       {EventID: "x", Meters: []Meter{{Unit: "image", Quantity: 1, SupplierUnitPrice: 1}}},
	}
	for name, entry := range bad {
		entry := entry
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, ok := BuildBillingLines(buildUsageLog(entry), entry)
			assert.False(t, ok)
		})
	}
	t.Run("no event id", func(t *testing.T) {
		t.Parallel()
		log := buildUsageLog(&UsageEntry{InputTokens: 1, InputPrice: 1})
		log.EventID = nil
		_, ok := BuildBillingLines(log, &UsageEntry{InputTokens: 1, InputPrice: 1})
		assert.False(t, ok)
	})
}

func TestBuildBillingLines_SurvivesTheDiskSpool(t *testing.T) {
	t.Parallel()
	entry := &UsageEntry{
		EventID: "e-spool", InputTokens: 10000, OutputTokens: 500, CacheReadTokens: 8000, CacheCreationTokens: 1000, CacheCreation1hTokens: 400,
		InputPrice: 2, OutputPrice: 10, PriceMultiplier: 1.2,
		PricingInputs: TokenPricingInputs(AnthropicCachePricing, 1.5).
			WithTools([]ToolFee{{Type: "web_search_call", UnitPrice: 0.03}}).
			WithListPrices(2, 12),
	}
	cc := AnthropicCachePricing.CostWithTTL(entry.InputTokens, entry.OutputTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.CacheCreation1hTokens, entry.InputPrice, entry.OutputPrice)
	entry.PrecomputedCost, entry.CacheDiscount = cc.Cost*1.5+0.03, costPtrOf(cc.Discount*1.5)
	entry.Meters = nil
	before := linesOf(t, entry)

	// The spool carries the entry as JSON: what comes back must derive the
	// same lines.
	raw, err := json.Marshal(entry)
	require.NoError(t, err)
	var back UsageEntry
	require.NoError(t, json.Unmarshal(raw, &back))
	after := linesOf(t, &back)
	require.Len(t, after, len(before))
	for i := range before {
		b, a := before[i], after[i]
		assert.Equal(t, b.Meter, a.Meter)
		assert.Equal(t, b.Quantity, a.Quantity)
		assert.Equal(t, b.SupplierUnitPrice, a.SupplierUnitPrice)
		assert.Equal(t, b.SupplierAmount, a.SupplierAmount)
		assert.Equal(t, b.CustomerAmount, a.CustomerAmount)
		assert.Equal(t, string(b.Attrs), string(a.Attrs))
		assert.Equal(t, b.ListUnitPrice, a.ListUnitPrice, b.Meter)
	}
}

func TestBuiltinToolFees(t *testing.T) {
	t.Parallel()
	prices := map[string]float64{"web_search_call": 0.01, "file_search_call": 0, "code_interpreter": -2}
	assert.Equal(t, []ToolFee{{Type: "web_search_call", UnitPrice: 0.01}},
		BuiltinToolFees([]string{"web_search_call", "web_search_call", "file_search_call", "code_interpreter", "function_call"}, prices))
	assert.Empty(t, BuiltinToolFees(nil, prices))
}

// toUnits decides on the decimal digits, not on amount * 1e8: a float sits a
// hair under or over the decimal it prints as, and the lines have to add up
// to what the column stores, to the unit.
func TestToUnits_RoundsOnTheDecimalDigits(t *testing.T) {
	t.Parallel()
	for in, want := range map[float64]int64{
		0:                    0,
		1:                    100000000,
		0.123456784:          12345678,
		0.123456785:          12345679, // the ninth decimal is a 5: away from zero
		0.123456789:          12345679,
		1.5e-8:               2,  // 1.5e-8 * 1e8 is 1.4999999999999998 in float arithmetic
		0.000000145:          15, // and 14.5 units * 1e8 comes out at 14
		2.5e-8:               3,
		3.333333333333333e-4: 33333,
		1e-20:                0,
		123456.789:           12345678900000,
		-0.123456785:         -12345679,
		-1.5e-8:              -2,
		-2.5e-8:              -3,
		-123456.789:          -12345678900000,
	} {
		assert.Equal(t, want, toUnits(in), "%v", in)
	}
	// Both halves of the drift are covered: a float product that sits under
	// the decimal, and one that sits over it. (Through variables: a constant
	// product is exact.)
	under, over := 1.5e-8, 0.000000145
	assert.Equal(t, int64(1), int64(math.Round(under*amountScale)), "under: the float product would have said 1")
	assert.Equal(t, int64(14), int64(math.Round(over*amountScale)), "over: the float product would have said 14")
}

func costPtrOf(f float64) *float64 { return &f }
