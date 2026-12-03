package router

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingPersister struct {
	mu    sync.Mutex
	calls []persistedCooldown
	err   error
}

type persistedCooldown struct {
	id             int64
	until          *time.Time
	reason, detail string
}

func (p *recordingPersister) SetCooldown(_ context.Context, id int64, until *time.Time, reason, detail string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, persistedCooldown{id: id, until: until, reason: reason, detail: detail})
	return p.err
}

func (p *recordingPersister) snapshot() []persistedCooldown {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]persistedCooldown(nil), p.calls...)
}

func TestAccountCooldownStore_SharedAndPersisted(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	rows := &recordingPersister{}
	s := NewAccountCooldownStore(rdb, rows)
	ctx := context.Background()

	until := time.Now().Add(2 * time.Hour)
	require.NoError(t, s.Set(ctx, 7, AccountCooldown{Until: until, Class: provider.QuotaClass5h, Detail: "5-hour usage limit"}))
	require.NoError(t, s.Set(ctx, 8, AccountCooldown{Until: time.Now().Add(-time.Minute), Class: provider.QuotaClassWeekly}))

	// One round trip answers for the whole pool; an expired cooldown is not live.
	cooling, err := s.CoolingDown(ctx, []int64{7, 8, 9})
	require.NoError(t, err)
	_, live := cooling[7]
	assert.True(t, live, "a live cooldown is reported")
	assert.NotContains(t, cooling, int64(8), "an expired cooldown is not")
	assert.NotContains(t, cooling, int64(9), "no cooldown on record")

	got, ok := s.Get(ctx, 7)
	require.True(t, ok)
	assert.Equal(t, provider.QuotaClass5h, got.Class)
	assert.Equal(t, "5-hour usage limit", got.Detail)
	assert.WithinDuration(t, until, got.Until, time.Second)

	// The key outlives the cooldown by a minute, not forever.
	ttl := mr.TTL(cooldownRedisKey(7))
	assert.Greater(t, ttl, time.Hour)
	assert.LessOrEqual(t, ttl, 2*time.Hour+time.Minute)

	// The row mirrors the cooldown for the admin panel and a restart.
	writes := rows.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, int64(7), writes[0].id)
	require.NotNil(t, writes[0].until)
	assert.Equal(t, "quota_5h", writes[0].reason)
	assert.Equal(t, "5-hour usage limit", writes[0].detail)
	assert.Nil(t, writes[1].until, "an already-expired cooldown clears the row")

	require.NoError(t, s.Clear(ctx, 7))
	cooling, err = s.CoolingDown(ctx, []int64{7})
	require.NoError(t, err)
	assert.NotContains(t, cooling, int64(7))
	_, ok = s.Get(ctx, 7)
	assert.False(t, ok)
	writes = rows.snapshot()
	require.Len(t, writes, 3)
	assert.Nil(t, writes[2].until, "clearing also clears the row")
}

func TestAccountCooldownStore_SurvivesRedisOutage(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	rows := &recordingPersister{}
	s := NewAccountCooldownStore(rdb, rows)
	ctx := context.Background()
	until := time.Now().Add(time.Hour)

	mr.Close()
	cooling, err := s.CoolingDown(ctx, []int64{7})
	require.Error(t, err, "a failing read reports it")
	assert.Empty(t, cooling)
	assert.True(t, s.useRowOnly())

	// The cooldown still reaches the row: other replicas learn of it through
	// the row's cooldown_until, one resolver TTL later.
	require.NoError(t, s.Set(ctx, 7, AccountCooldown{Until: until, Class: provider.QuotaClassAuthInvalid}))
	require.Len(t, rows.snapshot(), 1)
	cooling, err = s.CoolingDown(ctx, []int64{7})
	require.NoError(t, err, "inside the retry gap Redis is not tried")
	assert.Empty(t, cooling)
}

