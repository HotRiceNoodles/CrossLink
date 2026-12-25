package middleware

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// An address is refused by two counts, one Redis key each:
//
//	auth_fail_bad:<addr>            the digests of the DIFFERENT credentials the
//	                                address had rejected in the window. Its size
//	                                reaching maxFailures refuses the address: that
//	                                many wrong keys is a spray. Nothing clears it
//	                                but the window — not even a success (see
//	                                clearAuthFailuresAfterSuccess).
//	auth_fail_cred:<addr>:<digest>  the failures of ONE credential here. Past
//	                                authFailPairLimit only that credential is
//	                                refused, until authFailPairWindow has passed
//	                                since its last failure: a tight loop on a
//	                                revoked key stops costing a lookup per
//	                                request, and a key fixed in the meantime is
//	                                let through as soon as the loop pauses — or
//	                                as soon as it succeeds, which clears its count.
//
// The address used to count every failure, so one revoked key left in one
// batch job locked out the whole office behind that NAT — and relocked it
// with every run. Counting distinct credentials tells a stale cron job (one
// credential, however often) from someone trying keys.
const defaultAuthFailPrefix = "auth_fail:"

// authFailPairLimit is how many times in a row one credential may fail from
// one address before it alone is refused; the window restarts with every
// failure (authFailPairWindow).
const (
	authFailPairLimit  = 5
	authFailPairWindow = time.Minute
)

// ctxAuthFailPair is how often this request's own credential has failed from
// this address; the success path clears the pair only when there is one.
const ctxAuthFailPair = "auth_fail_pair"

// authFailRecordScript notes one rejected credential and returns how many
// distinct credentials the address has had rejected. Recording is the sole
// responsibility of RecordAuthFailure; AuthFailureLimit only reads.
var authFailRecordScript = redis.NewScript(`
	redis.call('SADD', KEYS[1], ARGV[2])
	if redis.call('TTL', KEYS[1]) < 0 then
		redis.call('EXPIRE', KEYS[1], ARGV[1])
	end
	redis.call('INCR', KEYS[2])
	redis.call('EXPIRE', KEYS[2], ARGV[3])
	return redis.call('SCARD', KEYS[1])
`)

// authFailCheckScript answers, in one round trip, the two counts the limiter
// is decided on: the distinct credentials the address had rejected, and how
// often this request's own credential failed here. The third value is the
// seconds until the count that refuses expires, 0 when nothing does — the
// TTL is only read when it is about to be sent as Retry-After.
var authFailCheckScript = redis.NewScript(`
	local bad = redis.call('SCARD', KEYS[1])
	local pair = 0
	if #KEYS > 1 then
		pair = tonumber(redis.call('GET', KEYS[2]) or '0')
	end
	if bad >= tonumber(ARGV[1]) then
		return {bad, pair, redis.call('TTL', KEYS[1])}
	end
	if #KEYS > 1 and pair >= tonumber(ARGV[2]) then
		return {bad, pair, redis.call('TTL', KEYS[2])}
	end
	return {bad, pair, 0}
`)

func authFailBadKey(keyPrefix, addr string) string {
	if keyPrefix == "" {
		keyPrefix = defaultAuthFailPrefix
	}
	return keyPrefix + "bad:" + addr
}

func authFailCredKey(keyPrefix, addr, digest string) string {
	if keyPrefix == "" {
		keyPrefix = defaultAuthFailPrefix
	}
	return keyPrefix + "cred:" + addr + ":" + digest
}

// authFailPairFallbackKey is the in-process twin of authFailCredKey; the
// "fallback:" prefix keeps it apart from the address buckets.
func authFailPairFallbackKey(keyPrefix, addr, digest string) string {
	return "fallback:" + authFailCredKey(keyPrefix, addr, digest)
}

// credentialDigest identifies a credential in a limiter key without putting
// the credential there. An unnamed credential is a new one every time:
// callers that cannot say which credential failed keep the "every failure
// counts" behaviour.
func credentialDigest(credential string) string {
	if credential == "" {
		return unnamedDigest()
	}
	return limiterDigest(credential)
}

// limiterDigest stands a string up in a limiter key without putting the
// string there: fixed-size, and free of the separators keys are made of.
func limiterDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

var unnamedDigestSeq atomic.Uint64

