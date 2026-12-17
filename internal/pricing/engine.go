// Package pricing is the pure pricing-rule engine: no I/O and no clock of its
// own. The router builds a RoutePrice per request from the mapping's rules and
// quotes the effective unit prices on the route; the settlement sites then
// re-run Price with the ACTUAL input tokens. Both run the same composition, so
// the budget reservation, the budget settle and the usage ledger quote one
// price for a request.
//
// Composition (every step is optional and the steps commute):
//
//	effective = (context tier absolute price ?? mapping list price)
//	            × context tier multiplier × volume tier multiplier × time window multiplier
package pricing

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
)

// Rule kinds (see package doc).
const (
	KindTimeWindow  = model.PricingKindTimeWindow
	KindContextTier = model.PricingKindContextTier
	KindVolumeTier  = model.PricingKindVolumeTier

	PeriodDaily   = model.PricingPeriodDaily
	PeriodWeekly  = model.PricingPeriodWeekly
	PeriodMonthly = model.PricingPeriodMonthly
)

// Bounds of a multiplier. The lower bound keeps a rule from making a priced
// model free by accident; use a 0 list price for that.
const (
	MinMultiplier = 0.01
	MaxMultiplier = 100.0

	// MaxRulesPerMapping bounds the rule set of one mapping: every request
	// evaluates it on the routing path.
	MaxRulesPerMapping = 32
)

// Validation failures. The admin API maps them to error codes; wrap one with
// fmt.Errorf("%w: …", …) to add the field.
var (
	ErrKind         = errors.New("unknown rule kind")
	ErrEffect       = errors.New("rule changes nothing")
	ErrMultiplier   = errors.New("multiplier out of range")
	ErrPrice        = errors.New("negative price")
	ErrTierRange    = errors.New("invalid tier range")
	ErrWindow       = errors.New("invalid time window")
	ErrTimezone     = errors.New("invalid timezone")
	ErrPeriod       = errors.New("invalid period")
	ErrVolumeEffect = errors.New("volume tier takes multipliers only")
	ErrWindowEffect = errors.New("time window takes multipliers only")
	ErrTooMany      = errors.New("too many rules on one mapping")
	ErrOverlap      = errors.New("overlapping rules")
	ErrWindowMix    = errors.New("time windows of one mapping must share a timezone")
	ErrVolumeMix    = errors.New("volume tiers of one mapping must share a period and a timezone")
)

// Rule is the evaluation view of one stored rule.
type Rule struct {
	ID   int64
	Kind string
	Name string
	// time_window
	Days     int16
	StartMin int16
	EndMin   int16
	TZ       string
	From     *string // YYYY-MM-DD in TZ, inclusive
	To       *string
	// tiers: [Min, Max); Max < 0 = unbounded
	Period string
	Min    int64
	Max    int64
	// effect
	AbsIn   *float64
	AbsOut  *float64
	MultIn  *float64
	MultOut *float64
}

// FromModel converts the stored shape. Call it on enabled rules only.
func FromModel(m *model.ModelPricingRule) Rule {
	r := Rule{
		ID: m.ID, Kind: m.Kind, Name: m.Name,
		Days: m.DaysOfWeek, StartMin: m.StartMinute, EndMin: m.EndMinute, TZ: m.Timezone,
		From: model.DayOnly(m.EffectiveFrom), To: model.DayOnly(m.EffectiveTo),
		Period: m.Period, Min: m.MinTokens, Max: -1,
		AbsIn: m.InputPrice, AbsOut: m.OutputPrice, MultIn: m.InputMultiplier, MultOut: m.OutputMultiplier,
	}
	if m.MaxTokens != nil {
		r.Max = *m.MaxTokens
	}
	return r
}