func TestAccountCooldownStore_WithoutRedisOrDatabase(t *testing.T) {
	ctx := context.Background()
	s := NewAccountCooldownStore(nil, nil)
	require.NoError(t, s.Set(ctx, 7, AccountCooldown{Until: time.Now().Add(time.Hour)}))
	cooling, err := s.CoolingDown(ctx, []int64{7})
	require.NoError(t, err)
	assert.Empty(t, cooling, "no Redis: the in-process circuits and the row carry the cooldown")
	_, ok := s.Get(ctx, 7)
	assert.False(t, ok)

	// nil receivers and ids are harmless.
	var none *AccountCooldownStore
	require.NoError(t, none.Set(ctx, 7, AccountCooldown{}))
	none.SetAsync(ctx, 7, AccountCooldown{})
	require.NoError(t, none.Clear(ctx, 7))
	none.ClearAsync(ctx, 7)
	cooling, err = none.CoolingDown(ctx, []int64{7})
	require.NoError(t, err)
	assert.Empty(t, cooling)
	require.NoError(t, s.Set(ctx, 0, AccountCooldown{}))
	cooling, err = s.CoolingDown(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, cooling)

	// A persister failure is reported, not swallowed.
	failing := NewAccountCooldownStore(nil, &recordingPersister{err: errors.New("db down")})
	assert.Error(t, failing.Set(ctx, 7, AccountCooldown{Until: time.Now().Add(time.Hour)}))
}

func TestAccountCooldownStore_SetAsyncOutlivesTheRequest(t *testing.T) {
	rows := &recordingPersister{}
	s := NewAccountCooldownStore(nil, rows)
	ctx, cancel := context.WithCancel(context.Background())
	s.SetAsync(ctx, 7, AccountCooldown{Until: time.Now().Add(time.Hour), Class: provider.QuotaClassMonthly})
	cancel()
	require.Eventually(t, func() bool { return len(rows.snapshot()) == 1 }, 3*time.Second, 10*time.Millisecond)
	s.SetAsync(ctx, 0, AccountCooldown{})
	s.ClearAsync(ctx, 0)
}

type cooldownListerFake struct {
	rows []model.AccountCooldownRecord
	err  error
}

func (f cooldownListerFake) ListCoolingDownWithProvider(context.Context, time.Time) ([]model.AccountCooldownRecord, error) {
	return f.rows, f.err
}

func TestRearmAccountCooldowns(t *testing.T) {
	health := provider.NewHealthTracker()
	lister := cooldownListerFake{rows: []model.AccountCooldownRecord{
		{ProviderName: "pool", AccountID: 7, Until: time.Now().Add(2 * time.Hour), Class: "quota_5h"},
		{ProviderName: "pool", AccountID: 8, Until: time.Now().Add(time.Hour), Class: "auth_invalid"},
		{ProviderName: "pool", AccountID: 9, Until: time.Now().Add(30 * time.Second), Class: "rpm_burst"},
		{ProviderName: "pool", AccountID: 10, Until: time.Now().Add(-time.Minute), Class: "quota_weekly"},
		{ProviderName: "", AccountID: 11, Until: time.Now().Add(time.Hour), Class: "quota_weekly"},
		{ProviderName: "pool", AccountID: 12, Until: time.Now().Add(400 * 24 * time.Hour), Class: "quota_monthly"},
	}}
	require.NoError(t, RearmAccountCooldowns(context.Background(), health, lister))

	assert.Equal(t, provider.CircuitOpen, health.CircuitState(provider.AccountHealthKey("pool", 7), ""), "an exhausted window is replayed")
	assert.Equal(t, provider.CircuitOpen, health.CircuitState(provider.AccountHealthKey("pool", 8), ""), "a dead credential is replayed")
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(provider.AccountHealthKey("pool", 9), ""), "a burst is not: it is over before a restart finishes")
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(provider.AccountHealthKey("pool", 10), ""), "already expired")
	assert.Equal(t, provider.CircuitClosed, health.CircuitState(provider.AccountHealthKey("", 11), ""), "no provider name, no key")
	assert.Equal(t, provider.CircuitOpen, health.CircuitState(provider.AccountHealthKey("pool", 12), ""))

	kinds := map[string]string{}
	for _, s := range health.Snapshot() {
		kinds[s.Provider] = s.Kind
	}
	assert.Equal(t, "quota_window", kinds[provider.AccountHealthKey("pool", 7)])
	assert.Equal(t, "persistent", kinds[provider.AccountHealthKey("pool", 8)])

	// A lister that cannot answer (a database without the accounts table yet)
	// hands the error to the caller and opens nothing.
	assert.Error(t, RearmAccountCooldowns(context.Background(), health, cooldownListerFake{err: errors.New("no such table: provider_accounts")}))
	assert.NoError(t, RearmAccountCooldowns(context.Background(), nil, lister))
	assert.NoError(t, RearmAccountCooldowns(context.Background(), health, nil))
}
