package pricing

import (
	"errors"
	"testing"
	"time"
)

func fp(v float64) *float64 { return &v }
func str(v string) *string  { return &v }
func i64(v int64) *int64    { return &v }

func date(s string) *string { return &s }

// sh is 2026-12-16 (a Wednesday) 02:30 in Asia/Shanghai.
var sh = time.Date(2026, 12, 16, 2, 30, 0, 0, mustLoc("Asia/Shanghai"))

func mustLoc(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func TestWindowMatches(t *testing.T) {
	cases := []struct {
		name string
		rule Rule
		now  time.Time
		want bool
	}{
		{"same day inside", Rule{Days: 0, StartMin: 9 * 60, EndMin: 18 * 60, TZ: "Asia/Shanghai"}, sh.Add(10 * time.Hour), true},
		{"same day before start", Rule{Days: 0, StartMin: 9 * 60, EndMin: 18 * 60, TZ: "Asia/Shanghai"}, sh, false},
		{"end is exclusive", Rule{Days: 0, StartMin: 2 * 60, EndMin: 150, TZ: "Asia/Shanghai"}, sh, false},
		{"start is inclusive", Rule{Days: 0, StartMin: 150, EndMin: 3 * 60, TZ: "Asia/Shanghai"}, sh, true},
		{"all day", Rule{Days: 0, StartMin: 0, EndMin: 0, TZ: "Asia/Shanghai"}, sh, true},
		{"cross midnight on start day", Rule{Days: 1 << 2, StartMin: 22 * 60, EndMin: 6 * 60, TZ: "Asia/Shanghai"}, time.Date(2026, 12, 16, 23, 0, 0, 0, mustLoc("Asia/Shanghai")), true},
		{"cross midnight on the day after", Rule{Days: 1 << 1, StartMin: 22 * 60, EndMin: 6 * 60, TZ: "Asia/Shanghai"}, sh, true},
		{"cross midnight outside the days", Rule{Days: 1<<4 | 1<<5, StartMin: 22 * 60, EndMin: 6 * 60, TZ: "Asia/Shanghai"}, sh, false},
		{"weekday mask excludes", Rule{Days: 1<<0 | 1<<1, StartMin: 0, EndMin: 0, TZ: "Asia/Shanghai"}, sh, false},
		{"weekday mask includes", Rule{Days: 1 << 2, StartMin: 0, EndMin: 0, TZ: "Asia/Shanghai"}, sh, true},
		// 16:30 UTC on Tuesday is 00:30 Wednesday in Shanghai: the window is
		// judged on the local calendar, not the server's.
		{"timezone moves the day", Rule{Days: 1 << 2, StartMin: 0, EndMin: 60, TZ: "Asia/Shanghai"}, time.Date(2026, 12, 15, 16, 30, 0, 0, time.UTC), true},
		{"before effective_from", Rule{Days: 0, StartMin: 0, EndMin: 0, TZ: "Asia/Shanghai", From: date("2026-12-17")}, sh, false},
		{"after effective_to", Rule{Days: 0, StartMin: 0, EndMin: 0, TZ: "Asia/Shanghai", To: date("2026-12-15")}, sh, false},
		{"inside date range on both ends", Rule{Days: 0, StartMin: 0, EndMin: 0, TZ: "Asia/Shanghai", From: date("2026-12-16"), To: date("2026-12-16")}, sh, true},
		{"unknown timezone never matches", Rule{Days: 0, StartMin: 0, EndMin: 0, TZ: "Mars/Olympus"}, sh, false},
		{"empty timezone never matches", Rule{Days: 0, StartMin: 0, EndMin: 0}, sh, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rule
			if got := WindowMatches(&r, tc.now); got != tc.want {
				t.Fatalf("WindowMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRoutePriceComposition(t *testing.T) {
	night := Rule{ID: 1, Kind: KindTimeWindow, Name: "夜间", Days: 0, StartMin: 0, EndMin: 8 * 60, TZ: "Asia/Shanghai", MultIn: fp(0.5), MultOut: fp(0.25)}
	long := Rule{ID: 2, Kind: KindContextTier, Name: "长上下文", Min: 200_000, Max: -1, AbsIn: fp(6), AbsOut: fp(30)}
	volume := Rule{ID: 3, Kind: KindVolumeTier, Name: "月量大", Period: PeriodMonthly, TZ: "Asia/Shanghai", Min: 1_000_000, Max: -1, MultIn: fp(0.9), MultOut: fp(0.9)}

	// 02:30 Shanghai: inside the night window.
	p := NewRoutePrice(3, 15, []Rule{night, long, volume}, sh, 500_000)
	if p == nil {
		t.Fatal("expected a RoutePrice")
	}
	// Unknown prompt: context tier left out. 3×0.5 = 1.5, 15×0.25 = 3.75.
	in, out, hits := p.Price(0)
	if in != 1.5 || out != 3.75 || len(hits) != 1 || hits[0].RuleID != 1 {
		t.Fatalf("Price(0) = %v %v %v", in, out, hits)
	}
	// Short prompt: same, the context tier does not match.
	in, out, hits = p.Price(1_000)
	if in != 1.5 || out != 3.75 || len(hits) != 1 {
		t.Fatalf("Price(1000) = %v %v %v", in, out, hits)
	}
	// Long prompt: the tier's absolute prices replace the list prices, then
	// the night multipliers apply on top: 6×0.5 = 3, 30×0.25 = 7.5.
	in, out, hits = p.Price(200_000)
	if in != 3 || out != 7.5 || len(hits) != 2 || hits[0].RuleID != 2 || hits[0].InputTokens != 200_000 || hits[1].RuleID != 1 {
		t.Fatalf("Price(200000) = %v %v %v", in, out, hits)
	}
	// The routing-time estimate and the actual tokens disagree across the
	// tier edge: Price follows the tokens it is given.
	if a, _, _ := p.Price(199_999); a != 1.5 {
		t.Fatalf("Price(199999) in = %v, want 1.5", a)
	}

	// Volume in the discounted band: 3×0.9×0.5, 15×0.9×0.25.
	p = NewRoutePrice(3, 15, []Rule{night, long, volume}, sh, 2_000_000)
	in, out, hits = p.Price(10)
	if in != 1.35 || out != 3.375 || len(hits) != 2 || hits[0].RuleID != 3 || hits[0].Volume != 2_000_000 || hits[1].RuleID != 1 {
		t.Fatalf("volume Price = %v %v %v", in, out, hits)
	}
	// All three at once: the tier's absolute prices replace the LIST prices
	// and both multipliers still apply on top — 6×0.9×0.5, 30×0.9×0.25.
	in, out, hits = p.Price(200_000)
	if in != 2.7 || out != 6.75 || len(hits) != 3 || hits[0].RuleID != 3 || hits[1].RuleID != 2 || hits[2].RuleID != 1 {
		t.Fatalf("volume + tier + night Price = %v %v %v", in, out, hits)
	}

	// Outside the window, below the volume band, short prompt: list prices,
	// and the route still carries the context tiers for the settlement re-check.
	p = NewRoutePrice(3, 15, []Rule{night, long, volume}, sh.Add(12*time.Hour), 10)
	if in, out, hits = p.Price(10); in != 3 || out != 15 || len(hits) != 0 {
		t.Fatalf("list Price = %v %v %v", in, out, hits)
	}
	if in, _, _ = p.Price(250_000); in != 6 {
		t.Fatalf("tier without night = %v, want 6", in)
	}
}

func TestNewRoutePriceNilWhenNothingApplies(t *testing.T) {
	night := Rule{ID: 1, Kind: KindTimeWindow, Days: 0, StartMin: 22 * 60, EndMin: 6 * 60, TZ: "UTC", MultIn: fp(0.5), MultOut: fp(0.5)}
	if p := NewRoutePrice(1, 2, nil, sh, 0); p != nil {
		t.Fatal("no rules must yield nil")
	}
	if p := NewRoutePrice(1, 2, []Rule{night}, time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), 0); p != nil {
		t.Fatal("an unmatched window must yield nil")
	}
	// The UTC window 22:00–06:00 covers 02:30 UTC through its overflow part.
	if p := NewRoutePrice(1, 2, []Rule{night}, time.Date(2026, 12, 16, 2, 30, 0, 0, time.UTC), 0); p == nil {
		t.Fatal("expected the cross-midnight window to match")
	}
}

func TestTierBoundaries(t *testing.T) {
	low := Rule{ID: 1, Kind: KindContextTier, Min: 0, Max: 128_000, MultIn: fp(1)}
	high := Rule{ID: 2, Kind: KindContextTier, Min: 128_000, Max: -1, AbsIn: fp(2)}
	for _, tc := range []struct {
		tokens int
		want   int64
	}{
		{1, 1}, {127_999, 1}, {128_000, 2}, {5_000_000, 2},
	} {
		p := NewRoutePrice(1, 1, []Rule{high, low}, sh, 0)
		_, _, hits := p.Price(tc.tokens)
		if len(hits) != 1 || hits[0].RuleID != tc.want {
			t.Fatalf("tokens %d: hit %v, want rule %d", tc.tokens, hits, tc.want)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := Rule{Kind: KindTimeWindow, Days: 0, StartMin: 540, EndMin: 1080, TZ: "Asia/Shanghai", MultIn: fp(0.5), MultOut: fp(0.5)}
	if err := Validate(&ok); err != nil {
		t.Fatalf("valid window rejected: %v", err)
	}
	bad := []struct {
		name string
		rule Rule
		want error
	}{
		{"unknown kind", Rule{Kind: "mood", MultIn: fp(1)}, ErrKind},
		{"window without effect", Rule{Kind: KindTimeWindow, TZ: "UTC"}, ErrEffect},
		{"window with absolute price", Rule{Kind: KindTimeWindow, TZ: "UTC", AbsIn: fp(1)}, ErrWindowEffect},
		{"window with bad zone", Rule{Kind: KindTimeWindow, TZ: "Mars/Olympus", MultIn: fp(1)}, ErrTimezone},
		{"window minute out of range", Rule{Kind: KindTimeWindow, StartMin: 1440, TZ: "UTC", MultIn: fp(1)}, ErrWindow},
		{"window days out of range", Rule{Kind: KindTimeWindow, Days: 128, TZ: "UTC", MultIn: fp(1)}, ErrWindow},
		{"window dates reversed", Rule{Kind: KindTimeWindow, TZ: "UTC", From: date("2026-12-02"), To: date("2026-12-01"), MultIn: fp(1)}, ErrWindow},
		{"window bad date", Rule{Kind: KindTimeWindow, TZ: "UTC", From: date("2026/12/01"), MultIn: fp(1)}, ErrWindow},
		{"multiplier too small", Rule{Kind: KindContextTier, Min: 0, Max: -1, MultIn: fp(0.001)}, ErrMultiplier},
		{"multiplier too big", Rule{Kind: KindContextTier, Min: 0, Max: -1, MultIn: fp(100.5)}, ErrMultiplier},
		{"negative price", Rule{Kind: KindContextTier, Min: 0, Max: -1, AbsIn: fp(-1)}, ErrPrice},
		{"empty tier", Rule{Kind: KindContextTier, Min: 100, Max: 100, MultIn: fp(1)}, ErrTierRange},
		{"tier without effect", Rule{Kind: KindContextTier, Min: 0, Max: -1}, ErrEffect},
		{"context tier with period", Rule{Kind: KindContextTier, Period: PeriodDaily, Min: 0, Max: -1, MultIn: fp(1)}, ErrPeriod},
		{"volume without period", Rule{Kind: KindVolumeTier, Min: 0, Max: -1, MultIn: fp(1)}, ErrPeriod},
		{"volume with absolute price", Rule{Kind: KindVolumeTier, Period: PeriodDaily, TZ: "UTC", Min: 0, Max: -1, AbsIn: fp(1)}, ErrVolumeEffect},
		{"volume without zone", Rule{Kind: KindVolumeTier, Period: PeriodDaily, Min: 0, Max: -1, MultIn: fp(1)}, ErrTimezone},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.rule
			if err := Validate(&r); !errors.Is(err, tc.want) {
				t.Fatalf("Validate = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateSet(t *testing.T) {
	day := Rule{ID: 1, Kind: KindTimeWindow, Name: "白天", Days: 0, StartMin: 8 * 60, EndMin: 20 * 60, TZ: "Asia/Shanghai", MultIn: fp(1.2), MultOut: fp(1.2)}
	night := Rule{ID: 2, Kind: KindTimeWindow, Name: "夜间", Days: 0, StartMin: 20 * 60, EndMin: 8 * 60, TZ: "Asia/Shanghai", MultIn: fp(0.5), MultOut: fp(0.5)}
	if err := ValidateSet([]Rule{day, night}); err != nil {
		t.Fatalf("day + night must not overlap: %v", err)
	}
	overlap := Rule{ID: 3, Kind: KindTimeWindow, Name: "傍晚", Days: 0, StartMin: 19 * 60, EndMin: 21 * 60, TZ: "Asia/Shanghai", MultIn: fp(0.9), MultOut: fp(0.9)}
	if err := ValidateSet([]Rule{day, night, overlap}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("overlapping window accepted: %v", err)
	}
	// A cross-midnight window and an early-morning one overlap through the
	// overflow part even though no same-day range does.
	early := Rule{ID: 4, Kind: KindTimeWindow, Name: "清晨", Days: 1 << 2, StartMin: 4 * 60, EndMin: 7 * 60, TZ: "Asia/Shanghai", MultIn: fp(1), MultOut: fp(1)}
	late := Rule{ID: 5, Kind: KindTimeWindow, Name: "深夜", Days: 1 << 1, StartMin: 23 * 60, EndMin: 5 * 60, TZ: "Asia/Shanghai", MultIn: fp(1), MultOut: fp(1)}
	if err := ValidateSet([]Rule{early, late}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("cross-midnight overlap accepted: %v", err)
	}
	// Same weekly footprint, date ranges that never meet.
	promo := Rule{ID: 6, Kind: KindTimeWindow, Name: "促销", Days: 1 << 2, StartMin: 4 * 60, EndMin: 7 * 60, TZ: "Asia/Shanghai", From: date("2027-01-01"), To: date("2027-01-31"), MultIn: fp(1), MultOut: fp(1)}
	dated := early
	dated.To = date("2026-12-31")
	if err := ValidateSet([]Rule{dated, promo}); err != nil {
		t.Fatalf("disjoint date ranges rejected: %v", err)
	}
	other := Rule{ID: 7, Kind: KindTimeWindow, Days: 0, StartMin: 0, EndMin: 0, TZ: "UTC", MultIn: fp(1), MultOut: fp(1)}
	if err := ValidateSet([]Rule{day, other}); !errors.Is(err, ErrWindowMix) {
		t.Fatalf("mixed window timezones accepted: %v", err)
	}

	lowV := Rule{ID: 8, Kind: KindVolumeTier, Period: PeriodMonthly, TZ: "UTC", Min: 0, Max: 1000, MultIn: fp(1), MultOut: fp(1)}
	highV := Rule{ID: 9, Kind: KindVolumeTier, Period: PeriodMonthly, TZ: "UTC", Min: 1000, Max: -1, MultIn: fp(0.8), MultOut: fp(0.8)}
	if err := ValidateSet([]Rule{lowV, highV}); err != nil {
		t.Fatalf("adjacent volume tiers rejected: %v", err)
	}
	dupV := Rule{ID: 10, Kind: KindVolumeTier, Period: PeriodMonthly, TZ: "UTC", Min: 500, Max: -1, MultIn: fp(0.7), MultOut: fp(0.7)}
	if err := ValidateSet([]Rule{lowV, dupV}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("overlapping volume tiers accepted: %v", err)
	}
	weeklyV := Rule{ID: 11, Kind: KindVolumeTier, Period: PeriodWeekly, TZ: "UTC", Min: 0, Max: -1, MultIn: fp(0.7), MultOut: fp(0.7)}
	if err := ValidateSet([]Rule{lowV, weeklyV}); !errors.Is(err, ErrVolumeMix) {
		t.Fatalf("mixed volume periods accepted: %v", err)
	}
	otherZoneV := Rule{ID: 12, Kind: KindVolumeTier, Period: PeriodMonthly, TZ: "Asia/Tokyo", Min: 0, Max: -1, MultIn: fp(0.7), MultOut: fp(0.7)}
	if err := ValidateSet([]Rule{lowV, otherZoneV}); !errors.Is(err, ErrVolumeMix) {
		t.Fatalf("mixed volume timezones accepted: %v", err)
	}
	many := make([]Rule, MaxRulesPerMapping+1)
	for i := range many {
		many[i] = Rule{Kind: KindContextTier, Min: int64(i), Max: int64(i) + 1, MultIn: fp(1), MultOut: fp(1)}
	}
	if err := ValidateSet(many); !errors.Is(err, ErrTooMany) {
		t.Fatalf("too many rules accepted: %v", err)
	}
}

func TestVolumePeriod(t *testing.T) {
	// 2026-12-31 23:30 UTC is already 2027-01-01 in Shanghai.
	utcNewYearEve := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC)
	key, start, err := VolumePeriod(PeriodDaily, "Asia/Shanghai", utcNewYearEve)
	if err != nil || key != "2027-01-01" || !start.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, mustLoc("Asia/Shanghai"))) {
		t.Fatalf("daily = %q %v %v", key, start, err)
	}
	key, start, err = VolumePeriod(PeriodMonthly, "Asia/Shanghai", utcNewYearEve)
	if err != nil || key != "2027-01" || start.Day() != 1 || start.Month() != time.January {
		t.Fatalf("monthly = %q %v %v", key, start, err)
	}
	// Wednesday 2026-12-16 → ISO week 2026-W51, starting Monday 12-14.
	key, start, err = VolumePeriod(PeriodWeekly, "UTC", time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	if err != nil || key != "2026W51" || start.Weekday() != time.Monday || start.Day() != 14 {
		t.Fatalf("weekly = %q %v %v", key, start, err)
	}
	// Sunday belongs to the week that started the preceding Monday.
	key, _, _ = VolumePeriod(PeriodWeekly, "UTC", time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	if key != "2026W51" {
		t.Fatalf("sunday weekly = %q, want 2026W51", key)
	}
	if _, _, err := VolumePeriod("yearly", "UTC", utcNewYearEve); !errors.Is(err, ErrPeriod) {
		t.Fatalf("unknown period = %v", err)
	}
	if _, _, err := VolumePeriod(PeriodDaily, "", utcNewYearEve); !errors.Is(err, ErrTimezone) {
		t.Fatalf("empty zone = %v", err)
	}
}

func TestDetailAndSummarize(t *testing.T) {
	night := Rule{ID: 7, Kind: KindTimeWindow, Name: "夜间半价", Days: 0, StartMin: 0, EndMin: 8 * 60, TZ: "Asia/Shanghai", MultIn: fp(0.5), MultOut: fp(0.5)}
	p := NewRoutePrice(2, 4, []Rule{night}, sh, 0)
	d := p.Detail(100)
	if d.ListInputPrice != 2 || d.ListOutputPrice != 4 || d.InputPrice != 1 || d.OutputPrice != 2 || len(d.Hits) != 1 {
		t.Fatalf("Detail = %+v", d)
	}
	if s := Summarize(&night); s != "夜间半价" {
		t.Fatalf("Summarize = %q", s)
	}
	anon := night
	anon.Name = ""
	if s := Summarize(&anon); s != "Mo,Tu,We,Th,Fr,Sa,Su 00:00-08:00 in ×0.5 out ×0.5" {
		t.Fatalf("Summarize = %q", s)
	}
	tier := Rule{Kind: KindContextTier, Min: 128_000, Max: 256_000, AbsIn: fp(2), AbsOut: fp(8)}
	if s := Summarize(&tier); s != "≥128000–256000 tokens in 2/k out 8/k" {
		t.Fatalf("Summarize tier = %q", s)
	}
	if s := DaysLabel(1<<0 | 1<<1 | 1<<5); s != "Mo,Tu,Sa" {
		t.Fatalf("DaysLabel = %q", s)
	}
}

func TestCanonicalResetsUnusedFields(t *testing.T) {
	stale := Rule{Kind: KindTimeWindow, TZ: "UTC", StartMin: 60, EndMin: 120, MultIn: fp(0.5), MultOut: fp(0.5), Period: PeriodDaily, Min: 99, Max: 100, AbsIn: fp(9), AbsOut: fp(9)}
	c := Canonical(&stale)
	if c.Period != "" || c.Min != 0 || c.Max != -1 || c.AbsIn != nil || c.AbsOut != nil {
		t.Fatalf("Canonical left stale fields: %+v", c)
	}
	_ = i64(1)
	_ = str("")
}
