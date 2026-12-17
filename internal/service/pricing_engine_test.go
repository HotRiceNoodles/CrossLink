package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pricing"
	"github.com/crosslink/internal/repository"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeRuleStore struct {
	mu sync.Mutex
	// rules by mapping id
	rules map[int64][]model.ModelPricingRule
	// identity by mapping id: provider id and upstream model name
	identity               map[int64]mapIdent
	enabled, mapping, find int
}

type mapIdent struct {
	providerID    int64
	providerModel string
}

func (s *fakeRuleStore) EnabledRules(_ context.Context, mappingID int64) ([]model.ModelPricingRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enabled++
	return s.rules[mappingID], nil
}

func (s *fakeRuleStore) Mapping(_ context.Context, mappingID int64) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mapping++
	if id, ok := s.identity[mappingID]; ok {
		return id.providerID, id.providerModel, nil
	}
	return 0, "", nil
}

func (s *fakeRuleStore) FindMapping(_ context.Context, providerID int64, providerModel string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.find++
	for id, v := range s.identity {
		if v.providerID == providerID && v.providerModel == providerModel {
			return id, nil
		}
	}
	return 0, nil
}

func engineFp(v float64) *float64 { return &v }

var (
	// 00:00–12:00 UTC every day, half price on both components.
	engineMorning = model.ModelPricingRule{ID: 1, Kind: pricing.KindTimeWindow, Name: "上午", DaysOfWeek: 0, StartMinute: 0, EndMinute: 720, Timezone: "UTC", InputMultiplier: engineFp(0.5), OutputMultiplier: engineFp(0.5), Status: 1}
	// from 1000 tokens a month, 20% off
	engineVolume = model.ModelPricingRule{ID: 2, Kind: pricing.KindVolumeTier, Name: "月量大", Period: pricing.PeriodMonthly, Timezone: "UTC", MinTokens: 1000, InputMultiplier: engineFp(0.8), OutputMultiplier: engineFp(0.8), Status: 1}
)

// engineNow is 2026-12-16 02:00 UTC: inside the morning window, mid-month.
// The tests hand it to PriceRoute as the request time; engineClock pins the
// engine's own clock (cache expiry, period keys) to the same instant.
var engineNow = time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)

func engineClock(t *testing.T, e *PricingEngine) {
	t.Helper()
	e.SetClock(func() time.Time { return engineNow })
}

func TestPricingEngine_CachesRulesPerMapping(t *testing.T) {
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineMorning}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, nil)
	engineClock(t, e)
	ctx := context.Background()

	rp, err := e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	require.NotNil(t, rp)
	in, out, hits := rp.Price(0)
	assert.InDelta(t, 1.5, in, 1e-9)
	assert.InDelta(t, 7.5, out, 1e-9)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(1), hits[0].RuleID)

	// A second request is served from the cache; the period counter is not
	// involved (no volume tier) and nothing is counted without Redis.
	_, err = e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Equal(t, 1, store.enabled, "rules read once")
	assert.Equal(t, 1, store.mapping, "identity read once")

	e.Invalidate(7)
	_, err = e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Equal(t, 2, store.enabled, "invalidation forces a reload")

	// A mapping without rules prices nothing, and is remembered as such.
	rp, err = e.PriceRoute(ctx, 8, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Nil(t, rp)
	_, _ = e.PriceRoute(ctx, 8, 3, 15, engineNow)
	assert.Equal(t, 3, store.enabled, "the empty rule set is cached too")
}

func TestPricingEngine_ExpiredCacheReloads(t *testing.T) {
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineMorning}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, nil)
	base := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	current := base
	e.SetClock(func() time.Time { return current })
	e.SetTTL(time.Minute)
	_, err := e.PriceRoute(context.Background(), 7, 3, 15, current)
	require.NoError(t, err)
	current = base.Add(2 * time.Minute)
	_, err = e.PriceRoute(context.Background(), 7, 3, 15, current)
	require.NoError(t, err)
	assert.Equal(t, 2, store.enabled)
}