// Hit is one rule that took effect, in the shape the ledger stores it.
type Hit struct {
	Kind             string   `json:"kind"`
	RuleID           int64    `json:"rule_id"`
	Name             string   `json:"name,omitempty"`
	InputPrice       *float64 `json:"input_price,omitempty"`
	OutputPrice      *float64 `json:"output_price,omitempty"`
	InputMultiplier  *float64 `json:"input_multiplier,omitempty"`
	OutputMultiplier *float64 `json:"output_multiplier,omitempty"`
	// Volume is the period cumulative the volume tier was chosen by;
	// InputTokens the (estimated or actual) prompt size the context tier was
	// chosen by.
	Volume      int64 `json:"volume,omitempty"`
	InputTokens int   `json:"input_tokens,omitempty"`
}

// Detail is the ledger record of one request's pricing: the list prices, the
// effective prices and the rules in between.
type Detail struct {
	ListInputPrice  float64 `json:"list_input_price"`
	ListOutputPrice float64 `json:"list_output_price"`
	InputPrice      float64 `json:"input_price"`
	OutputPrice     float64 `json:"output_price"`
	Hits            []Hit   `json:"hits"`
}

// RoutePrice is the pricing state of one routed request. Built once at routing
// time (the time window and the volume tier are decided there and stay fixed
// for the request); the context tier is re-evaluated by every Price call.
type RoutePrice struct {
	ListIn  float64
	ListOut float64
	// Volume / time multipliers, 1 when the rule leaves a component alone.
	VolumeIn     float64
	VolumeOut    float64
	TimeIn       float64
	TimeOut      float64
	VolumeHit    *Hit
	TimeHit      *Hit
	ContextTiers []Rule
}

// NewRoutePrice decides the time window and the volume tier for now and
// collects the context tiers. Returns nil when nothing applies to the mapping
// — the common case, so routes carry no pricing state at all.
func NewRoutePrice(listIn, listOut float64, rules []Rule, now time.Time, volume int64) *RoutePrice {
	p := &RoutePrice{ListIn: listIn, ListOut: listOut, VolumeIn: 1, VolumeOut: 1, TimeIn: 1, TimeOut: 1}
	applies := false
	for i := range rules {
		r := &rules[i]
		switch r.Kind {
		case KindTimeWindow:
			if p.TimeHit == nil && WindowMatches(r, now) {
				p.TimeIn, p.TimeOut = multiplier(r.MultIn), multiplier(r.MultOut)
				p.TimeHit = &Hit{Kind: r.Kind, RuleID: r.ID, Name: r.Name, InputMultiplier: r.MultIn, OutputMultiplier: r.MultOut}
				applies = true
			}
		case KindVolumeTier:
			if p.VolumeHit == nil && tierMatches(r, volume) {
				p.VolumeIn, p.VolumeOut = multiplier(r.MultIn), multiplier(r.MultOut)
				p.VolumeHit = &Hit{Kind: r.Kind, RuleID: r.ID, Name: r.Name, InputMultiplier: r.MultIn, OutputMultiplier: r.MultOut, Volume: volume}
				applies = true
			}
		case KindContextTier:
			p.ContextTiers = append(p.ContextTiers, *r)
			applies = true
		}
	}
	if !applies {
		return nil
	}
	sort.SliceStable(p.ContextTiers, func(i, j int) bool { return p.ContextTiers[i].Min < p.ContextTiers[j].Min })
	return p
}

// Price returns the effective unit prices (per 1K tokens) for a prompt of
// inputTokens. inputTokens 0 means unknown: the context tier is left out.
// The order is the documented composition: a tier's absolute price replaces
// the LIST price, and the volume and time multipliers apply on top of it.
func (p *RoutePrice) Price(inputTokens int) (in, out float64, hits []Hit) {
	in, out = p.ListIn, p.ListOut
	var tierHit *Hit
	if inputTokens > 0 {
		for i := range p.ContextTiers {
			r := &p.ContextTiers[i]
			if !tierMatches(r, int64(inputTokens)) {
				continue
			}
			in, out = applyEffect(r, in, out)
			tierHit = &Hit{Kind: r.Kind, RuleID: r.ID, Name: r.Name, InputPrice: r.AbsIn, OutputPrice: r.AbsOut, InputMultiplier: r.MultIn, OutputMultiplier: r.MultOut, InputTokens: inputTokens}
			break
		}
	}
	if p.VolumeHit != nil {
		in *= p.VolumeIn
		out *= p.VolumeOut
		hits = append(hits, *p.VolumeHit)
	}
	if tierHit != nil {
		hits = append(hits, *tierHit)
	}
	if p.TimeHit != nil {
		in *= p.TimeIn
		out *= p.TimeOut
		hits = append(hits, *p.TimeHit)
	}
	return in, out, hits
}