func unnamedDigest() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixNano()))
		binary.BigEndian.PutUint64(b[8:], unnamedDigestSeq.Add(1))
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// ── Audit item 10: Redis-independent fallback ──
//
// AuthFailureLimit used to fail fully OPEN on a Redis error (and do nothing
// at all when Redis was not configured): the credential check still worked,
// but the failure-throttling layer vanished exactly when the shared state
// store was down. The in-process buckets below mirror both Redis counts with
// the same window semantics, per process: RecordAuthFailure ALWAYS records
// in them (Redis too, when reachable), ClearAuthFailures ALWAYS resets the
// address, and AuthFailureLimit consults them whenever Redis is unavailable
// or errors. An attacker must now also defeat every gateway process's local
// state.
type authFailBucket struct {
	count     int                 // pair buckets: failures of one credential
	windowEnd time.Time           // address buckets: end of the window the digests belong to; pair buckets: end of the window, moved by every failure
	seen      map[string]struct{} // address buckets: the digests already counted
}

type authFailFallbackStore struct {
	mu      sync.Mutex
	buckets map[string]*authFailBucket
	digests int // digests held across the address buckets
}

// Bounded memory: over either bound the store is reset wholesale — Redis,
// the real counter, is unaffected.
const (
	authFailFallbackMaxEntries = 100_000
	authFailFallbackMaxDigests = 200_000
	authFailFallbackMaxPerAddr = 64 // beyond any plausible maxFailures
)

var authFailFallback = &authFailFallbackStore{buckets: make(map[string]*authFailBucket)}

func (s *authFailFallbackStore) resetIfFull() {
	if len(s.buckets) >= authFailFallbackMaxEntries || s.digests >= authFailFallbackMaxDigests {
		s.buckets = make(map[string]*authFailBucket)
		s.digests = 0
	}
}

// record notes a rejected credential for the address and returns how many
// distinct credentials it has had rejected in its window.
func (s *authFailFallbackStore) record(addr, digest string, window time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetIfFull()
	now := time.Now()
	b, ok := s.buckets[addr]
	if !ok || now.After(b.windowEnd) {
		if ok {
			s.digests -= len(b.seen)
		}
		b = &authFailBucket{windowEnd: now.Add(window), seen: make(map[string]struct{})}
		s.buckets[addr] = b
	}
	if _, counted := b.seen[digest]; !counted && len(b.seen) < authFailFallbackMaxPerAddr {
		b.seen[digest] = struct{}{}
		s.digests++
	}
	return len(b.seen)
}

// pairIncr counts a failure of one credential at the address and returns the
// running count. The window restarts with every failure.
func (s *authFailFallbackStore) pairIncr(key string, window time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetIfFull()
	now := time.Now()
	b, ok := s.buckets[key]
	if !ok || now.After(b.windowEnd) {
		b = &authFailBucket{}
		s.buckets[key] = b
	}
	b.windowEnd = now.Add(window)
	b.count++
	return b.count
}

// pair is the recorded failures of one credential at the address.
func (s *authFailFallbackStore) pair(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[key]
	if !ok || time.Now().After(b.windowEnd) {
		return 0
	}
	return b.count
}

// distinct is how many different credentials the address has had rejected.
func (s *authFailFallbackStore) distinct(addr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[addr]
	if !ok || b.seen == nil || time.Now().After(b.windowEnd) {
		return 0
	}
	return len(b.seen)
}

// remaining is how long the bucket at key still counts.
func (s *authFailFallbackStore) remaining(key string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[key]
	if !ok {
		return 0
	}
	if d := time.Until(b.windowEnd); d > 0 {
		return d
	}
	return 0
}

func (s *authFailFallbackStore) clear(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.buckets[key]; ok {
		s.digests -= len(b.seen)
		delete(s.buckets, key)
	}
}

// authFailWarnAt throttles the Redis-degraded warn to one line per minute —
// alerting must be observable, not log-flooding (audit item 10).
var authFailWarnAt atomic.Int64

func warnAuthFailRedis(err error) {
	now := time.Now().UnixMilli()
	last := authFailWarnAt.Load()
	if now-last < 60_000 {
		return
	}
	if authFailWarnAt.CompareAndSwap(last, now) {
		slog.Warn("auth-failure limiter: Redis unavailable — serving from in-process fallback counters", "error", err)
	}
}

