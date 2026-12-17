package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/redis/go-redis/v9"
)

// PricingEngine is the runtime half of the pricing rules: it caches a
// mapping's enabled rules, decides the volume tier from a Redis period
// counter and keeps that counter fed from the usage pipeline. The decisions
// themselves are pure (internal/pricing).
//
// Failure policy: pricing must never fail or slow a request. A rule load
// error is returned to the router, which logs it and quotes the list price;
// a lost counter is rebuilt from the usage ledger, and when that read fails
// too the tier is chosen by a volume of 0.
type PricingEngine struct {
	store  PricingRuleStore
	rdb    *redis.Client // nil = no volume counters: volume tiers read as 0 and nothing is counted
	ledger VolumeUsageSum
	now    func() time.Time
	ttl    time.Duration

	mu       sync.Mutex
	mappings map[int64]*pricedMapping // by provider_models.id
	byRoute  map[pricingRoute]int64   // (provider id, upstream model) → mapping id
	negLast  map[pricingRoute]time.Time
}

// PricingRuleStore is the database the engine reads. *repository.PricingRuleRepo.
type PricingRuleStore interface {
	EnabledRules(ctx context.Context, mappingID int64) ([]model.ModelPricingRule, error)
	Mapping(ctx context.Context, mappingID int64) (providerID int64, providerModel string, err error)
	FindMapping(ctx context.Context, providerID int64, providerModel string) (int64, error)
}

// VolumeUsageSum returns the tokens usage_logs holds for one "provider ×
// upstream model" since a point in time: the ledger a lost volume-tier
// counter is rebuilt from.
type VolumeUsageSum func(ctx context.Context, providerID int64, providerModel string, since time.Time) (int64, error)

type pricingRoute struct {
	providerID    int64
	providerModel string
}

// pricedMapping is one mapping's cached rule set plus the derived facts the
// request path needs without walking the rules again.
type pricedMapping struct {
	rules          []pricing.Rule
	providerID     int64
	providerModel  string
	hasVolume      bool
	volumePeriod   string
	volumeTimezone string
	expire         time.Time
}

// pricingCacheCap bounds the per-mapping cache the way the resolver's caches
// are bounded; on overflow everything is dropped and rebuilt on demand.
const pricingCacheCap = 8192

const pricingLoadTimeout = 2 * time.Second

func NewPricingEngine(store PricingRuleStore, rdb *redis.Client) *PricingEngine {
	return &PricingEngine{
		store:    store,
		rdb:      rdb,
		now:      time.Now,
		ttl:      30 * time.Second,
		mappings: make(map[int64]*pricedMapping),
		byRoute:  make(map[pricingRoute]int64),
		negLast:  make(map[pricingRoute]time.Time),
	}
}

// SetVolumeUsageSource installs the ledger read a lost counter is rebuilt
// from. Without it a lost counter restarts at 0.
func (e *PricingEngine) SetVolumeUsageSource(sum VolumeUsageSum) {
	e.ledger = sum
}

// SetTTL is for tests; the default mirrors the resolver's mapping cache.
func (e *PricingEngine) SetTTL(ttl time.Duration) {
	e.ttl = ttl
}

// SetClock is for tests.
func (e *PricingEngine) SetClock(now func() time.Time) {
	e.now = now
}

// Invalidate drops one mapping's cached rules (all of them when id is 0).
// Called by the admin API after a rule edit, on this instance only; other
// instances see the change when their TTL expires.
func (e *PricingEngine) Invalidate(mappingID int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if mappingID == 0 {
		e.mappings = make(map[int64]*pricedMapping)
		e.byRoute = make(map[pricingRoute]int64)
		e.negLast = make(map[pricingRoute]time.Time)
		return
	}
	delete(e.mappings, mappingID)
}

// PriceRoute implements router.RoutePricer: the pricing state of a route at
// request time. nil when the mapping has no enabled rule that applies.
func (e *PricingEngine) PriceRoute(ctx context.Context, mappingID int64, listIn, listOut float64, now time.Time) (*pricing.RoutePrice, error) {
	if e == nil || mappingID <= 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, pricingLoadTimeout)
	defer cancel()
	m, err := e.load(ctx, mappingID)
	if err != nil {
		return nil, err
	}
	if len(m.rules) == 0 {
		return nil, nil
	}
	var volume int64
	if m.hasVolume {
		volume = e.volumeOf(ctx, mappingID, m, now)
	}
	return pricing.NewRoutePrice(listIn, listOut, m.rules, now, volume), nil
}

