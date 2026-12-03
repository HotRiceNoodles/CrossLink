package router

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newQuotaRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client, *AccountQuotaTracker) {
	t.Helper()
	mr := miniredis.RunT(t)
	// No client-side retries: an outage test needs the failure on the first
	// call, not after a second of backoff.
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb, NewAccountQuotaTracker(rdb)
}

// seedAt records a usage at an arbitrary time, so a test can place requests
// inside and outside a rolling window without waiting.
func seedAt(t *testing.T, rdb *redis.Client, accountID int64, at time.Time, requests, tokens int64) {
	t.Helper()
	keys := []string{
		quotaKey5h(accountID), quotaKey7d(accountID),
		quotaKeyWeek(accountID, quotaWeekPeriod(at)), quotaKeyMonth(accountID, quotaMonthPeriod(at)),
	}
	err := quotaRecordScript.Run(context.Background(), rdb, keys,
		at.Unix(), requests, tokens,
		quotaBucket5hSeconds, quotaBuckets5h, int(quotaTTL5h.Seconds()),
		quotaBucket1hSeconds, quotaBuckets7d, int(quotaTTL7d.Seconds()),
		int(quotaTTLWeek.Seconds()), int(quotaTTLMonth.Seconds()),
	).Err()
	require.NoError(t, err)
}

func TestAccountQuotaTracker_RecordAndUsage(t *testing.T) {
	_, rdb, tr := newQuotaRedis(t)
	ctx := context.Background()

	require.NoError(t, tr.Record(ctx, 7, 1, 100))
	require.NoError(t, tr.Record(ctx, 7, 1, 50))
	require.NoError(t, tr.Record(ctx, 8, 3, 10))
	require.NoError(t, tr.Record(ctx, 0, 1, 1), "no account: no-op")
	require.NoError(t, tr.Record(ctx, 7, 0, 0), "empty request: no-op")

	usages, err := tr.UsageMany(ctx, []int64{7, 8, 9})
	require.NoError(t, err)
	require.Len(t, usages, 3)
	assert.Equal(t, AccountUsage{Requests5h: 2, Tokens5h: 150, Requests7d: 2, Tokens7d: 150, RequestsWeek: 2, TokensWeek: 150, RequestsMonth: 2, TokensMonth: 150}, usages[0])
	assert.Equal(t, AccountUsage{Requests5h: 3, Tokens5h: 10, Requests7d: 3, Tokens7d: 10, RequestsWeek: 3, TokensWeek: 10, RequestsMonth: 3, TokensMonth: 10}, usages[1])
	assert.Equal(t, AccountUsage{}, usages[2], "an untracked account reads as zero")

	one, err := tr.Usage(ctx, 8)
	require.NoError(t, err)
	assert.Equal(t, usages[1], one)

	// Every key carries the TTL that keeps a quiet account's counts from
	// lingering forever.
	now := time.Now().UTC()
	for key, atLeast := range map[string]time.Duration{
		quotaKey5h(7):                           5 * time.Hour,
		quotaKey7d(7):                           7 * 24 * time.Hour,
		quotaKeyWeek(7, quotaWeekPeriod(now)):   13 * 24 * time.Hour,
		quotaKeyMonth(7, quotaMonthPeriod(now)): 60 * 24 * time.Hour,
	} {
		ttl, err := rdb.TTL(ctx, key).Result()
		require.NoError(t, err)
		assert.Greater(t, ttl, atLeast, key)
	}

	// The calendar periods are plain counters keyed by period.
	week, err := rdb.HGetAll(ctx, quotaKeyWeek(7, quotaWeekPeriod(now))).Result()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"r": "2", "t": "150"}, week)

	// A previous calendar week has its own counter and leaves this week's
	// alone; eight days back is outside the rolling 7d window as well.
	seedAt(t, rdb, 7, now.AddDate(0, 0, -8), 5, 500)
	u, err := tr.Usage(ctx, 7)
	require.NoError(t, err)
	assert.Equal(t, int64(2), u.RequestsWeek)
	assert.Equal(t, int64(2), u.Requests7d)
}