// Detail is Price plus the ledger record of how the prices came out.
func (p *RoutePrice) Detail(inputTokens int) Detail {
	in, out, hits := p.Price(inputTokens)
	return Detail{ListInputPrice: p.ListIn, ListOutputPrice: p.ListOut, InputPrice: in, OutputPrice: out, Hits: hits}
}

func applyEffect(r *Rule, in, out float64) (float64, float64) {
	if r.AbsIn != nil {
		in = *r.AbsIn
	}
	if r.AbsOut != nil {
		out = *r.AbsOut
	}
	return in * multiplier(r.MultIn), out * multiplier(r.MultOut)
}

func multiplier(m *float64) float64 {
	if m == nil {
		return 1
	}
	return *m
}

func tierMatches(r *Rule, value int64) bool {
	if value < r.Min {
		return false
	}
	return r.Max < 0 || value < r.Max
}

// WindowMatches reports whether now falls in the rule's window: weekday mask,
// [StartMin, EndMin) minute of the day (equal = all day; end < start = across
// midnight with Days marking the start day) and the effective date range, all
// in the rule's timezone. An unusable timezone never matches: a corrupt zone
// degrades to the list price, never to a wrong discount.
func WindowMatches(r *Rule, now time.Time) bool {
	loc, ok := Location(r.TZ)
	if !ok {
		return false
	}
	local := now.In(loc)
	if r.From != nil || r.To != nil {
		day := local.Format("2006-01-02")
		if r.From != nil && day < *r.From {
			return false
		}
		if r.To != nil && day > *r.To {
			return false
		}
	}
	iso := isoWeekday(local.Weekday())
	min := int16(local.Hour()*60 + local.Minute())
	if !daySet(r.Days, iso) {
		// Overflow part of a cross-midnight window: the early hours of the
		// day AFTER its start day.
		return r.StartMin > r.EndMin && daySet(r.Days, prevISODay(iso)) && min < r.EndMin
	}
	switch {
	case r.StartMin == r.EndMin:
		return true
	case r.StartMin < r.EndMin:
		return min >= r.StartMin && min < r.EndMin
	default:
		return min >= r.StartMin || min < r.EndMin
	}
}

// daySet: days 0 = every day, else the ISO weekday bit (Mon = 1 << 0 … Sun = 1 << 6).
func daySet(days int16, iso int16) bool {
	return days == 0 || days&(1<<(iso-1)) != 0
}

func isoWeekday(d time.Weekday) int16 {
	if d == time.Sunday {
		return 7
	}
	return int16(d)
}

func prevISODay(iso int16) int16 {
	if iso == 1 {
		return 7
	}
	return iso - 1
}

// VolumePeriod returns the counter key and the start of the accumulation
// period that contains now, on the calendar of tz.
func VolumePeriod(period, tz string, now time.Time) (key string, start time.Time, err error) {
	loc, ok := Location(tz)
	if !ok {
		return "", time.Time{}, fmt.Errorf("%w: %q", ErrTimezone, tz)
	}
	local := now.In(loc)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	switch period {
	case PeriodDaily:
		return local.Format("2006-01-02"), midnight, nil
	case PeriodWeekly:
		iso := isoWeekday(local.Weekday())
		monday := midnight.AddDate(0, 0, -int(iso)+1)
		y, w := monday.ISOWeek()
		return fmt.Sprintf("%dW%02d", y, w), monday, nil
	case PeriodMonthly:
		return local.Format("2006-01"), time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc), nil
	}
	return "", time.Time{}, fmt.Errorf("%w: %q", ErrPeriod, period)
}

