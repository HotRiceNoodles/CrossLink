package provider

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Circuit state across replicas (docs/design/stateless-scale-out.md §3).
// HealthTracker's map is process-local: a channel whose circuit tripped on
// one replica is still healthy in every other's eyes, and a replica that
// just scaled out starts with every circuit closed — so a dead upstream
// keeps taking traffic until each replica has failed it threshold times on
// its own. A CircuitPeer closes that: each replica offers its transitions
// (a circuit opened, closed, or explained) to the others, and takes the
// half-open probe lease for the whole fleet instead of for one process.
//
// The peer is an add-on, never a dependency: with none set the tracker
// behaves exactly as before, and a peer that fails (Redis down, slow,
// restarting) costs nothing but the sharing — every call is bounded,
// non-blocking for the request path, and ignored on error.

// What a peer is told happened to a circuit.
const (
	// CircuitEventOpen: the circuit is open until Record.Until.
	CircuitEventOpen = "open"
	// CircuitEventClose: the circuit is closed (a success, a probe's answer, a
	// manual reset).
	CircuitEventClose = "close"
)

// CircuitRecord is one circuit as the other replicas need to know it.
type CircuitRecord struct {
	Key       string    `json:"key"`
	Kind      string    `json:"kind"`
	Until     time.Time `json:"until"`
	OpenCount int       `json:"open_count,omitempty"`
	ErrType   string    `json:"err_type,omitempty"`
	ErrMsg    string    `json:"err_msg,omitempty"`
}

// CircuitEvent is one change to one circuit, offered to the peers.
type CircuitEvent struct {
	Action string        `json:"action"`
	Record CircuitRecord `json:"record"`
	// Instance is the replica the change happened on; a replica ignores its
	// own echoes.
	Instance string `json:"instance,omitempty"`
}

// CircuitPeer is how this replica shares circuit state with the others.
type CircuitPeer interface {
	// Offer hands over a change. Called with the tracker's lock held: it
	// must never block, never fail, and never call back into the tracker.
	Offer(ev CircuitEvent)
	// LeaseProbe tries to take the fleet-wide lease that lets this replica
	// probe the expired circuit key. false = another replica holds it.
	LeaseProbe(key string) bool
	// ReleaseProbe gives the lease back.
	ReleaseProbe(key string)
}

// SetPeer wires the peer; nil removes it. The peer's own load (the circuits
// the fleet already knows about) is the caller's business — CircuitSync
// does it in Load.
func (h *HealthTracker) SetPeer(peer CircuitPeer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.peer = peer
}

// The three emitters. Each is called with h.mu held, after the local state
// has changed; with no peer they cost a nil check.

func (h *HealthTracker) opened(key string, s *circuitState) {
	if h.peer == nil {
		return
	}
	h.peer.Offer(CircuitEvent{Action: CircuitEventOpen, Record: circuitRecordOf(key, s)})
}

func (h *HealthTracker) closed(key string) {
	if h.peer == nil {
		return
	}
	h.peer.Offer(CircuitEvent{Action: CircuitEventClose, Record: CircuitRecord{Key: key}})
}

func circuitRecordOf(key string, s *circuitState) CircuitRecord {
	return CircuitRecord{Key: key, Kind: s.kind.String(), Until: s.openUntil, OpenCount: s.openCount, ErrType: s.lastErrType, ErrMsg: s.lastErrMsg}
}

// ApplyRemote folds another replica's change into this tracker's map. It is
// what CircuitSync calls for each message it hears and each record it loads.
//
// An open is adopted unless this replica holds a longer cooldown for the
// key (a local escalation stands); it never shortens what the local state
// machine decided. The cause of an open travels in the same event — an
// open reported again with its cause — so the record under the key carries
// it too, and a replica that loads the fleet's circuits sees why. A close
// is taken as is: the C1 guard that keeps a racing success from clearing a
// live persistent circuit ran on the replica that reported the close,
// before it was reported.
func (h *HealthTracker) ApplyRemote(ev CircuitEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch ev.Action {
	case CircuitEventOpen:
		rec := ev.Record
		if rec.Key == "" || rec.Until.IsZero() {
			return
		}
		s := h.states[rec.Key]
		if s == nil {
			s = &circuitState{}
			h.states[rec.Key] = s
		} else if !s.openUntil.IsZero() && s.openUntil.After(rec.Until) {
			return
		}
		switch rec.Kind {
		case kindPersistent.String():
			s.kind = kindPersistent
		case kindQuotaWindow.String():
			s.kind = kindQuotaWindow
		default:
			s.kind = kindTransient
		}
		s.openUntil, s.openCount = rec.Until, rec.OpenCount
		s.lastErrType, s.lastErrMsg = rec.ErrType, rec.ErrMsg
		// A count at the threshold makes the next failure after this
		// circuit's expiry re-open it at once, as it would where it opened.
		// A probe this replica has in flight stays its own: the next local
		// caller still stands behind it.
		s.consecutiveFails = h.transientThreshold
	case CircuitEventClose:
		delete(h.states, ev.Record.Key)
	}
}

