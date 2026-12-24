package provider

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingPeer is a CircuitPeer that remembers what it was offered and
// answers the probe lease however the test says.
type recordingPeer struct {
	mu     sync.Mutex
	events []CircuitEvent
	leases []string // every key a lease was asked for
	grant  bool
}

func (p *recordingPeer) Offer(ev CircuitEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
}

func (p *recordingPeer) LeaseProbe(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.leases = append(p.leases, key)
	return p.grant
}

func (p *recordingPeer) ReleaseProbe(string) {}

func (p *recordingPeer) offered() []CircuitEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]CircuitEvent(nil), p.events...)
}

func (p *recordingPeer) asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.leases...)
}

func actions(evs []CircuitEvent) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Action+":"+ev.Record.Key)
	}
	return out
}

// expired makes the tracker's circuit for key one whose cooldown is over:
// the half-open state a caller may probe out of.
func expired(h *HealthTracker, key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.states[key].openUntil = time.Now().Add(-time.Second)
	h.states[key].probeInFlight = false
}

// A tracker offers its transitions — an open, a close of a circuit that was
// open, why — and nothing else: the successes of healthy channels are not
// news.
func TestHealthTracker_OffersTransitions(t *testing.T) {
	t.Parallel()
	peer := &recordingPeer{grant: true}
	h := NewHealthTrackerWithConfig(2, time.Minute)
	h.SetPeer(peer)

	// Healthy traffic: nothing to tell.
	h.RecordSuccessModel("p", "m")
	assert.Empty(t, peer.offered())

	// One failure is below the threshold: still nothing; the second opens.
	h.RecordTransientFailure("p", "m", 0)
	assert.Empty(t, peer.offered())
	h.RecordTransientFailure("p", "m", 0)
	evs := peer.offered()
	require.Len(t, evs, 1)
	assert.Equal(t, CircuitEventOpen, evs[0].Action)
	assert.Equal(t, "p", evs[0].Record.Key)
	assert.Equal(t, "transient", evs[0].Record.Kind)
	assert.Equal(t, 1, evs[0].Record.OpenCount, "the first open")
	assert.True(t, time.Now().Before(evs[0].Record.Until))

	h.RecordCause("p", "m", "upstream_error", "boom")
	assert.Equal(t, []string{"open:p", "open:p"}, actions(peer.offered()), "the circuit is reported again, with its cause")

	// A success closes what was open — the account key; the model key never
	// opened (a transient failure is account-wide).
	h.RecordSuccessModel("p", "m")
	assert.Equal(t, []string{"open:p", "open:p", "close:p"}, actions(peer.offered()))

	// A persistent circuit is one strike, and a manual reset is a close.
	h.RecordPersistentFailure("q", "", "account", 0)
	h.ForceClear("q", "")
	h.RecordQuotaWindowCooldown("acc#7", "m", "model", time.Hour)
	h.ResolveCircuit("acc#7", "m")
	h.RecordBurstCooldown("acc#8", "", "account", time.Second)
	h.ForceClearPrefix("acc#8")
	assert.Equal(t, []string{"open:p", "open:p", "close:p", "open:q", "close:q", "open:acc#7|m", "close:acc#7",
		"close:acc#7|m", "open:acc#8", "close:acc#8"}, actions(peer.offered()))

	// No peer: nothing is offered, and nothing breaks.
	bare := NewHealthTrackerWithConfig(2, time.Minute)
	bare.RecordTransientFailure("solo", "", 0)
	bare.RecordTransientFailure("solo", "", 0)
	assert.False(t, bare.IsHealthy("solo"))
}

