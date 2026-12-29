package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/big"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"gorm.io/datatypes"
)

// Billing lines: what a usage row's cost was made of, one line per meter
// (model.UsageBillingLine). They are derived here, at the moment the row is
// written, from the numbers the entry already carries plus two inputs the
// handlers attach — PricingInputs and Meters — so that a replay of the entry
// derives the same lines, and the disk spool carries inputs, not lines.
//
// The rule the lines are held to: the supplier amounts of an event's lines
// add up to its usage row's cost, the customer amounts to its billable_cost.
// The difference, when the meters do not explain the cost, is a line of its
// own (unattributed) rather than a silent gap.

var (
	billingLinesWrittenTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cl_usage_billing_lines_written_total",
		Help: "Billing lines written with their usage rows (model.UsageBillingLine).",
	})
	billingLinesDroppedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "cl_usage_billing_lines_dropped_total",
		Help: "Usage events whose billing lines were not written because they could not be derived (by reason). The usage row is written either way.",
	}, []string{"reason"})
	billingLinesWriteFailedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cl_usage_billing_lines_write_failed_total",
		Help: "Writes whose usage rows went in and whose billing lines did not; the usage rows were then written alone.",
	})
	billingLinesUnattributedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cl_usage_billing_lines_unattributed_total",
		Help: "Usage events with an unattributed billing line: a cost the meters do not explain. Usually a pricing rule or a call type the derivation does not know yet.",
	})
)

// create writes one usage row, and its billing lines when the row has any
// (see writeWithLines).
func (s *UsageService) create(ctx context.Context, log *model.UsageLog, entry *UsageEntry) error {
	var lines []*model.UsageBillingLine
	if s.repo.BillingLinesEnabled() {
		lines = s.billingLines(log, entry)
	}
	return s.writeWithLines(lines,
		func() error { return s.repo.CreateWithLines(ctx, log, lines) },
		func() error { return s.repo.Create(ctx, log) })
}

// createBatch is create for rows written together (LogBatchChecked): logs[i]
// is the row entries[i] was built into.
func (s *UsageService) createBatch(ctx context.Context, logs []*model.UsageLog, entries []*UsageEntry) error {
	var lines []*model.UsageBillingLine
	if s.repo.BillingLinesEnabled() {
		for i, entry := range entries {
			lines = append(lines, s.billingLines(logs[i], entry)...)
		}
	}
	return s.writeWithLines(lines,
		func() error { return s.repo.CreateBatchWithLines(ctx, logs, lines) },
		func() error { return s.repo.CreateBatch(ctx, logs) })
}

// writeWithLines is the one rule of the write path, for a row and for a
// batch. Without lines — nothing consumed, nothing charged, or the lines
// table not there — the usage rows take the path every row took before the
// lines existed (withoutLines).
//
// The lines can fail a write in two ways. When the usage rows themselves
// fail, the error is returned as it always was and nothing was written. When
// the rows went in and only the lines failed, the transaction is rolled back
// and the rows are written alone: a billing row is never held back by its
// lines.
func (s *UsageService) writeWithLines(lines []*model.UsageBillingLine, withLines, withoutLines func() error) error {
	if len(lines) == 0 {
		return withoutLines()
	}
	if err := withLines(); err != nil {
		if err := s.linesFailed(err); err != nil {
			return err
		}
		if err := withoutLines(); err != nil {
			return err
		}
		// The rows are in and the lines are not: of this event only the
		// unattributed count is still true. Nothing counts as written.
		countUnattributed(lines)
		return nil
	}
	billingLinesWrittenTotal.Add(float64(len(lines)))
	countUnattributed(lines)
	return nil
}

// billingLines derives the lines of one usage row; nil when it has none or
// when they could not be derived (counted — the row is written regardless).
func (s *UsageService) billingLines(log *model.UsageLog, entry *UsageEntry) []*model.UsageBillingLine {
	lines, ok := BuildBillingLines(log, entry)
	if !ok {
		billingLinesDroppedTotal.WithLabelValues("derivation").Inc()
		return nil
	}
	return lines
}