func (e *PricingEngine) load(ctx context.Context, mappingID int64) (*pricedMapping, error) {
	e.mu.Lock()
	if m, ok := e.mappings[mappingID]; ok && e.now().Before(m.expire) {
		e.mu.Unlock()
		return m, nil
	}
	e.mu.Unlock()

	rules, err := e.store.EnabledRules(ctx, mappingID)
	if err != nil {
		return nil, fmt.Errorf("pricing rules of mapping %d: %w", mappingID, err)
	}
	providerID, providerModel, err := e.store.Mapping(ctx, mappingID)
	if err != nil {
		return nil, fmt.Errorf("pricing mapping %d: %w", mappingID, err)
	}
	m := &pricedMapping{providerID: providerID, providerModel: providerModel, expire: e.now().Add(e.ttl)}
	for i := range rules {
		if rules[i].Status != 1 {
			continue
		}
		r := pricing.FromModel(&rules[i])
		m.rules = append(m.rules, r)
		if r.Kind == pricing.KindVolumeTier && m.volumePeriod == "" {
			m.hasVolume = true
			m.volumePeriod, m.volumeTimezone = r.Period, r.TZ
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.mappings) >= pricingCacheCap {
		e.mappings = make(map[int64]*pricedMapping)
		e.byRoute = make(map[pricingRoute]int64)
		e.negLast = make(map[pricingRoute]time.Time)
	}
	e.mappings[mappingID] = m
	if providerID > 0 && providerModel != "" {
		e.byRoute[pricingRoute{providerID, providerModel}] = mappingID
	}
	return m, nil
}

// mappingOf resolves the mapping behind a usage row's (provider, upstream
// model). A miss is not cached permanently — the mapping may be created
// later — only remembered for one TTL so a foreign (provider, model) pair
// cannot turn every usage row into a DB query.
func (e *PricingEngine) mappingOf(ctx context.Context, providerID int64, providerModel string) (int64, bool) {
	route := pricingRoute{providerID, providerModel}
	e.mu.Lock()
	if id, ok := e.byRoute[route]; ok {
		e.mu.Unlock()
		return id, true
	}
	if t, ok := e.negLast[route]; ok && e.now().Before(t.Add(e.ttl)) {
		e.mu.Unlock()
		return 0, false
	}
	e.negLast[route] = e.now()
	e.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, pricingLoadTimeout)
	defer cancel()
	id, err := e.store.FindMapping(ctx, providerID, providerModel)
	if err != nil || id <= 0 {
		return 0, false
	}
	e.mu.Lock()
	e.byRoute[route] = id
	delete(e.negLast, route)
	e.mu.Unlock()
	return id, true
}

// Keys of the volume-tier counters:
//
//	pricing:vol:<mapping>:<period>               settled tokens, a plain counter
//	pricing:vol:<mapping>:<period>:settled:<req> exactly-once mark of one request
//
// Counting happens when the usage row is written (UsageService), so a WAL
// replay of an already-committed row hits the mark and does not count twice;
// a counter that has disappeared is left alone and rebuilt on the next read.
func (e *PricingEngine) volumeKey(mappingID int64, periodKey string) string {
	return fmt.Sprintf("pricing:vol:%d:%s", mappingID, periodKey)
}

func (e *PricingEngine) settledKey(mappingID int64, periodKey, reqID string) string {
	return fmt.Sprintf("pricing:vol:%d:%s:settled:%s", mappingID, periodKey, reqID)
}

// volumeTTL keeps a counter well past its period: a request that crosses a
// period boundary settles where it reserved, and the next period's first
// read must not meet a half-expired key.
func volumeTTL(period string) time.Duration {
	switch period {
	case pricing.PeriodDaily:
		return 72 * time.Hour
	case pricing.PeriodWeekly:
		return 10 * 24 * time.Hour
	default:
		return 35 * 24 * time.Hour
	}
}

var volumeReadScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if v then return tonumber(v) end
if ARGV[2] == '' then return -1 end
redis.call('SET', KEYS[1], ARGV[2], 'EX', tonumber(ARGV[1]))
return tonumber(ARGV[2])
`)

var volumeCountScript = redis.NewScript(`
if redis.call('SET', KEYS[2], 1, 'NX', 'EX', tonumber(ARGV[3])) == false then
	return 0
end
if redis.call('EXISTS', KEYS[1]) == 1 then
	redis.call('INCRBY', KEYS[1], tonumber(ARGV[1]))
	redis.call('EXPIRE', KEYS[1], tonumber(ARGV[2]))
end
return 1
`)

// volumeOf reads the period counter. A missing counter is seeded from the
// ledger (the request waits for that read once per period per mapping).
func (e *PricingEngine) volumeOf(ctx context.Context, mappingID int64, m *pricedMapping, now time.Time) int64 {
	if e.rdb == nil {
		return 0
	}
	periodKey, start, err := pricing.VolumePeriod(m.volumePeriod, m.volumeTimezone, now)
	if err != nil {
		return 0
	}
	keys := []string{e.volumeKey(mappingID, periodKey)}
	ttl := int(volumeTTL(m.volumePeriod).Seconds())
	val, err := volumeReadScript.Run(ctx, e.rdb, keys, ttl, "").Int64()
	if err == nil && val >= 0 {
		return val
	}
	seed := int64(0)
	if e.ledger != nil {
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		seed, err = e.ledger(lctx, m.providerID, m.providerModel, start)
		cancel()
		if err != nil {
			slog.Warn("pricing volume seed failed; tier chosen by volume 0",
				"mapping_id", mappingID, "provider_id", m.providerID, "error", err)
			seed = 0
		}
	}
	if _, err := volumeReadScript.Run(ctx, e.rdb, keys, ttl, seed).Result(); err != nil {
		slog.Warn("pricing volume seed write failed", "mapping_id", mappingID, "error", err)
	}
	return seed
}

// Count adds a settled request's tokens to its mapping's volume counter.
// Exactly-once per request id; a mapping without volume tiers costs one map
// lookup.
func (e *PricingEngine) Count(ctx context.Context, entry *UsageEntry) {
	if e == nil || e.rdb == nil || entry == nil || entry.ProviderID <= 0 || entry.ModelUsed == "" {
		return
	}
	tokens := int64(entry.InputTokens) + int64(entry.OutputTokens)
	reqID := entry.GinRequestID
	if reqID == "" {
		reqID = entry.EventID
	}
	if tokens <= 0 || reqID == "" {
		return
	}
	mappingID, ok := e.mappingOf(ctx, entry.ProviderID, entry.ModelUsed)
	if !ok {
		return
	}
	m, err := e.load(ctx, mappingID)
	if err != nil || !m.hasVolume {
		return
	}
	periodKey, _, err := pricing.VolumePeriod(m.volumePeriod, m.volumeTimezone, e.now())
	if err != nil {
		return
	}
	ttl := volumeTTL(m.volumePeriod)
	err = volumeCountScript.Run(ctx, e.rdb,
		[]string{e.volumeKey(mappingID, periodKey), e.settledKey(mappingID, periodKey, reqID)},
		tokens, int(ttl.Seconds()), int((7 * 24 * time.Hour).Seconds()),
	).Err()
	if err != nil {
		slog.Warn("pricing volume count failed", "mapping_id", mappingID, "error", err)
	}
}

// CurrentVolume is a mapping's volume so far this period — the number its
// volume tiers are chosen by, shown next to them by the admin API. A counter
// nobody has read yet is rebuilt from the ledger exactly as a request would
// rebuild it, so a mapping with usage never shows 0.
func (e *PricingEngine) CurrentVolume(ctx context.Context, mappingID int64) int64 {
	if e == nil || e.rdb == nil || mappingID <= 0 {
		return 0
	}
	m, err := e.load(ctx, mappingID)
	if err != nil || !m.hasVolume {
		return 0
	}
	return e.volumeOf(ctx, mappingID, m, e.now())
}