// Location loads an IANA zone (memoized, failures included so a bad stored
// zone cannot hammer the tz database per request). ok is false for an empty
// or unknown zone.
func Location(name string) (*time.Location, bool) {
	v, ok := locations.Load(name)
	if !ok {
		loc, err := time.LoadLocation(name)
		// An empty name loads UTC; for a rule that is "no zone chosen", not
		// a silent default.
		e := locEntry{loc: loc, ok: err == nil && name != ""}
		locations.Store(name, e)
		v = e
	}
	e := v.(locEntry)
	return e.loc, e.ok
}

var locations sync.Map // string -> locEntry

type locEntry struct {
	loc *time.Location
	ok  bool
}

// Validate checks one rule's own fields. nil-pointers are left nil by the
// caller for "not set"; the kind decides which fields are read.
func Validate(r *Rule) error {
	switch r.Kind {
	case KindTimeWindow:
		return validateTimeWindow(r)
	case KindContextTier:
		if r.Period != "" {
			return fmt.Errorf("%w: context tier has no period", ErrPeriod)
		}
		return validateTier(r, true)
	case KindVolumeTier:
		if r.Period != PeriodDaily && r.Period != PeriodWeekly && r.Period != PeriodMonthly {
			return fmt.Errorf("%w: %q", ErrPeriod, r.Period)
		}
		if err := validateTier(r, false); err != nil {
			return err
		}
		if _, _, err := VolumePeriod(r.Period, r.TZ, time.Unix(0, 0)); err != nil {
			return fmt.Errorf("%w: %q", ErrTimezone, r.TZ)
		}
		return nil
	}
	return fmt.Errorf("%w: %q", ErrKind, r.Kind)
}

func validateTimeWindow(r *Rule) error {
	if r.Days < 0 || r.Days > 127 {
		return fmt.Errorf("%w: days_of_week %d", ErrWindow, r.Days)
	}
	if r.StartMin < 0 || r.StartMin > 1439 || r.EndMin < 0 || r.EndMin > 1439 {
		return fmt.Errorf("%w: minutes must be 0–1439", ErrWindow)
	}
	if _, ok := Location(r.TZ); !ok {
		return fmt.Errorf("%w: %q", ErrTimezone, r.TZ)
	}
	for _, d := range []*string{r.From, r.To} {
		if d != nil {
			if _, err := time.Parse("2006-01-02", *d); err != nil {
				return fmt.Errorf("%w: date %q", ErrWindow, *d)
			}
		}
	}
	if r.From != nil && r.To != nil && *r.To < *r.From {
		return fmt.Errorf("%w: effective_to precedes effective_from", ErrWindow)
	}
	if r.AbsIn != nil || r.AbsOut != nil {
		return ErrWindowEffect
	}
	return validateEffect(r)
}

// validateTier checks the range and the effect; allowsAbs says whether the
// tier kind may carry absolute prices.
func validateTier(r *Rule, allowsAbs bool) error {
	if r.Max >= 0 && r.Max <= r.Min {
		return fmt.Errorf("%w: [%d, %d)", ErrTierRange, r.Min, r.Max)
	}
	if r.Min < 0 {
		return fmt.Errorf("%w: negative min_tokens", ErrTierRange)
	}
	if !allowsAbs && (r.AbsIn != nil || r.AbsOut != nil) {
		return ErrVolumeEffect
	}
	return validateEffect(r)
}

func validateEffect(r *Rule) error {
	for _, p := range []*float64{r.AbsIn, r.AbsOut} {
		if p != nil && *p < 0 {
			return ErrPrice
		}
	}
	for _, m := range []*float64{r.MultIn, r.MultOut} {
		if m != nil && (*m < MinMultiplier || *m > MaxMultiplier) {
			return fmt.Errorf("%w: %g (allowed %g–%g)", ErrMultiplier, *m, MinMultiplier, MaxMultiplier)
		}
	}
	if r.AbsIn == nil && r.AbsOut == nil && r.MultIn == nil && r.MultOut == nil {
		return ErrEffect
	}
	return nil
}