// linesFailed settles a write whose lines failed. The error it returns is
// the write's own: non-nil only when the usage rows were not written either,
// which is the caller's to return as before. The table being missing — the
// migration has not run — is said once and stops the recording of lines.
func (s *UsageService) linesFailed(err error) error {
	var lw *repository.LinesWriteError
	if !errors.As(err, &lw) {
		return err
	}
	billingLinesWriteFailedTotal.Inc()
	if repository.IsMissingTable(lw.Cause) {
		s.repo.DisableBillingLines()
		slog.Error("usage billing lines are not recorded: their table is missing (has migration 000152 run?)", "error", lw.Cause)
	} else {
		// A failure that is not the missing table may be there at every write
		// for as long as it lasts: said once in a while, not once per batch.
		if last := linesFailureLoggedAt.Load(); last == 0 || time.Since(time.Unix(0, last)) >= linesFailureLogEvery {
			linesFailureLoggedAt.Store(time.Now().UnixNano())
			slog.Warn("usage billing lines could not be written; the usage rows were written without them (said again in a minute at most)", "error", lw.Cause)
		}
	}
	return nil
}

// linesFailureLoggedAt is when a persistent failure of the lines was last
// logged (linesFailed), 0 before the first.
var linesFailureLoggedAt atomic.Int64

const linesFailureLogEvery = time.Minute

func countUnattributed(lines []*model.UsageBillingLine) {
	for _, l := range lines {
		if l.Meter == model.BillingMeterUnattributed {
			billingLinesUnattributedTotal.Inc()
			return
		}
	}
}

// PricingInputs is how the cost of an entry was computed, where that is more
// than quantity times price. A nil PricingInputs means none of it applied.
type PricingInputs struct {
	// Cache is the prompt-cache pricing the cost was computed under; nil is
	// the zero pricing (cache tokens at the plain input price).
	Cache *CachePricing `json:"cache,omitempty"`
	// TierMult is the service tier's price multiplier, already in the cost.
	// It applies to the token meters only. 0 means 1.
	TierMult float64 `json:"tier_mult,omitempty"`
	// Tools are the builtin tools a Responses request executed that carry a
	// price per call; they are already in the cost, outside the tier.
	Tools []ToolFee `json:"tools,omitempty"`
	// ListIn and ListOut are the mapping's list prices, per 1000 tokens, for
	// a row that records no pricing record of its own — a playground row's, a
	// response-cache HIT's — so that its token lines still name the list
	// price when a pricing rule moved the effective one. nil: the entry's
	// pricing_detail says, or its own prices when there is no detail (no rule
	// applied).
	ListIn  *float64 `json:"list_in,omitempty"`
	ListOut *float64 `json:"list_out,omitempty"`
}

// WithListPrices returns a copy of in that names the mapping's list prices
// (see PricingInputs.ListIn).
func (in *PricingInputs) WithListPrices(listIn, listOut float64) *PricingInputs {
	out := *in
	out.ListIn, out.ListOut = &listIn, &listOut
	return &out
}

// WithTools returns in with the builtin tool fees of the request on it.
func (in *PricingInputs) WithTools(fees []ToolFee) *PricingInputs {
	in.Tools = fees
	return in
}

// ToolFee is the per-call price of one type of builtin tool.
type ToolFee struct {
	Type      string  `json:"type"`
	UnitPrice float64 `json:"unit_price"`
}

// Meter is a quantity the cost was computed from that is not a token count:
// images by the piece, speech by the character, transcription by the second,
// a video by the piece. The lines of an entry with Meters are its Meters —
// the entry's token counts are not priced.
type Meter struct {
	Meter             string  `json:"meter"`
	Unit              string  `json:"unit"`
	Quantity          float64 `json:"quantity"`
	SupplierUnitPrice float64 `json:"supplier_unit_price"`
	// ListUnitPrice is the price before any adjustment: nil when there is
	// none — the mapping's price is the list price for everything but tokens
	// (the constructors below record it), or when there is no list price at
	// all (a cost the upstream reported whole).
	ListUnitPrice *float64       `json:"list_unit_price,omitempty"`
	Attrs         map[string]any `json:"attrs,omitempty"`
}