func TestAccountQuotaTracker_RollingWindowsDropExpiredBuckets(t *testing.T) {
	_, rdb, tr := newQuotaRedis(t)
	ctx := context.Background()
	now := time.Now().UTC()

	seedAt(t, rdb, 7, now.Add(-6*time.Hour), 100, 1000)  // outside the 5h window
	seedAt(t, rdb, 7, now.Add(-4*time.Hour), 1, 10)      // inside both rolling windows
	seedAt(t, rdb, 7, now.Add(-3*24*time.Hour), 7, 70)   // outside 5h, inside 7d
	seedAt(t, rdb, 7, now.Add(-8*24*time.Hour), 1000, 1) // outside both
	require.NoError(t, tr.Record(ctx, 7, 1, 100))

	u, err := tr.Usage(ctx, 7)
	require.NoError(t, err)
	assert.Equal(t, int64(2), u.Requests5h, "4h-old and current only")
	assert.Equal(t, int64(110), u.Tokens5h)
	assert.Equal(t, int64(109), u.Requests7d, "everything inside 7d (100 + 1 + 7 + 1)")
	assert.Equal(t, int64(1180), u.Tokens7d)

	// Recording physically removed the expired 5h buckets: two live buckets ×
	// two fields, so an account's footprint stays constant.
	fields, err := rdb.HKeys(ctx, quotaKey5h(7)).Result()
	require.NoError(t, err)
	assert.Len(t, fields, 4)
	assert.ElementsMatch(t, []string{"r", "t"}, hkeys(t, rdb, quotaKeyWeek(7, quotaWeekPeriod(now))))
}

func hkeys(t *testing.T, rdb *redis.Client, key string) []string {
	t.Helper()
	f, err := rdb.HKeys(context.Background(), key).Result()
	require.NoError(t, err)
	return f
}