// ValidateSet checks every rule and the set as a whole: within one mapping
// two time windows must not overlap (they would both claim a request), the
// tiers of one kind must not overlap, and the rules of one kind must share
// the timezone their comparisons are done in.
func ValidateSet(rules []Rule) error {
	if len(rules) > MaxRulesPerMapping {
		return fmt.Errorf("%w: %d (max %d)", ErrTooMany, len(rules), MaxRulesPerMapping)
	}
	windows, contexts, volumes := make([]Rule, 0), make([]Rule, 0), make([]Rule, 0)
	for i := range rules {
		r := rules[i]
		if err := Validate(&r); err != nil {
			return fmt.Errorf("rule %q (%s): %w", r.Name, r.Kind, err)
		}
		switch r.Kind {
		case KindTimeWindow:
			windows = append(windows, r)
		case KindContextTier:
			contexts = append(contexts, r)
		case KindVolumeTier:
			volumes = append(volumes, r)
		}
	}
	for i := 1; i < len(windows); i++ {
		if windows[i].TZ != windows[0].TZ {
			return ErrWindowMix
		}
	}
	for i := 1; i < len(volumes); i++ {
		if volumes[i].TZ != volumes[0].TZ || volumes[i].Period != volumes[0].Period {
			return ErrVolumeMix
		}
	}
	for i := range windows {
		for j := i + 1; j < len(windows); j++ {
			if windowsOverlap(windows[i], windows[j]) {
				return fmt.Errorf("%w: time windows %q and %q", ErrOverlap, windows[i].Name, windows[j].Name)
			}
		}
	}
	if err := tiersOverlap(contexts); err != nil {
		return fmt.Errorf("%w: context tiers %q and %q", ErrOverlap, err.(*overlapError).a, err.(*overlapError).b)
	}
	if err := tiersOverlap(volumes); err != nil {
		return fmt.Errorf("%w: volume tiers %q and %q", ErrOverlap, err.(*overlapError).a, err.(*overlapError).b)
	}
	return nil
}

type overlapError struct{ a, b string }

func (e *overlapError) Error() string { return "overlap" }

func tiersOverlap(tiers []Rule) error {
	if len(tiers) < 2 {
		return nil
	}
	sorted := make([]Rule, len(tiers))
	copy(sorted, tiers)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Min < sorted[j].Min })
	for i := 1; i < len(sorted); i++ {
		prev, cur := sorted[i-1], sorted[i]
		if prev.Max < 0 || cur.Min < prev.Max {
			return &overlapError{a: prev.Name, b: cur.Name}
		}
	}
	return nil
}

// daySpan is one window's footprint on one ISO weekday: [start, end) minute
// of that day. A cross-midnight window leaves two spans, on adjacent days.
type daySpan struct {
	day        int16
	start, end int16
}

func spans(r Rule) []daySpan {
	out := make([]daySpan, 0, 14)
	for iso := int16(1); iso <= 7; iso++ {
		if !daySet(r.Days, iso) {
			continue
		}
		switch {
		case r.StartMin == r.EndMin:
			out = append(out, daySpan{iso, 0, 1440})
		case r.StartMin < r.EndMin:
			out = append(out, daySpan{iso, r.StartMin, r.EndMin})
		default:
			out = append(out, daySpan{iso, r.StartMin, 1440}, daySpan{iso%7 + 1, 0, r.EndMin})
		}
	}
	return out
}