// ImageMeter is the images a request delivered, by the piece, at the
// mapping's price for that size and quality. No rule adjusts a price like
// this one, so it is the list price too.
func ImageMeter(count int, unitPrice float64, size, quality string) Meter {
	attrs := map[string]any{}
	if size != "" {
		attrs["size"] = size
	}
	if quality != "" {
		attrs["quality"] = quality
	}
	list := unitPrice
	return Meter{Meter: model.BillingMeterImage, Unit: "image", Quantity: float64(count), SupplierUnitPrice: unitPrice, ListUnitPrice: &list, Attrs: nonEmptyAttrs(attrs)}
}

// SpeechCharMeter is text-to-speech input, by the character.
func SpeechCharMeter(chars int, unitPrice float64) Meter {
	list := unitPrice
	return Meter{Meter: model.BillingMeterSpeechChar, Unit: "char", Quantity: float64(chars), SupplierUnitPrice: unitPrice, ListUnitPrice: &list}
}

// TranscriptionSecondMeter is transcription input, by the second of audio.
func TranscriptionSecondMeter(seconds float64, unitPrice float64) Meter {
	list := unitPrice
	return Meter{Meter: model.BillingMeterTranscriptionSecond, Unit: "second", Quantity: seconds, SupplierUnitPrice: unitPrice, ListUnitPrice: &list}
}

// VideoMeter is a generated video, by the piece. attrs says what the piece
// was (the seconds and the resolution) and what priced it.
func VideoMeter(unitPrice float64, attrs map[string]any) Meter {
	return Meter{Meter: model.BillingMeterVideo, Unit: "video", Quantity: 1, SupplierUnitPrice: unitPrice, Attrs: attrs}
}

func nonEmptyAttrs(attrs map[string]any) map[string]any {
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}

// TokenPricingInputs is the PricingInputs of a token-priced request: the
// cache pricing its cost was computed under, and the service tier's
// multiplier (1 when none). The list prices are not an input: the entry's
// pricing_detail already records them where a pricing rule applied.
func TokenPricingInputs(cache CachePricing, tierMult float64) *PricingInputs {
	return &PricingInputs{Cache: &cache, TierMult: tierMult}
}

// BuiltinToolFees lists what the executed builtin tools cost per call: one
// fee per tool type that has a price, in execution order. A type listed twice
// is charged once, which is how the settlement counts it.
func BuiltinToolFees(executed []string, prices map[string]float64) []ToolFee {
	var fees []ToolFee
	seen := map[string]bool{}
	for _, tool := range executed {
		if seen[tool] {
			continue
		}
		seen[tool] = true
		if p := prices[tool]; p > 0 {
			fees = append(fees, ToolFee{Type: tool, UnitPrice: p})
		}
	}
	return fees
}

// amountScale is the precision amounts are settled at: usage_logs.cost is
// decimal(16,8). An amount is rounded to this many decimals when it becomes a
// line, and the lines are made to add up at that precision.
const amountScale = 1e8

// maxBillingLines bounds the lines one event may have.
const maxBillingLines = 64

// component is one meter of a cost before it becomes a line.
type component struct {
	meter string
	unit  string
	// quantity is in tokens (perThousand) or in units.
	quantity    float64
	perThousand bool
	// price is the supplier's effective unit price — per 1000 tokens when
	// perThousand, else per unit.
	price float64
	// list is the supplier's unit price before any adjustment; nil when
	// there is none.
	list  *float64
	attrs map[string]any
}

func (c component) amount() float64 {
	if c.perThousand {
		return c.quantity * c.price / 1000
	}
	return c.quantity * c.price
}

