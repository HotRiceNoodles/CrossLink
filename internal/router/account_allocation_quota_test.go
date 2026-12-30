package router

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAllocRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client, *AccountAllocationTracker) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb, NewAccountAllocationTracker(rdb)
}

func TestAccountAllocationTracker_RecordAndUsage(t *testing.T) {
	mr, _, tr := newAllocRedis(t)
	ctx := context.Background()
	org := AllocationKey{AccountID: 7, Scope: model.AllocationScopeOrg, TargetID: 3}
	team := AllocationKey{AccountID: 7, Scope: model.AllocationScopeTeam, TargetID: 5}
	other := AllocationKey{AccountID: 8, Scope: model.AllocationScopeOrg, TargetID: 3}

	require.NoError(t, tr.Record(ctx, org, 1, 100))
	require.NoError(t, tr.Record(ctx, org, 2, 50))
	require.NoError(t, tr.Record(ctx, team, 3, 10))
	require.NoError(t, tr.Record(ctx, other, 1, 1))
	require.NoError(t, tr.Record(ctx, AllocationKey{}, 1, 1), "no account: no-op")
	require.NoError(t, tr.Record(ctx, org, 0, 0), "empty request: no-op")

	usages, err := tr.UsageMany(ctx, []AllocationKey{org, team, other, {AccountID: 7, Scope: model.AllocationScopeProject, TargetID: 9}})
	require.NoError(t, err)
	require.Len(t, usages, 4)
	assert.Equal(t, model.AllocationUsage{Requests: 3, Tokens: 150}, usages[0])
	assert.Equal(t, model.AllocationUsage{Requests: 3, Tokens: 10}, usages[1])
	assert.Equal(t, model.AllocationUsage{Requests: 1, Tokens: 1}, usages[2])
	assert.Equal(t, model.AllocationUsage{}, usages[3], "an unallocated subject reads as zero")

	// One hash per account and month; the subject is the field.
	keys := mr.Keys()
	require.Len(t, keys, 2)
	assert.Contains(t, keys, allocationKeyMonth(7, quotaMonthPeriod(time.Now().UTC())))
	vals := mr.HGet(allocationKeyMonth(7, quotaMonthPeriod(time.Now().UTC())), "org:3:r")
	assert.Equal(t, "3", vals)

	usages, err = tr.UsageMany(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, usages)
}

func TestAccountAllocationTracker_OutsiderSeesTheSharedCounts(t *testing.T) {
	// Two instances: what one records the other reads, so a limit holds
	// across the deployment.
	_, rdb, writer := newAllocRedis(t)
	reader := NewAccountAllocationTracker(rdb)
	ctx := context.Background()
	key := AllocationKey{AccountID: 7, Scope: model.AllocationScopeProject, TargetID: 9}
	require.NoError(t, writer.Record(ctx, key, 4, 400))
	usages, err := reader.UsageMany(ctx, []AllocationKey{key})
	require.NoError(t, err)
	assert.Equal(t, model.AllocationUsage{Requests: 4, Tokens: 400}, usages[0])
}

