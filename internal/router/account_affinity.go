package router

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// KV-cache session affinity for plan pools (design §7.1).
//
// Upstream prompt caches are scoped to the account (and model) that served
// the conversation, so a session that hops between the accounts of a pool
// re-warms the cache every time. The handler derives a stable key for the
// session and puts it on the request context; the resolver looks the key up
// to pin the session to the account it last used, and the settlement path
// binds the key to the account that ended up serving the request.
//
// Redis is the primary store so every replica pins a session to the same
// account. When Redis fails the binding is kept in a bounded in-process map
// for a short gap; the binding then holds only within one replica.

// affinityMemCap bounds the in-process fallback.
const affinityMemCap = 16384

var affinityRedisRetryGap = 2 * time.Second

// affinityBindTimeout bounds a detached Bind: a hung Redis must not pile up
// goroutines.
var affinityBindTimeout = 2 * time.Second

func affinityRedisKey(providerID int64, key string) string {
	return "cl:acct_affinity:" + strconv.FormatInt(providerID, 10) + ":" + key
}

// affinityLookupScript reads a binding and renews its sliding TTL only when
// less than half of it is left, so an active session keeps its binding
// without a Redis write on every request.
var affinityLookupScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if v then
  local left = redis.call('TTL', KEYS[1])
  if left < tonumber(ARGV[2]) then redis.call('EXPIRE', KEYS[1], tonumber(ARGV[1])) end