// BuildBillingLines splits one usage row's cost into its lines: the supplier
// amounts add up to the row's Cost, the customer amounts to its BillableCost.
// No lines and true is an event that has none — nothing was consumed, or
// nothing was charged (a failed request). False means the lines could not be
// derived from the entry: the caller writes the row without them.
//
// log is the row as it is about to be written and entry the usage entry it
// was built from: the totals come from the row, the meters from the entry.
func BuildBillingLines(log *model.UsageLog, entry *UsageEntry) ([]*model.UsageBillingLine, bool) {
	if log == nil || log.EventID == nil || *log.EventID == "" || entry == nil {
		return nil, false
	}
	cost, billable := log.Cost, log.BillableCost
	mult := entry.PriceMultiplier
	if mult <= 0 {
		mult = 1
	}
	if !finite(cost) || cost < 0 || !finite(billable) || billable < 0 || !finite(mult) {
		return nil, false
	}

	comps, ok := billingComponents(entry)
	if !ok {
		return nil, false
	}
	// A meter nothing was consumed of is not written. What was consumed at
	// no charge is: its lines carry the quantities, at 0.
	kept := make([]component, 0, len(comps))
	for _, c := range comps {
		if c.quantity > 0 {
			kept = append(kept, c)
		}
	}

	// Settle in units of 1/amountScale, so that the lines add up to the row
	// exactly, not merely within floating-point error.
	supplier := make([]int64, len(kept))
	var sum int64
	for i, c := range kept {
		a := c.amount()
		if !finite(a) {
			return nil, false
		}
		supplier[i] = toUnits(a)
		sum += supplier[i]
	}
	total := toUnits(cost)
	diff := total - sum
	if diff != 0 {
		// Rounding explains a difference of up to half a unit per line; it
		// goes to the largest line. Anything beyond that the meters do not
		// explain, and becomes a line of its own.
		if abs64(diff) <= int64(len(kept))/2+1 {
			supplier[largest(supplier)] += diff
		} else {
			price := float64(diff) / amountScale
			kept = append(kept, component{meter: model.BillingMeterUnattributed, unit: "amount", quantity: 1, price: price})
			supplier = append(supplier, diff)
		}
	}
	if len(kept) == 0 {
		return nil, true // nothing consumed, nothing charged
	}
	if len(kept) > maxBillingLines {
		return nil, false
	}
	largestLine := largest(supplier)

	customer := make([]int64, len(kept))
	var sumCustomer int64
	for i := range kept {
		customer[i] = toUnits(float64(supplier[i]) / amountScale * mult)
		sumCustomer += customer[i]
	}
	// The customer amounts are the supplier amounts times one multiplier:
	// whatever rounding is left goes to the same line.
	customer[largestLine] += toUnits(billable) - sumCustomer

	rules := datatypes.JSON(nil)
	if carriesJSON(entry.PricingDetail) {
		rules = ledgerJSON(entry.PricingDetail)
	}
	lines := make([]*model.UsageBillingLine, 0, len(kept))
	for i, c := range kept {
		if !finite(c.price) || !finite(c.quantity) {
			return nil, false
		}
		line := &model.UsageBillingLine{
			EventID:           *log.EventID,
			LineNo:            int16(i + 1),
			CreatedAt:         log.CreatedAt,
			OrgID:             idOrZero(log.OrgID),
			APIKeyID:          idOrZero(log.APIKeyID),
			ModelUsed:         log.ModelUsed,
			Currency:          log.Currency,
			Meter:             c.meter,
			Unit:              c.unit,
			Quantity:          c.quantity,
			SupplierUnitPrice: c.price,
			ListUnitPrice:     c.list,
			CustomerUnitPrice: c.price * mult,
			SupplierAmount:    float64(supplier[i]) / amountScale,
			CustomerAmount:    float64(customer[i]) / amountScale,
		}
		if len(c.attrs) > 0 {
			if b, err := json.Marshal(c.attrs); err == nil {
				line.Attrs = ledgerJSON(datatypes.JSON(b))
			}
		}
		if c.perThousand {
			line.Rules = rules
		}
		lines = append(lines, line)
	}
	return lines, true
}