// A remote open is adopted: the channel is skipped here too, the console
// sees it with its cause, and a no-route error names it. A longer local
// cooldown stands; a later remote one wins.
func TestHealthTracker_AppliesRemote(t *testing.T) {
	t.Parallel()
	h := NewHealthTrackerWithConfig(3, time.Minute)
	require.True(t, h.IsHealthyModel("p", "m"), "closed until the fleet says otherwise")

	until := time.Now().Add(30 * time.Minute)
	h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "p", Kind: "persistent", Until: until, OpenCount: 1}})
	assert.False(t, h.IsHealthy("p"), "open on another replica: open here")
	assert.False(t, h.IsHealthyModel("p", "m"), "the account key covers every model")
	assert.Equal(t, CircuitOpen, h.CircuitState("p", "m"))

	h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "p", Kind: "persistent", Until: until, ErrType: "quota", ErrMsg: "insufficient_quota"}})
	snap := h.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, "persistent", snap[0].Kind)
	assert.Equal(t, "quota", snap[0].LastErrorType)
	assert.Equal(t, "insufficient_quota", snap[0].LastErrorMessage)
	assert.Contains(t, h.OpenCircuitDescription("p", "m"), "insufficient_quota")
	assert.Contains(t, h.OpenCircuitDescription("p", "m"), "p circuit open")

	// A shorter remote cooldown does not shorten the local one; a longer
	// one replaces it; a close removes it.
	h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "p", Kind: "transient", Until: until.Add(-time.Minute)}})
	snap = h.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, "persistent", snap[0].Kind, "the longer local cooldown and its kind stand")
	longer := until.Add(time.Hour)
	h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "p", Kind: "transient", Until: longer}})
	snap = h.Snapshot()
	require.Len(t, snap, 1)
	assert.Equal(t, "transient", snap[0].Kind)
	assert.WithinDuration(t, longer, snap[0].Until, time.Second)

	h.ApplyRemote(CircuitEvent{Action: CircuitEventClose, Record: CircuitRecord{Key: "p"}})
	assert.True(t, h.IsHealthyModel("p", "m"))
	assert.Empty(t, h.Snapshot())

	// Junk is ignored, never a panic.
	h.ApplyRemote(CircuitEvent{Action: "reopen", Record: CircuitRecord{Key: "p"}})
	h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "p"}})
	h.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "nobody"}})
	assert.Empty(t, h.Snapshot())
}

// After a cooldown the first caller probes: with a peer, the first caller
// in the fleet. A replica that cannot take the lease stands down; one that
// takes it probes and gives the lease back with ClearProbe.
func TestHealthTracker_FleetProbeLease(t *testing.T) {
	t.Parallel()
	open := func(h *HealthTracker) {
		for i := 0; i < 3; i++ {
			h.RecordTransientFailure("p", "", 0)
		}
		require.False(t, h.IsHealthy("p"))
		expired(h, "p")
	}

	refused := &recordingPeer{grant: false}
	h := NewHealthTrackerWithConfig(3, time.Minute)
	h.SetPeer(refused)
	open(h)
	assert.False(t, h.IsHealthy("p"), "another replica holds the probe lease")
	assert.Equal(t, []string{"p"}, refused.asked())

	granted := &recordingPeer{grant: true}
	h = NewHealthTrackerWithConfig(3, time.Minute)
	h.SetPeer(granted)
	open(h)
	assert.True(t, h.IsHealthy("p"), "this replica took the lease and probes")
	assert.False(t, h.IsHealthy("p"), "a second caller of this replica stands behind the local probe")
	h.ClearProbe("p", "")
	h.mu.Lock()
	held := h.leases["p"]
	h.mu.Unlock()
	assert.False(t, held, "the lease went back with the probe mark")
	assert.True(t, h.IsHealthy("p"), "and is taken again by the next probe")

	// Without a peer the lease is not even asked for.
	bare := NewHealthTrackerWithConfig(3, time.Minute)
	open(bare)
	assert.True(t, bare.IsHealthy("p"))
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// syncFleet is replicas sharing circuit state through one Redis.
type syncFleet struct {
	mr     *miniredis.Miniredis
	ctx    context.Context
	cancel context.CancelFunc
	a, b   *HealthTracker
	sa, sb *CircuitSync
}

func newSyncFleet(t *testing.T) *syncFleet {
	t.Helper()
	f := &syncFleet{mr: miniredis.RunT(t)}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	t.Cleanup(f.cancel)
	f.a, f.sa = f.join(t)
	f.b, f.sb = f.join(t)
	return f
}

// join starts one more replica on the fleet's Redis.
func (f *syncFleet) join(t *testing.T) (*HealthTracker, *CircuitSync) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: f.mr.Addr(), PoolSize: 5})
	h := NewHealthTrackerWithConfig(2, time.Minute)
	s := NewCircuitSync(rdb, h)
	h.SetPeer(s)
	go s.Start(f.ctx)
	// Pub/Sub replays nothing: a transition published before this replica's
	// subscription is live is never delivered. Joining used to return as
	// soon as Start was SCHEDULED, so under load the first record of a test
	// could be published into a subscription that did not exist yet, and
	// the other replica only learned of it at the resync — past waitFor's
	// 3s (flaked as "replica B never saw the circuit open").
	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("replica's circuit subscription never became ready")
	}
	return h, s
}