func TestAccountQuotaTracker_RedisOutageFallsBackToProcessCounts(t *testing.T) {
	mr, _, tr := newQuotaRedis(t)
	ctx := context.Background()
	require.NoError(t, tr.Record(ctx, 7, 1, 100))

	mr.Close()

	// The failing call reports the error and still answers from the fallback.
	u, err := tr.UsageMany(ctx, []int64{7})
	require.Error(t, err)
	assert.Equal(t, AccountUsage{}, u[0], "nothing was recorded in process yet")

	require.NoError(t, tr.Record(ctx, 7, 2, 20))
	require.NoError(t, tr.Record(ctx, 7, 1, 5))
	u, err = tr.UsageMany(ctx, []int64{7})
	require.NoError(t, err, "inside the retry gap Redis is not even tried")
	assert.Equal(t, int64(3), u[0].Requests5h)
	assert.Equal(t, int64(25), u[0].Tokens5h)
	assert.Equal(t, int64(3), u[0].RequestsWeek)
	assert.Equal(t, int64(3), u[0].RequestsMonth)

	// Redis is back and the gap is over: the shared counts are authoritative
	// again (the outage's in-process requests are not replayed). The pooled
	// client may still hold a connection from before the restart, so the
	// first successful read may take another attempt.
	require.NoError(t, mr.Restart())
	require.Eventually(t, func() bool {
		tr.degradedUntil.Store(time.Now().Add(-time.Second).UnixNano())
		var err error
		u, err = tr.UsageMany(ctx, []int64{7})
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	require.Len(t, u, 1)
	assert.Equal(t, int64(1), u[0].Requests5h)

	// A cancelled caller is not evidence of a Redis outage: no degrade.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tr.UsageMany(cancelled, []int64{7})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, tr.useMemory())
}

func TestAccountQuotaTracker_ProcessOnlyMode(t *testing.T) {
	tr := NewAccountQuotaTracker(nil)
	ctx := context.Background()
	assert.True(t, tr.useMemory())
	require.NoError(t, tr.Record(ctx, 1, 1, 10))
	require.NoError(t, tr.Record(ctx, 1, 2, 5))
	assert.Equal(t, int64(3), mustUsage(t, tr, 1).Requests5h)
	assert.Equal(t, int64(15), mustUsage(t, tr, 1).TokensMonth)
}

func mustUsage(t *testing.T, tr *AccountQuotaTracker, id int64) AccountUsage {
	t.Helper()
	u, err := tr.Usage(context.Background(), id)
	require.NoError(t, err)
	return u
}

func TestAccountLimits(t *testing.T) {
	cfg := model.AccountQuotaConfig{Limit5hRequests: 100, LimitWeeklyRequests: 1000, SoftThreshold: 0.9}.WithDefaults()

	rem, hard, soft := accountLimits(AccountUsage{Requests5h: 50, Requests7d: 800}, cfg)
	assert.InDelta(t, 0.2, rem, 1e-9, "the tightest window decides")
	assert.False(t, hard)
	assert.False(t, soft)

	_, hard, soft = accountLimits(AccountUsage{Requests5h: 91}, cfg)
	assert.True(t, soft)
	assert.False(t, hard)

	_, hard, soft = accountLimits(AccountUsage{Requests5h: 100}, cfg)
	assert.True(t, hard)

	_, hard, soft = accountLimits(AccountUsage{Requests5h: 140}, cfg)
	assert.True(t, hard)

	rem, hard, soft = accountLimits(AccountUsage{}, model.AccountQuotaConfig{})
	assert.InDelta(t, 1.0, rem, 1e-9, "no limits configured: full headroom, never limited")
	assert.False(t, hard)
	assert.False(t, soft)

	// Calendar-week accounts are judged on the ISO week counter, rolling ones
	// on the 7d window.
	week := model.AccountQuotaConfig{LimitWeeklyRequests: 100, WeeklyMode: model.WeeklyModeCalendarWeek}.WithDefaults()
	_, hard, _ = accountLimits(AccountUsage{RequestsWeek: 100, Requests7d: 0}, week)
	assert.True(t, hard)
	_, hard, _ = accountLimits(AccountUsage{RequestsWeek: 0, Requests7d: 100}, week)
	assert.False(t, hard)

	// A zero threshold (a config that skipped WithDefaults) still soft-limits.
	_, _, soft = accountLimits(AccountUsage{Requests5h: 95}, model.AccountQuotaConfig{Limit5hRequests: 100})
	assert.True(t, soft)
}

func TestAccountAvailabilityFor(t *testing.T) {
	cfg := model.AccountQuotaConfig{Limit5hRequests: 10}.WithDefaults()
	tests := []struct {
		name    string
		usage   AccountUsage
		cfg     model.AccountQuotaConfig
		circuit provider.CircuitState
		cooling bool
		want    AccountAvailability
	}{
		{"healthy", AccountUsage{}, cfg, provider.CircuitClosed, false, AccountHealthy},
		{"no limits tracked", AccountUsage{Requests5h: 999}, model.AccountQuotaConfig{}, provider.CircuitClosed, false, AccountHealthy},
		{"soft limited", AccountUsage{Requests5h: 9}, cfg, provider.CircuitClosed, false, AccountSoftLimited},
		{"hard limited", AccountUsage{Requests5h: 10}, cfg, provider.CircuitClosed, false, AccountHardLimited},
		{"half open awaits a probe", AccountUsage{}, cfg, provider.CircuitHalfOpen, false, AccountHalfOpen},
		{"open circuit outranks usage", AccountUsage{Requests5h: 10}, cfg, provider.CircuitOpen, false, AccountCooledDown},
		{"shared cooldown outranks usage", AccountUsage{}, cfg, provider.CircuitClosed, true, AccountCooledDown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, AccountAvailabilityFor(tt.usage, tt.cfg, tt.circuit, tt.cooling))
		})
	}
	assert.Equal(t, "soft_limited", AccountSoftLimited.String())
	assert.Equal(t, "unknown", AccountAvailability(42).String())
}