// billingComponents lists the meters of the entry's cost, in the order they
// become lines. False means an input is unusable.
func billingComponents(entry *UsageEntry) ([]component, bool) {
	var comps []component
	if len(entry.Meters) == 0 {
		comps = tokenComponents(entry)
		if in := entry.PricingInputs; in != nil {
			for _, fee := range in.Tools {
				price := fee.UnitPrice
				comps = append(comps, component{
					meter: model.BillingMeterBuiltinTool, unit: "call", quantity: 1,
					price: price, list: &price, attrs: map[string]any{"tool": fee.Type},
				})
			}
		}
	}
	for _, m := range entry.Meters {
		if m.Quantity == 0 {
			continue
		}
		if m.Quantity < 0 || m.Meter == "" || m.Unit == "" ||
			len([]rune(m.Meter)) > 32 || len([]rune(m.Unit)) > 16 || !finite(m.SupplierUnitPrice) || m.SupplierUnitPrice < 0 {
			return nil, false
		}
		comps = append(comps, component{
			meter: m.Meter, unit: m.Unit, quantity: m.Quantity,
			price: m.SupplierUnitPrice, list: m.ListUnitPrice, attrs: m.Attrs,
		})
	}
	return comps, true
}

// tokenComponents is the token meters of a request: input, cache read, cache
// write (5-minute and 1-hour) and output, each at the price the settlement
// charged it — the same cache factors as CachePricing.CostWithTTL, the same
// clamps on out-of-range upstream counts, times the service tier's
// multiplier. On a response-cache HIT every token price is scaled to the
// HIT's cost.
func tokenComponents(entry *UsageEntry) []component {
	var cache CachePricing
	tier := 1.0
	if in := entry.PricingInputs; in != nil {
		if in.Cache != nil {
			cache = *in.Cache
		}
		if in.TierMult > 0 {
			tier = in.TierMult
		}
	}
	listIn, listOut := listPricesOf(entry)
	inTok, cacheRead, cacheWrite, cacheWrite1h := clampCacheTokens(entry)

	// The factors of CachePricing.CostWithTTL: a read bills at the input
	// price less the read discount, a write at the input price plus the
	// write premium, a 1-hour write at its own (the plain premium when none
	// is set).
	read := 1 - cache.ReadDiscount
	write := 1 + cache.WritePremium
	premium1h := cache.WritePremium1h
	if premium1h == 0 && !cache.WritePremium1hSet {
		premium1h = cache.WritePremium
	}
	write1h := 1 + premium1h

	inPrice, outPrice := entry.InputPrice, entry.OutputPrice
	plain := inTok - cacheRead - cacheWrite
	estimated := map[string]any{}
	if entry.TokensEstimated {
		estimated["estimated"] = true
	}
	var outputAttrs map[string]any
	if entry.ReasoningTokens > 0 || entry.TokensEstimated {
		outputAttrs = map[string]any{}
		if entry.ReasoningTokens > 0 {
			outputAttrs["reasoning_tokens"] = entry.ReasoningTokens
		}
		if entry.TokensEstimated {
			outputAttrs["estimated"] = true
		}
	}
	comps := []component{
		{meter: model.BillingMeterInput, unit: "token", quantity: plain, perThousand: true, price: inPrice * tier, list: &listIn, attrs: tokenAttrs(estimated, entry.CacheHit)},
		{meter: model.BillingMeterCacheRead, unit: "token", quantity: cacheRead, perThousand: true, price: inPrice * read * tier, list: &listIn, attrs: tokenAttrs(estimated, entry.CacheHit)},
		{meter: model.BillingMeterCacheWrite, unit: "token", quantity: cacheWrite - cacheWrite1h, perThousand: true, price: inPrice * write * tier, list: &listIn, attrs: tokenAttrs(estimated, entry.CacheHit)},
		{meter: model.BillingMeterCacheWrite1h, unit: "token", quantity: cacheWrite1h, perThousand: true, price: inPrice * write1h * tier, list: &listIn, attrs: tokenAttrs(estimated, entry.CacheHit)},
		{meter: model.BillingMeterOutput, unit: "token", quantity: float64(max(entry.OutputTokens, 0)), perThousand: true, price: outPrice * tier, list: &listOut, attrs: withCacheHit(outputAttrs, entry.CacheHit)},
	}
	if !entry.CacheHit {
		return comps
	}
	// A HIT bills the cached token counts at the price snapshot times the
	// mapping's HIT multiplier: the cost is known, the multiplier is not on
	// the entry — scale the prices to the cost.
	var sum float64
	for _, c := range comps {
		sum += c.amount()
	}
	if sum > 0 {
		factor := entry.cost() / sum
		for i := range comps {
			comps[i].price *= factor
		}
	}
	return comps
}