end
return v
`)

// AffinityKey turns a session signal into the key the store is keyed by: a
// short hash of the value, so the raw value (a session id, a user id) never
// reaches Redis and the key length is bounded whatever the client sent.
// prefix names the signal: "sid" (X-Session-ID), "pck" (prompt_cache_key),
// "user" (end-user id) or "caller" (API key + model).
func AffinityKey(prefix, value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return prefix + ":" + hex.EncodeToString(sum[:11])
}

type affinityMemEntry struct {
	key       string
	accountID int64
	expire    time.Time
}

// affinityMem is the in-process fallback: a bounded LRU of bindings with a
// sliding expiry. A hit counts as a use, so under pressure the binding of an
// idle session goes first and an active one keeps its account.
type affinityMem struct {
	mu      sync.Mutex
	binding map[string]*list.Element
	order   list.List // front = most recently used
}

func (m *affinityMem) get(storeKey string, ttl time.Duration, now time.Time) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.binding[storeKey]
	if !ok {
		return 0
	}
	e := el.Value.(*affinityMemEntry)
	if !now.Before(e.expire) {
		m.remove(el)
		return 0
	}
	e.expire = now.Add(ttl)
	m.order.MoveToFront(el)
	return e.accountID
}

func (m *affinityMem) set(storeKey string, accountID int64, ttl time.Duration, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.binding == nil {
		m.binding = make(map[string]*list.Element)
	}
	if el, ok := m.binding[storeKey]; ok {
		e := el.Value.(*affinityMemEntry)
		e.accountID, e.expire = accountID, now.Add(ttl)
		m.order.MoveToFront(el)
		return
	}
	if len(m.binding) >= affinityMemCap {
		// Evict from the back. For a uniform TTL the least recently used
		// binding is also the first to expire, so idle (and long expired)
		// sessions make room before active ones; an occasional mix of TTLs
		// only shifts the order slightly.
		for len(m.binding) >= affinityMemCap {
			m.remove(m.order.Back())
		}
	}
	m.binding[storeKey] = m.order.PushFront(&affinityMemEntry{key: storeKey, accountID: accountID, expire: now.Add(ttl)})
}

func (m *affinityMem) remove(el *list.Element) {
	delete(m.binding, el.Value.(*affinityMemEntry).key)
	m.order.Remove(el)
}

// AccountAffinity stores session → account bindings per provider.
type AccountAffinity struct {
	rdb *redis.Client
	mem affinityMem
	// degradedUntil (unix nanos) is set when Redis fails; until then calls go
	// to memory straight away instead of paying a failing round trip each.
	degradedUntil atomic.Int64
}

// NewAccountAffinity returns the store. A nil *redis.Client keeps it in
// in-process mode for good.
func NewAccountAffinity(rdb *redis.Client) *AccountAffinity {
	return &AccountAffinity{rdb: rdb}
}

// Lookup returns the account a key is bound to on a provider, or 0. A hit
// renews the binding's TTL.
func (a *AccountAffinity) Lookup(ctx context.Context, providerID int64, key string, ttl time.Duration) int64 {
	if a == nil || key == "" || providerID <= 0 {
		return 0
	}
	ttl = normalizeAffinityTTL(ttl)
	if a.useMemory() {
		return a.mem.get(affinityStoreKey(providerID, key), ttl, time.Now())
	}
	v, err := affinityLookupScript.Run(ctx, a.rdb, []string{affinityRedisKey(providerID, key)},
		int(ttl.Seconds()), int(ttl.Seconds()/2)).Result()
	switch {
	case err == nil:
	case errors.Is(err, redis.Nil):
		// An unbound session answers with a nil reply. That is the ordinary
		// first request of every session, not a Redis fault: degrading on it
		// would push the store into in-process mode and log a warning each
		// time.
		return 0
	default:
		if ctx.Err() == nil {
			a.degrade()
			slog.Warn("account affinity: redis read failed, using in-process bindings", "error", err)
		}
		return a.mem.get(affinityStoreKey(providerID, key), ttl, time.Now())
	}
	bound, _ := v.(string)
	id, _ := strconv.ParseInt(strings.TrimSpace(bound), 10, 64)
	return id
}

// Bind pins a key to an account for ttl.
func (a *AccountAffinity) Bind(ctx context.Context, providerID int64, key string, accountID int64, ttl time.Duration) error {
	if a == nil || key == "" || providerID <= 0 || accountID <= 0 {
		return nil
	}
	ttl = normalizeAffinityTTL(ttl)
	if a.useMemory() {
		a.mem.set(affinityStoreKey(providerID, key), accountID, ttl, time.Now())
		return nil
	}
	err := a.rdb.Set(ctx, affinityRedisKey(providerID, key), strconv.FormatInt(accountID, 10), ttl).Err()
	if err != nil {
		if ctx.Err() == nil {
			a.degrade()
			slog.Warn("account affinity: redis write failed, binding in process", "error", err)
		}
		a.mem.set(affinityStoreKey(providerID, key), accountID, ttl, time.Now())
	}
	return err
}

// BindAsync is Bind detached from the request's lifetime: the caller is the
// settlement path, which must not wait on Redis nor lose the binding when the
// client disconnects first.
func (a *AccountAffinity) BindAsync(ctx context.Context, providerID int64, key string, accountID int64, ttl time.Duration) {
	if a == nil || key == "" || providerID <= 0 || accountID <= 0 {
		return
	}
	detached := context.WithoutCancel(ctx)
	go func() {
		bctx, cancel := context.WithTimeout(detached, affinityBindTimeout)
		defer cancel()
		if err := a.Bind(bctx, providerID, key, accountID, ttl); err != nil && bctx.Err() == nil {
			slog.Warn("account affinity: bind failed", "provider_id", providerID, "account_id", accountID, "error", err)
		}
	}()
}

func affinityStoreKey(providerID int64, key string) string {
	return strconv.FormatInt(providerID, 10) + "|" + key
}

// normalizeAffinityTTL clamps a TTL that came from a config the write
// validator did not see (a row edited by hand).
func normalizeAffinityTTL(ttl time.Duration) time.Duration {
	if ttl < time.Second {
		return 30 * time.Second
	}
	if ttl > 24*time.Hour {
		return 24 * time.Hour
	}
	return ttl
}

func (a *AccountAffinity) useMemory() bool {
	return a.rdb == nil || time.Now().UnixNano() < a.degradedUntil.Load()
}

func (a *AccountAffinity) degrade() {
	a.degradedUntil.Store(time.Now().Add(affinityRedisRetryGap).UnixNano())
}

// ── context plumbing ──

type affinityCtxKey struct{}

// ContextWithAffinity carries a session's affinity key into Resolve. The
// key is derived once at the handler entry, before the request body is
// narrowed per candidate. An empty key leaves the context untouched.
func ContextWithAffinity(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, affinityCtxKey{}, key)
}

// AffinityKeyFrom returns the affinity key the request context carries, or ""
// when it has none. Resolve reads it to prefer the bound account; settlement
// reads the same key to bind the account that served the request.
func AffinityKeyFrom(ctx context.Context) string {
	v, _ := ctx.Value(affinityCtxKey{}).(string)
	return v
}