// AuthFailureLimit refuses an address once it has had too many DIFFERENT
// credentials rejected, and one credential once it has failed too often from
// one address. Read-only: it records nothing, so legit requests are never
// counted as failures — RecordAuthFailure does, on the failure path. Mount it
// BEFORE the Auth middleware so refused requests never reach the credential
// check (audit item 10).
func AuthFailureLimit(rdb *redis.Client, maxFailures int, window time.Duration, keyPrefix string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if maxFailures <= 0 {
			c.Next()
			return
		}
		addr := rateLimitAddr(c.ClientIP())
		digest, pairKey := "", ""
		if credential := extractAPIKey(c); credential != "" {
			digest = credentialDigest(credential)
			pairKey = authFailPairFallbackKey(keyPrefix, addr, digest)
		}

		// No Redis, or Redis down (audit item 10): the per-process fallback
		// still throttles.
		refusedByFallback := func() bool {
			if pairKey != "" && authFailFallback.pair(pairKey) >= authFailPairLimit {
				tooManyAuthFailures(c, "too many failed authentication attempts with this key", authFailFallback.remaining(pairKey))
				return true
			}
			if authFailFallback.distinct(addr) >= maxFailures {
				tooManyAuthFailures(c, "too many failed authentication attempts", authFailFallback.remaining(addr))
				return true
			}
			return false
		}
		if rdb == nil {
			if refusedByFallback() {
				return
			}
			c.Next()
			return
		}

		keys := []string{authFailBadKey(keyPrefix, addr)}
		if digest != "" {
			keys = append(keys, authFailCredKey(keyPrefix, addr, digest))
		}
		reply, err := authFailCheckScript.Run(c.Request.Context(), rdb, keys, maxFailures, authFailPairLimit).Int64Slice()
		if err != nil {
			warnAuthFailRedis(err)
			if refusedByFallback() {
				return
			}
			c.Next()
			return
		}
		bad, pair, retryAfter := reply[0], reply[1], reply[2]
		// Remembered for the success path (clearAuthFailuresAfterSuccess): a
		// Redis error leaves it unset — the count is then unknown.
		c.Set(ctxAuthFailPair, int(pair))
		if pair >= authFailPairLimit {
			tooManyAuthFailures(c, "too many failed authentication attempts with this key", time.Duration(retryAfter)*time.Second)
			return
		}
		if bad >= int64(maxFailures) {
			tooManyAuthFailures(c, "too many failed authentication attempts", time.Duration(retryAfter)*time.Second)
			return
		}
		c.Next()
	}
}

func tooManyAuthFailures(c *gin.Context, message string, retryAfter time.Duration) {
	if retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(int((retryAfter+time.Second-1)/time.Second)))
	}
	writeGatewayError(c, http.StatusTooManyRequests, "rate_limit_error", message)
}

// RecordAuthFailure notes one rejected credential for the address, in Redis
// and in the in-process fallback. This is the single recorder; call it only
// when authentication actually failed. credential is the key as presented —
// it is stored digested, never itself; pass "" when the caller cannot tell.
func RecordAuthFailure(rdb *redis.Client, ip, credential string, window time.Duration, keyPrefix string) {
	addr := rateLimitAddr(ip)
	digest := credentialDigest(credential)
	authFailFallback.record(addr, digest, window)
	authFailFallback.pairIncr(authFailPairFallbackKey(keyPrefix, addr, digest), authFailPairWindow)
	if rdb == nil {
		return
	}
	authFailRecordScript.Run(context.Background(), rdb,
		[]string{authFailBadKey(keyPrefix, addr), authFailCredKey(keyPrefix, addr, digest)},
		int(window.Seconds()), digest, int(authFailPairWindow.Seconds()))
}

// ClearAuthFailures forgets the credentials an address had rejected, in Redis
// and in the in-process fallback. An explicit reset (tests, an operator
// unblocking an address) — a request that authenticates no longer calls it,
// see clearAuthFailuresAfterSuccess. A single credential's own count is not
// touched: it expires with its minute.
func ClearAuthFailures(rdb *redis.Client, ip string, keyPrefix string) {
	addr := rateLimitAddr(ip)
	authFailFallback.clear(addr)
	if rdb == nil {
		return
	}
	rdb.Del(context.Background(), authFailBadKey(keyPrefix, addr))
}