// windowsOverlap compares two windows of the SAME timezone (ValidateSet
// enforces that), so weekday + minute is a common frame. Windows whose
// effective date ranges do not intersect never meet.
func windowsOverlap(a, b Rule) bool {
	if a.To != nil && b.From != nil && *a.To < *b.From {
		return false
	}
	if b.To != nil && a.From != nil && *b.To < *a.From {
		return false
	}
	for _, sa := range spans(a) {
		for _, sb := range spans(b) {
			if sa.day == sb.day && sa.start < sb.end && sb.start < sa.end {
				return true
			}
		}
	}
	return false
}

// Canonical returns the stored fields of r with everything the kind does not
// read reset, so two rules with the same effect compare equal regardless of
// what a stale form left in the other columns.
func Canonical(r *Rule) Rule {
	out := *r
	switch r.Kind {
	case KindTimeWindow:
		out.Period, out.Min, out.Max = "", 0, -1
		out.AbsIn, out.AbsOut = nil, nil
	case KindContextTier:
		out.Days, out.StartMin, out.EndMin, out.TZ, out.From, out.To = 0, 0, 0, "", nil, nil
		out.Period = ""
	case KindVolumeTier:
		out.Days, out.StartMin, out.EndMin, out.From, out.To = 0, 0, 0, nil, nil
		out.AbsIn, out.AbsOut = nil, nil
	}
	if out.Max < 0 {
		out.Max = -1
	}
	return out
}

// Summarize renders a rule for audit lines and lists, e.g. "夜间半价".
func Summarize(r *Rule) string {
	if name := strings.TrimSpace(r.Name); name != "" {
		return name
	}
	switch r.Kind {
	case KindTimeWindow:
		return fmt.Sprintf("%s %02d:%02d-%02d:%02d %s", DaysLabel(r.Days), r.StartMin/60, r.StartMin%60, r.EndMin/60, r.EndMin%60, effectLabel(r))
	case KindContextTier:
		return fmt.Sprintf("≥%s tokens %s", tokenLabel(r.Min, r.Max), effectLabel(r))
	case KindVolumeTier:
		return fmt.Sprintf("%s ≥%s tokens %s", r.Period, tokenLabel(r.Min, r.Max), effectLabel(r))
	}
	return r.Kind
}

func effectLabel(r *Rule) string {
	parts := make([]string, 0, 4)
	if r.AbsIn != nil {
		parts = append(parts, fmt.Sprintf("in %g/k", *r.AbsIn))
	}
	if r.AbsOut != nil {
		parts = append(parts, fmt.Sprintf("out %g/k", *r.AbsOut))
	}
	if r.MultIn != nil {
		parts = append(parts, fmt.Sprintf("in ×%g", *r.MultIn))
	}
	if r.MultOut != nil {
		parts = append(parts, fmt.Sprintf("out ×%g", *r.MultOut))
	}
	return strings.Join(parts, " ")
}

func tokenLabel(min, max int64) string {
	if max < 0 {
		return fmt.Sprintf("%d", min)
	}
	return fmt.Sprintf("%d–%d", min, max)
}

var isoDayNames = [8]string{"", "Mo", "Tu", "We", "Th", "Fr", "Sa", "Su"}

// DaysLabel renders the weekday mask as "Mo-Fr,Sa"; 0 = every day.
func DaysLabel(days int16) string {
	var b strings.Builder
	for iso := int16(1); iso <= 7; iso++ {
		if !daySet(days, iso) {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(isoDayNames[iso])
	}
	return b.String()
}

type inputEstimateKey struct{}

// WithInputEstimate carries the request's estimated prompt size to the
// router, which uses it to pick the context tier before the upstream has
// counted anything. The settlement re-runs the tier with the actual tokens
// (router.RouteResult.Reprice).
func WithInputEstimate(ctx context.Context, tokens int) context.Context {
	if tokens <= 0 {
		return ctx
	}
	return context.WithValue(ctx, inputEstimateKey{}, tokens)
}

// InputEstimate reads the estimate back; 0 = unknown, and the context tier
// is left out until settlement.
func InputEstimate(ctx context.Context) int {
	if v, ok := ctx.Value(inputEstimateKey{}).(int); ok {
		return v
	}
	return 0
}