const (
	// CircuitSyncChannel carries the transitions; the keys carry the state
	// itself, so a replica that scaled out a moment ago reads where the
	// fleet is instead of waiting for the next transition.
	CircuitSyncChannel = "crosslink:circuit:sync"
	circuitKeyPrefix   = "crosslink:circuit:"
	circuitProbePrefix = "crosslink:circuit:probe:"

	// circuitRecordGrace is how long a circuit's record outlives its
	// cooldown: a replica that missed the close still finds the record,
	// reads an expired circuit, probes once, and closes it.
	circuitRecordGrace = 10 * time.Minute
	// circuitProbeLeaseTTL bounds how long a replica that died mid-probe
	// keeps the fleet from probing.
	circuitProbeLeaseTTL = 90 * time.Second
	// circuitResyncEvery is how often a replica re-reads the fleet's open
	// circuits: Pub/Sub is at-most-once, and a message lost to a reconnect
	// is caught here.
	circuitResyncEvery = time.Minute
	// circuitOfferQueue bounds the transitions waiting to be published;
	// beyond it they are dropped — the resync carries them.
	circuitOfferQueue = 1024

	circuitRedisTimeout = time.Second
)

// CircuitSync is the Redis CircuitPeer: transitions are published on
// Pub/Sub and kept under a key each; the probe lease is a SET NX.
type CircuitSync struct {
	rdb        *redis.Client
	health     *HealthTracker
	instanceID string
	queue      chan CircuitEvent
	ctx        context.Context
	cancel     context.CancelFunc
	// ready is closed once the subscription is live and the fleet's current
	// circuits have been read. Pub/Sub replays nothing: a transition
	// published before the subscription exists is never delivered, so a
	// replica that reports or adopts state before this has happened can miss
	// it until the next resync (a minute later). Callers that need that
	// guarantee wait on Ready.
	ready     chan struct{}
	readyOnce sync.Once
}

func NewCircuitSync(rdb *redis.Client, health *HealthTracker) *CircuitSync {
	return &CircuitSync{
		rdb:        rdb,
		health:     health,
		instanceID: uuid.New().String(),
		queue:      make(chan CircuitEvent, circuitOfferQueue),
		ready:      make(chan struct{}),
	}
}

// Offer enqueues a transition for the publisher goroutine. Never blocking:
// a full queue drops the event, and the next resync re-reads the keys.
func (s *CircuitSync) Offer(ev CircuitEvent) {
	ev.Instance = s.instanceID
	select {
	case s.queue <- ev:
	default:
		slog.Warn("circuit_sync: transition dropped (queue full); the resync will carry it", "key", ev.Record.Key, "action", ev.Action)
	}
}

// LeaseProbe takes the fleet-wide probe lease for key. A Redis failure
// reads as "no lease": the caller probes on its own, as it would with no
// peer — sharing is an optimization, never a gate. A lease another replica
// holds is not a failure: the server answers with a nil reply, which must
// read as "not taken".
func (s *CircuitSync) LeaseProbe(key string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), circuitRedisTimeout)
	defer cancel()
	ok, err := s.rdb.SetArgs(ctx, circuitProbePrefix+key, s.instanceID, redis.SetArgs{Mode: "NX", TTL: circuitProbeLeaseTTL}).Result()
	switch {
	case errors.Is(err, redis.Nil):
		return false
	case err != nil:
		slog.Debug("circuit_sync: probe lease not taken", "key", key, "error", err)
		return true
	}
	return ok == "OK"
}

// ReleaseProbe gives the lease back if this replica holds it.
func (s *CircuitSync) ReleaseProbe(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), circuitRedisTimeout)
	defer cancel()
	const script = `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) end`
	if err := s.rdb.Eval(ctx, script, []string{circuitProbePrefix + key}, s.instanceID).Err(); err != nil {
		slog.Debug("circuit_sync: probe lease not released", "key", key, "error", err)
	}
}