func TestPricingEngine_StoreFailureIsReportedNotHidden(t *testing.T) {
	e := NewPricingEngine(failingStore{}, nil)
	rp, err := e.PriceRoute(context.Background(), 7, 3, 15, engineNow)
	require.Error(t, err, "the router logs it and quotes the list price")
	assert.Nil(t, rp)
}

type failingStore struct{}

func (failingStore) EnabledRules(context.Context, int64) ([]model.ModelPricingRule, error) {
	return nil, errors.New("db down")
}
func (failingStore) Mapping(context.Context, int64) (int64, string, error) { return 0, "", nil }
func (failingStore) FindMapping(context.Context, int64, string) (int64, error) {
	return 0, nil
}

func TestPricingEngine_VolumeCounterSeededFromLedger(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineVolume}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	var ledgerSum int64 = 500
	ledgerCalls := 0
	e := NewPricingEngine(store, rdb)
	engineClock(t, e)
	e.SetVolumeUsageSource(func(_ context.Context, providerID int64, providerModel string, since time.Time) (int64, error) {
		ledgerCalls++
		assert.Equal(t, int64(3), providerID)
		assert.Equal(t, "up-m", providerModel)
		assert.True(t, since.Before(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)), "the period start of 2026-12")
		return ledgerSum, nil
	})
	ctx := context.Background()

	// No counter yet: the ledger seeds it, below the tier — nothing applies,
	// so the route keeps its list prices and carries no pricing state.
	rp, err := e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Nil(t, rp, "below the tier nothing applies")
	assert.Equal(t, 1, ledgerCalls)

	// The counter exists now: the ledger is not read again.
	rp, err = e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Nil(t, rp)
	assert.Equal(t, 1, ledgerCalls)
	assert.EqualValues(t, 500, e.CurrentVolume(ctx, 7))

	// Counting moves the counter; a replay of the same request does not.
	reqA := &UsageEntry{GinRequestID: "req-a", ProviderID: 3, ModelUsed: "up-m", InputTokens: 400, OutputTokens: 200}
	e.Count(ctx, reqA)
	e.Count(ctx, reqA)
	e.Count(ctx, &UsageEntry{GinRequestID: "req-b", ProviderID: 3, ModelUsed: "up-m", InputTokens: 100, OutputTokens: 100})
	assert.EqualValues(t, 1300, e.CurrentVolume(ctx, 7), "500 + 600 + 200")
	assert.Equal(t, 0, store.find, "the identity read of the rule load already indexed the route")

	// Past the tier: 20% off, and the hit records the volume it was chosen by.
	rp, err = e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	require.NotNil(t, rp)
	in, _, hits := rp.Price(0)
	assert.InDelta(t, 2.4, in, 1e-9)
	require.Len(t, hits, 1)
	assert.EqualValues(t, 1300, hits[0].Volume)
}

func TestPricingEngine_VolumeWithoutLedgerSeedsZero(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineVolume}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, rdb)
	engineClock(t, e)
	for i := 0; i < 2; i++ {
		rp, err := e.PriceRoute(context.Background(), 7, 3, 15, engineNow)
		require.NoError(t, err)
		assert.Nil(t, rp, "a counter seeded with 0 is below the tier")
	}
	assert.Equal(t, 1, store.enabled)
	assert.EqualValues(t, 0, e.CurrentVolume(context.Background(), 7))
}

func TestPricingEngine_CurrentVolumeSeedsFromLedger(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineVolume}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, rdb)
	engineClock(t, e)
	ledgerCalls := 0
	e.SetVolumeUsageSource(func(context.Context, int64, string, time.Time) (int64, error) {
		ledgerCalls++
		return 1200, nil
	})
	ctx := context.Background()

	// The rule list reads a mapping nobody has requested yet: the ledger's
	// number, not 0, for a mapping that has usage.
	assert.EqualValues(t, 1200, e.CurrentVolume(ctx, 7))
	assert.Equal(t, 1, ledgerCalls)

	// The request that follows finds the counter the read seeded.
	_, err := e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Equal(t, 1, ledgerCalls, "the ledger is not read again")
	assert.EqualValues(t, 1200, e.CurrentVolume(ctx, 7))
}

