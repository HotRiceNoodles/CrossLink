package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingTouch struct {
	mu  sync.Mutex
	ids []int64
}

func (r *recordingTouch) TouchLastUsed(_ context.Context, id int64, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, id)
	return nil
}

func (r *recordingTouch) all() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.ids...)
}

// TestSettlePlanAccount verifies what one served request leaves behind on the
// account that served it, and that the writes outlive the request's own
// context (a client that hangs up must not cancel its own bookkeeping).
func TestSettlePlanAccount(t *testing.T) {
	quota := router.NewAccountQuotaTracker(nil)
	affinity := router.NewAccountAffinity(nil)
	touch := &recordingTouch{}
	SetPlanPoolRuntime(&PlanPoolRuntime{Quota: quota, Affinity: affinity, Touch: touch})
	t.Cleanup(func() { SetPlanPoolRuntime(nil) })

	route := poolAccount("pool", 7)
	route.ProviderRow.ID = 11
	route.PlanConfig = provider.ParsePlanConfig([]byte(`{"plan_mode":true,"affinity_ttl_seconds":120}`))
	ctx, cancel := context.WithCancel(router.ContextWithAffinity(context.Background(), router.AffinityKey("sid", "s-1")))

	SettlePlanAccount(ctx, route, 150)
	cancel() // the request ends right after settlement

	require.Eventually(t, func() bool {
		usage, err := quota.Usage(context.Background(), 7)
		return err == nil && usage.Requests5h == 1 && usage.Tokens5h == 150
	}, 3*time.Second, 10*time.Millisecond, "one request and its tokens, recorded after the request context ended")
	require.Eventually(t, func() bool {
		return affinity.Lookup(context.Background(), 11, router.AffinityKey("sid", "s-1"), time.Minute) == 7
	}, 3*time.Second, 10*time.Millisecond, "the session is bound to the serving account")
	require.Eventually(t, func() bool { return len(touch.all()) == 1 }, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, []int64{7}, touch.all())

	// The last-used stamp is throttled per account, not per request.
	SettlePlanAccount(context.Background(), route, 150)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, []int64{7}, touch.all(), "a second request within the gap does not write the row again")

	// Routes without an account, and an unwired runtime, are no-ops. (The
	// throttle check above was a real second request: quota counts requests,
	// only the last-used stamp is throttled.)
	SettlePlanAccount(context.Background(), makeRoute("plain"), 10)
	SettlePlanAccount(context.Background(), nil, 10)
	SetPlanPoolRuntime(nil)
	SettlePlanAccount(context.Background(), route, 10)
	time.Sleep(50 * time.Millisecond)
	usage, err := quota.Usage(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, int64(2), usage.Requests5h, "nothing recorded without an account or a runtime")
}

func TestAffinityTTLOfRoute(t *testing.T) {
	configured := poolAccount("pool", 1)
	configured.PlanConfig = provider.ParsePlanConfig([]byte(`{"plan_mode":true,"affinity_ttl_seconds":120}`))
	assert.Equal(t, 2*time.Minute, affinityTTL(configured))

	bare := poolAccount("pool", 1)
	bare.PlanConfig = nil
	assert.Equal(t, provider.DefaultAffinityTTL, affinityTTL(bare))
}