// Load reads the fleet's open circuits into the tracker — at startup, and
// on every resync. A record whose grace has passed is gone from Redis; one
// whose cooldown has passed is still adopted, as the half-open circuit it
// is. Returns how many were read.
func (s *CircuitSync) Load(ctx context.Context) int {
	ctx, cancel := context.WithTimeout(ctx, 2*circuitRedisTimeout)
	defer cancel()
	var cursor uint64
	var keys []string
	for {
		var page []string
		var err error
		page, cursor, err = s.rdb.Scan(ctx, cursor, circuitKeyPrefix+"*", 200).Result()
		if err != nil {
			slog.Warn("circuit_sync: cannot read the fleet's circuits; this replica starts with its own", "error", err)
			return 0
		}
		for _, k := range page {
			if !strings.HasPrefix(k, circuitProbePrefix) {
				keys = append(keys, k)
			}
		}
		if cursor == 0 {
			break
		}
	}
	if len(keys) == 0 {
		return 0
	}
	raws, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		slog.Warn("circuit_sync: cannot read the fleet's circuits", "error", err)
		return 0
	}
	n := 0
	for _, raw := range raws {
		text, ok := raw.(string)
		if !ok {
			continue
		}
		var rec CircuitRecord
		if json.Unmarshal([]byte(text), &rec) != nil || rec.Key == "" {
			continue
		}
		s.health.ApplyRemote(CircuitEvent{Action: CircuitEventOpen, Record: rec})
		n++
	}
	return n
}

// Ready reports when this replica's subscription is live and it has read the
// fleet's circuits (or failed to, if Redis is unreachable — ready still
// closes, so a caller never blocks on an outage). It returns nil when Start
// has not been called yet.
func (s *CircuitSync) Ready() <-chan struct{} { return s.ready }

// Start runs the publisher and the subscriber until ctx ends. It blocks.
func (s *CircuitSync) Start(ctx context.Context) {
	s.ctx, s.cancel = context.WithCancel(ctx)
	defer s.cancel()

	sub := s.rdb.Subscribe(s.ctx, CircuitSyncChannel)
	defer func() { _ = sub.Close() }()
	// ChannelWithSubscriptions, not Channel: this replica must not report
	// itself ready, or read the fleet, before its subscription is live —
	// Pub/Sub replays nothing, so a transition published earlier is missed
	// until the next resync. The subscription confirmation arrives ON this
	// channel as a Subscription message. (Receive* cannot be used for this:
	// it shares command state with the channel and corrupts delivery.)
	ch := sub.ChannelWithSubscriptions(redis.WithChannelSize(100))
	subscribed := make(chan struct{})
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				switch m := msg.(type) {
				case *redis.Subscription:
					// Count < 1 is an unsubscribe confirmation (or a
					// re-subscription in progress) — not "live".
					if m.Count >= 1 {
						select {
						case <-subscribed:
						default:
							close(subscribed)
						}
					}
				case *redis.Message:
					s.hear(m)
				}
			}
		}
	}()
	// Order matters: the subscription is live BEFORE the fleet's circuits
	// are read, and both before this replica is ready. A transition published
	// between the two then lands in at least one of them.
	select {
	case <-subscribed:
		s.Load(s.ctx)
	case <-time.After(circuitRedisTimeout):
		// Redis unreachable: nothing is shared, never a request lost. The
		// caller's own tracker still governs its requests, and the resync
		// ticker keeps trying to read the fleet.
		slog.Warn("circuit_sync: subscription not confirmed; circuit state is not shared until it is")
	}
	s.readyOnce.Do(func() { close(s.ready) })
	slog.Info("circuit_sync: sharing circuit state", "channel", CircuitSyncChannel, "instance_id", s.instanceID)

	ticker := time.NewTicker(circuitResyncEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			slog.Info("circuit_sync: stopped")
			return
		case ev := <-s.queue:
			s.persist(ev)
		case <-ticker.C:
			s.Load(s.ctx)
		}
	}
}

// hear applies a transition another replica reported.
func (s *CircuitSync) hear(msg *redis.Message) {
	var ev CircuitEvent
	if json.Unmarshal([]byte(msg.Payload), &ev) != nil {
		return
	}
	if ev.Instance == s.instanceID {
		return
	}
	s.health.ApplyRemote(ev)
}

// persist keeps the record under its key and publishes the transition.
func (s *CircuitSync) persist(ev CircuitEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), circuitRedisTimeout)
	defer cancel()
	key := circuitKeyPrefix + ev.Record.Key
	switch ev.Action {
	case CircuitEventOpen:
		raw, err := json.Marshal(ev.Record)
		if err != nil {
			return
		}
		ttl := time.Until(ev.Record.Until) + circuitRecordGrace
		if ttl < time.Second {
			ttl = time.Second
		}
		if err := s.rdb.SetArgs(ctx, key, raw, redis.SetArgs{TTL: ttl}).Err(); err != nil {
			slog.Debug("circuit_sync: circuit not shared", "key", ev.Record.Key, "error", err)
		}
	case CircuitEventClose:
		if err := s.rdb.Del(ctx, key).Err(); err != nil {
			slog.Debug("circuit_sync: close not shared", "key", ev.Record.Key, "error", err)
		}
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if err := s.rdb.Publish(ctx, CircuitSyncChannel, raw).Err(); err != nil {
		slog.Debug("circuit_sync: transition not published", "key", ev.Record.Key, "action", ev.Action, "error", err)
	}
}

// Stop ends Start's loops.
func (s *CircuitSync) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

var _ CircuitPeer = (*CircuitSync)(nil)