func TestPricingEngine_CountSkipsMappingsWithoutVolumeTiers(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineMorning}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, rdb)
	engineClock(t, e)
	e.Count(context.Background(), &UsageEntry{GinRequestID: "req-a", ProviderID: 3, ModelUsed: "up-m", InputTokens: 10, OutputTokens: 10})
	assert.Empty(t, mr.Keys(), "a time-window rule needs no counter")

	// Rows that cannot be attributed, or carry nothing, are ignored.
	e.Count(context.Background(), &UsageEntry{GinRequestID: "x", ModelUsed: "up-m", InputTokens: 10})
	e.Count(context.Background(), &UsageEntry{GinRequestID: "x", ProviderID: 3, ModelUsed: "up-m"})
	e.Count(context.Background(), &UsageEntry{ProviderID: 3, ModelUsed: "up-m", InputTokens: 10})
	assert.Equal(t, 1, store.find, "only the first count resolved its mapping")

	// A usage row whose (provider, model) has no mapping is looked up once
	// per TTL, not per row.
	for i := 0; i < 3; i++ {
		e.Count(context.Background(), &UsageEntry{GinRequestID: "req-" + string(rune('a'+i)), ProviderID: 3, ModelUsed: "other", InputTokens: 10, OutputTokens: 5})
	}
	assert.Equal(t, 2, store.find)
	assert.Empty(t, mr.Keys())
}

func TestPricingEngine_NoRedisIsInert(t *testing.T) {
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineVolume}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, nil)
	engineClock(t, e)
	rp, err := e.PriceRoute(context.Background(), 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.Nil(t, rp, "no counter: the tier is chosen by a volume of 0")
	e.Count(context.Background(), &UsageEntry{GinRequestID: "req", ProviderID: 3, ModelUsed: "up-m", InputTokens: 10})
	assert.Equal(t, 0, store.find)
}

// The usage pipeline feeds the counter after a row is written.
func TestUsageService_CountsVolumeAfterWrite(t *testing.T) {
	db := setupUsageTestDB(t)
	repo := repository.NewUsageLogRepo(db)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := &fakeRuleStore{
		rules:    map[int64][]model.ModelPricingRule{7: {engineVolume}},
		identity: map[int64]mapIdent{7: {3, "up-m"}},
	}
	e := NewPricingEngine(store, rdb)
	engineClock(t, e)
	svc := NewUsageService(repo)
	svc.SetPricingCounter(e)
	ctx := context.Background()

	// A row written while no period counter exists is not counted on its
	// own: the next read seeds the counter from the ledger, which has the
	// row. (No ledger source here, so the seed is 0.)
	entry := &UsageEntry{GinRequestID: "req-1", ProviderID: 3, ModelUsed: "up-m", InputTokens: 600, OutputTokens: 600}
	require.NoError(t, svc.LogChecked(ctx, entry))
	_, err := e.PriceRoute(ctx, 7, 3, 15, engineNow)
	require.NoError(t, err)
	assert.EqualValues(t, 0, e.CurrentVolume(ctx, 7))

	// With the counter in place every written row counts, on the batch path
	// (WAL replay) as on the single-row path.
	req2 := &UsageEntry{GinRequestID: "req-2", EventID: "evt-2", ProviderID: 3, ModelUsed: "up-m", InputTokens: 600, OutputTokens: 600}
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{req2}))
	assert.EqualValues(t, 1200, e.CurrentVolume(ctx, 7))
	req3 := &UsageEntry{GinRequestID: "req-3", ProviderID: 3, ModelUsed: "up-m", InputTokens: 100, OutputTokens: 300}
	require.NoError(t, svc.LogChecked(ctx, req3))
	assert.EqualValues(t, 1600, e.CurrentVolume(ctx, 7))

	// A replay of an already-counted request is a no-op, whatever its event id.
	replay := &UsageEntry{GinRequestID: "req-2", EventID: "evt-2-replay", ProviderID: 3, ModelUsed: "up-m", InputTokens: 600, OutputTokens: 600}
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{replay}))
	assert.EqualValues(t, 1600, e.CurrentVolume(ctx, 7), "same request id: counted once")
}