func TestAccountAllocationTracker_RedisOutageFallsBackToProcessCounts(t *testing.T) {
	mr, _, tr := newAllocRedis(t)
	ctx := context.Background()
	key := AllocationKey{AccountID: 7, Scope: model.AllocationScopeOrg, TargetID: 3}
	require.NoError(t, tr.Record(ctx, key, 1, 100))

	mr.Close()

	// The failing read reports the error and still answers from the fallback.
	u, err := tr.UsageMany(ctx, []AllocationKey{key})
	require.Error(t, err)
	assert.Equal(t, model.AllocationUsage{}, u[0], "nothing was recorded in process yet")

	// The outage is already known from the read, so the writes go to memory
	// straight away instead of paying a failing round trip each.
	require.NoError(t, tr.Record(ctx, key, 2, 20))
	require.NoError(t, tr.Record(ctx, key, 1, 5))
	u, err = tr.UsageMany(ctx, []AllocationKey{key})
	require.NoError(t, err)
	assert.Equal(t, model.AllocationUsage{Requests: 3, Tokens: 25}, u[0])

	// A write that meets the outage first reports it and still counts.
	fresh := NewAccountAllocationTracker(tr.rdb)
	mr.Close()
	require.Error(t, fresh.Record(ctx, key, 1, 1))
	assert.True(t, fresh.useMemory())

	// Redis is back: the shared counts are authoritative again.
	require.NoError(t, mr.Restart())
	require.Eventually(t, func() bool {
		tr.degradedUntil.Store(time.Now().Add(-time.Second).UnixNano())
		u, err = tr.UsageMany(ctx, []AllocationKey{key})
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	require.Len(t, u, 1)
	assert.Equal(t, model.AllocationUsage{Requests: 1, Tokens: 100}, u[0], "the outage's requests are not replayed")

	// A cancelled caller is not evidence of an outage: no degrade.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tr.UsageMany(cancelled, []AllocationKey{key})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, tr.useMemory())
}

func TestAccountAllocationTracker_ProcessOnlyMode(t *testing.T) {
	tr := NewAccountAllocationTracker(nil)
	ctx := context.Background()
	assert.True(t, tr.useMemory())
	a := AllocationKey{AccountID: 1, Scope: model.AllocationScopeOrg, TargetID: 3}
	b := AllocationKey{AccountID: 1, Scope: model.AllocationScopeTeam, TargetID: 4}
	require.NoError(t, tr.Record(ctx, a, 1, 10))
	require.NoError(t, tr.Record(ctx, a, 2, 5))
	require.NoError(t, tr.Record(ctx, b, 1, 0))
	u, err := tr.UsageMany(ctx, []AllocationKey{a, b})
	require.NoError(t, err)
	assert.Equal(t, model.AllocationUsage{Requests: 3, Tokens: 15}, u[0])
	assert.Equal(t, model.AllocationUsage{Requests: 1}, u[1])
}

func TestAccountAllocationTracker_MonthsAreCountedApart(t *testing.T) {
	tr := NewAccountAllocationTracker(nil)
	key := AllocationKey{AccountID: 7, Scope: model.AllocationScopeOrg, TargetID: 3}
	now := time.Now().UTC()
	tr.mem.record(key, 5, 50, now)
	// The first of the month, not "a month ago today": on the 29th–31st the
	// latter lands in this month whenever the month before is the shorter one.
	lastMonth := now.AddDate(0, -1, -now.Day()+1)
	tr.mem.record(key, 100, 1000, lastMonth)
	tr.mem.record(AllocationKey{AccountID: 8, Scope: model.AllocationScopeOrg, TargetID: 3}, 100, 1000, lastMonth)

	u, err := tr.UsageMany(context.Background(), []AllocationKey{key})
	require.NoError(t, err)
	assert.Equal(t, model.AllocationUsage{Requests: 5, Tokens: 50}, u[0], "a new month starts from zero")

	// The fallback's cap sweep drops past months first.
	tr.mem.mu.Lock()
	require.Len(t, tr.mem.counters, 3)
	tr.mem.sweepLocked(now)
	assert.Len(t, tr.mem.counters, 1, "last month's counters are the first to go when the cap is hit")
	tr.mem.mu.Unlock()
}

func TestAllocationLimits(t *testing.T) {
	unlimited := model.ProviderAccountAllocation{}
	assert.False(t, unlimited.Exhausted(model.AllocationUsage{Requests: 1 << 40, Tokens: 1 << 40}), "0 leaves the dimension unlimited")

	requests := model.ProviderAccountAllocation{LimitMonthlyRequests: 10}
	assert.False(t, requests.Exhausted(model.AllocationUsage{Requests: 9}))
	assert.True(t, requests.Exhausted(model.AllocationUsage{Requests: 10}), "the limit itself is spent")
	tokens := model.ProviderAccountAllocation{LimitMonthlyTokens: 1000}
	assert.False(t, tokens.Exhausted(model.AllocationUsage{Requests: 100, Tokens: 999}))
	assert.True(t, tokens.Exhausted(model.AllocationUsage{Tokens: 1000}))
	both := model.ProviderAccountAllocation{LimitMonthlyRequests: 10, LimitMonthlyTokens: 1000}
	assert.True(t, both.Exhausted(model.AllocationUsage{Requests: 1, Tokens: 1000}), "either dimension spent is enough")
}

func TestAllocationMatchesCaller(t *testing.T) {
	caller := model.CallerScope{OrgID: 7, TeamID: 3, ProjectID: 9}
	al := func(scope string, target int64) model.ProviderAccountAllocation {
		return model.ProviderAccountAllocation{Scope: scope, TargetID: target}
	}
	assert.Equal(t, 1, al(model.AllocationScopeOrg, 7).Matches(caller))
	assert.Equal(t, 2, al(model.AllocationScopeTeam, 3).Matches(caller))
	assert.Equal(t, 3, al(model.AllocationScopeProject, 9).Matches(caller))
	assert.Equal(t, 0, al(model.AllocationScopeOrg, 8).Matches(caller))
	assert.Equal(t, 0, al(model.AllocationScopeTeam, 9).Matches(caller), "an id only matches in its own scope")
	assert.Equal(t, 0, al("bucket", 7).Matches(caller))

	// A caller without an owner matches nothing in that dimension.
	assert.Equal(t, 0, al(model.AllocationScopeOrg, 7).Matches(model.CallerScope{TeamID: 7}))
	assert.Equal(t, 0, al(model.AllocationScopeProject, 9).Matches(model.CallerScope{OrgID: 7, TeamID: 3}))
	assert.Equal(t, 0, al(model.AllocationScopeTeam, 3).Matches(model.CallerScope{}))
	assert.True(t, model.ValidAllocationScope(model.AllocationScopeProject))
	assert.False(t, model.ValidAllocationScope("bucket"))
}