// listPricesOf is the mapping's token prices before the pricing rules: said
// outright on the inputs where the row carries no pricing record
// (PricingInputs.ListIn), else as the entry's pricing_detail records them
// (pricing.Detail); the entry's own prices where there is no detail, which
// is the case when no rule applied.
func listPricesOf(entry *UsageEntry) (listIn, listOut float64) {
	listIn, listOut = entry.InputPrice, entry.OutputPrice
	if in := entry.PricingInputs; in != nil && in.ListIn != nil && in.ListOut != nil {
		// Said outright: the row has no pricing record to read it from.
		return *in.ListIn, *in.ListOut
	}
	if !carriesJSON(entry.PricingDetail) {
		return listIn, listOut
	}
	var detail struct {
		ListInputPrice  float64 `json:"list_input_price"`
		ListOutputPrice float64 `json:"list_output_price"`
	}
	if json.Unmarshal(entry.PricingDetail, &detail) != nil {
		return listIn, listOut
	}
	if detail.ListInputPrice > 0 {
		listIn = detail.ListInputPrice
	}
	if detail.ListOutputPrice > 0 {
		listOut = detail.ListOutputPrice
	}
	return listIn, listOut
}

// clampCacheTokens puts the upstream's cache counts in range the way
// CachePricing.CostWithTTL does: counts are never negative, reads and writes
// are disjoint subsets of the input, the 1-hour share is a subset of the
// writes.
func clampCacheTokens(entry *UsageEntry) (input, cacheRead, cacheWrite, cacheWrite1h float64) {
	in := max(entry.InputTokens, 0)
	read := min(max(entry.CacheReadTokens, 0), in)
	write := min(max(entry.CacheCreationTokens, 0), in-read)
	write1h := min(max(entry.CacheCreation1hTokens, 0), write)
	return float64(in), float64(read), float64(write), float64(write1h)
}

func tokenAttrs(estimated map[string]any, cacheHit bool) map[string]any {
	return withCacheHit(estimated, cacheHit)
}

func withCacheHit(attrs map[string]any, cacheHit bool) map[string]any {
	if !cacheHit {
		return attrs
	}
	out := make(map[string]any, len(attrs)+1)
	for k, v := range attrs {
		out[k] = v
	}
	out["cache_hit"] = true
	return out
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

func abs64(i int64) int64 {
	if i < 0 {
		return -i
	}
	return i
}

// toUnits rounds an amount to the ledger's precision, the way PostgreSQL
// stores it in usage_logs.cost (numeric(16,8)): the float's shortest decimal
// — the digits the driver sends — rounded half away from zero at the eighth
// decimal. Decided on the decimal digits, not on amount * 1e8: a product of
// floats sits a hair under or over the true one (1.5e-8 * 1e8 is
// 1.4999999999999998), and the lines have to add up to the stored total
// exactly, to the unit.
func toUnits(amount float64) int64 {
	if amount == 0 {
		return 0
	}
	negative := amount < 0
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(math.Abs(amount), 'f', -1, 64))
	if !ok {
		return int64(math.Round(amount * amountScale))
	}
	r.Mul(r, ledgerScale)
	// The whole units, rounded half up: a remainder of half a unit or more
	// rounds up (the amount is not negative here).
	num, den := r.Num(), r.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	rem.Lsh(rem, 1)
	if rem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return int64(math.Round(amount * amountScale))
	}
	units := q.Int64()
	if negative {
		units = -units
	}
	return units
}

// ledgerScale turns an amount into units of the ledger's precision: 1e8.
var ledgerScale = big.NewRat(1e8, 1)

// largest is the index of the biggest amount by absolute value; the first
// when there is none.
func largest(amounts []int64) int {
	idx := 0
	for i, a := range amounts {
		if abs64(a) > abs64(amounts[idx]) {
			idx = i
		}
	}
	return idx
}

func idOrZero(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}