// Two replicas on one Redis: a circuit that opens on one is open on the
// other, with its cause; closes on the other; and is where a third replica
// that just started finds it.
func TestCircuitSync_ReplicasShareCircuitState(t *testing.T) {
	t.Parallel()
	f := newSyncFleet(t)

	f.a.RecordTransientFailure("p", "", 0)
	f.a.RecordTransientFailure("p", "", 0)
	waitFor(t, "replica B to see the circuit open", func() bool { return !f.b.IsHealthy("p") })
	assert.Greater(t, f.mr.TTL(circuitKeyPrefix+"p"), time.Minute, "the record outlives the cooldown by the grace")

	f.a.RecordCause("p", "", "upstream_error", "boom")
	waitFor(t, "replica B to learn the cause", func() bool {
		for _, s := range f.b.Snapshot() {
			if s.Provider == "p" {
				return s.LastErrorMessage == "boom"
			}
		}
		return false
	})

	// A third replica, started now, reads where the fleet is — on its own.
	// A replica that scaled out knowing nothing would treat every circuit as
	// closed and send traffic at an upstream the rest of the fleet already
	// knows is down, until its own failures add up. join waits for Ready,
	// which Start closes only after the subscription is live and the fleet's
	// circuits have been read, so by here C already knows.
	c, sc := f.join(t)
	assert.False(t, c.IsHealthy("p"), "a replica that just scaled out starts where the fleet is")
	assert.Contains(t, c.OpenCircuitDescription("p", ""), "boom")
	// Reading again is a no-op: the circuit is already adopted, not counted twice.
	assert.Equal(t, 1, sc.Load(f.ctx))

	// A close on B closes it everywhere.
	f.b.ForceClear("p", "")
	waitFor(t, "replica A to see the circuit closed", func() bool { return f.a.IsHealthy("p") })
	waitFor(t, "replica C to see the circuit closed", func() bool { return c.IsHealthy("p") })
	assert.Equal(t, 0, sc.Load(f.ctx), "the record is gone from Redis")
}

// The probe lease is the fleet's: once a replica holds it, the other
// replicas' callers stand down until it is given back or expires. And Redis
// gone costs the sharing, never a request.
func TestCircuitSync_ProbeLeaseIsFleetWide(t *testing.T) {
	t.Parallel()
	f := newSyncFleet(t)
	// A opens the circuit; B adopts it — and with it no further message is
	// in flight, so the cooldowns the test moves below stay where it put them.
	f.a.RecordTransientFailure("p", "", 0)
	f.a.RecordTransientFailure("p", "", 0)
	waitFor(t, "replica B to see the circuit open", func() bool { return !f.b.IsHealthy("p") })
	expired(f.a, "p")
	expired(f.b, "p")

	require.True(t, f.a.IsHealthy("p"), "A's caller takes the lease and probes")
	assert.False(t, f.b.IsHealthy("p"), "B's caller stands down: A holds the lease")
	assert.False(t, f.a.IsHealthy("p"), "as does A's second caller, behind the local mark")

	f.a.ClearProbe("p", "")
	assert.True(t, f.b.IsHealthy("p"), "the lease went back with A's probe")

	f.b.ClearProbe("p", "")

	// The lease expires on its own: a replica that died mid-probe holds the
	// fleet for the lease's TTL, no longer.
	expired(f.a, "p")
	require.True(t, f.a.IsHealthy("p"), "A takes the lease again — and dies mid-probe: no ClearProbe")
	assert.False(t, f.b.IsHealthy("p"), "B stands down while A's lease stands")
	f.mr.FastForward(circuitProbeLeaseTTL + time.Second)
	assert.True(t, f.b.IsHealthy("p"), "the lease expired: B probes")

	// Redis gone: the sharing stops, the tracker goes on.
	f.mr.Close()
	assert.Equal(t, 0, f.sa.Load(f.ctx))
	f.sa.Offer(CircuitEvent{Action: CircuitEventClose, Record: CircuitRecord{Key: "p"}})
	f.a.ForceClear("p", "")
	assert.True(t, f.a.IsHealthy("p"))
}

func TestCircuitSync_QueueNeverBlocks(t *testing.T) {
	t.Parallel()
	f := newSyncFleet(t)
	// No subscriber drains nothing here: the publisher runs in Start; a
	// burst beyond the queue is dropped, not buffered into the request path.
	s := NewCircuitSync(redis.NewClient(&redis.Options{Addr: f.mr.Addr()}), f.a)
	start := time.Now()
	for i := 0; i < circuitOfferQueue*3; i++ {
		s.Offer(CircuitEvent{Action: CircuitEventOpen, Record: CircuitRecord{Key: "p", Until: time.Now().Add(time.Minute)}})
	}
	assert.Less(t, time.Since(start), time.Second, "Offer never waits for Redis")
}
