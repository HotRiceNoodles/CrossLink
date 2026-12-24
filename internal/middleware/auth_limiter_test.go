package middleware

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// ctxBG returns a background context for ad-hoc redis reads in tests.
func ctxBG() context.Context { return context.Background() }

// limiterOnly mounts nothing but the failure limiter: whatever passes it
// answers 200, so a test sees the limiter's verdict alone.
type limiterProbe func(ip, credential string) (code int, retryAfter int)

func limiterOnly(rdb *redis.Client, maxFailures int) limiterProbe {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AuthFailureLimit(rdb, maxFailures, time.Minute, ""))
	r.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	return func(ip, credential string) (int, int) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = net.JoinHostPort(ip, "1000") // brackets an IPv6 address
		if credential != "" {
			req.Header.Set("x-api-key", credential)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		after, _ := strconv.Atoi(w.Header().Get("Retry-After"))
		return w.Code, after
	}
}

// resetFallback clears the in-process fallback between tests (shared state).
func resetFallback() {
	authFailFallback.mu.Lock()
	authFailFallback.buckets = map[string]*authFailBucket{}
	authFailFallback.digests = 0
	authFailFallback.mu.Unlock()
}

// The check path never records: requests that merely pass the limiter leave
// the address without failures on record. RecordAuthFailure is the sole
// recorder, and it counts a credential once however often it fails.
func TestAuthFailureLimit_CheckPathRecordsNothing(t *testing.T) {
	resetFallback()
	rdb, _ := setupTestRedis(t)
	probe := limiterOnly(rdb, 5)

	for i := 0; i < 3; i++ {
		if code, _ := probe("127.0.0.1", ""); code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i, code)
		}
	}
	if n, _ := rdb.SCard(ctxBG(), "auth_fail:bad:127.0.0.1").Result(); n != 0 {
		t.Fatalf("passing requests must not record failures, address shows %d", n)
	}

	RecordAuthFailure(rdb, "127.0.0.1", "key-a", time.Minute, "")
	RecordAuthFailure(rdb, "127.0.0.1", "key-b", time.Minute, "")
	RecordAuthFailure(rdb, "127.0.0.1", "key-a", time.Minute, "")
	if n, _ := rdb.SCard(ctxBG(), "auth_fail:bad:127.0.0.1").Result(); n != 2 {
		t.Fatalf("two different credentials (one twice) must count as 2, got %d", n)
	}
}

// Many different wrong keys from one address is a spray: the address is
// refused, whatever it presents next, until the window ends.
func TestAuthFailureLimit_SprayLocksTheAddress(t *testing.T) {
	resetFallback()
	rdb, mr := setupTestRedis(t)
	probe := limiterOnly(rdb, 3)

	for _, key := range []string{"wrong-1", "wrong-2", "wrong-3"} {
		RecordAuthFailure(rdb, "10.0.0.9", key, time.Minute, "")
	}
	code, retryAfter := probe("10.0.0.9", "")
	if code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after %d distinct bad keys, got %d", 3, code)
	}
	if retryAfter <= 0 || retryAfter > 60 {
		t.Fatalf("the refusal must say how long it lasts, Retry-After = %d", retryAfter)
	}
	if ttl := mr.TTL("auth_fail:bad:10.0.0.9"); ttl <= 0 {
		t.Fatalf("expected the record to have a TTL, got %v", ttl)
	}
}

// One revoked key in a batch job must not take the whole office behind that
// address down with it: however often it fails, it is one credential. It is
// refused on its own after a few tries, and only until a minute has passed
// since its last failure.
func TestAuthFailureLimit_StaleKeyDoesNotLockTheAddress(t *testing.T) {
	resetFallback()
	rdb, mr := setupTestRedis(t)
	probe := limiterOnly(rdb, 3)

	for i := 0; i < 10; i++ {
		RecordAuthFailure(rdb, "10.0.0.10", "revoked-key", time.Minute, "")
	}
	if code, _ := probe("10.0.0.10", "another-key"); code != http.StatusOK {
		t.Fatalf("the address has one bad credential, not three: other keys must pass, got %d", code)
	}
	code, retryAfter := probe("10.0.0.10", "revoked-key")
	if code != http.StatusTooManyRequests || retryAfter <= 0 || retryAfter > 60 {
		t.Fatalf("the stale key itself must be refused for under a minute, got %d Retry-After %d", code, retryAfter)
	}

	// Every further failure restarts its minute; once the loop stops, the
	// key goes through again — a key fixed in the meantime is not held back.
	mr.FastForward(30 * time.Second)
	RecordAuthFailure(rdb, "10.0.0.10", "revoked-key", time.Minute, "")
	mr.FastForward(45 * time.Second)
	if code, _ := probe("10.0.0.10", "revoked-key"); code != http.StatusTooManyRequests {
		t.Fatalf("the refusal must last a minute past the last failure, got %d", code)
	}
	mr.FastForward(16 * time.Second)
	if code, _ := probe("10.0.0.10", "revoked-key"); code != http.StatusOK {
		t.Fatalf("the refusal must end a minute after the last failure, got %d", code)
	}
}

// A success from the address forgets its rejected credentials.
func TestClearAuthFailures(t *testing.T) {
	resetFallback()
	rdb, _ := setupTestRedis(t)

	RecordAuthFailure(rdb, "1.2.3.4", "key-a", time.Minute, "")
	RecordAuthFailure(rdb, "1.2.3.4", "key-b", time.Minute, "")
	ClearAuthFailures(rdb, "1.2.3.4", "")
	if exists, _ := rdb.Exists(ctxBG(), "auth_fail:bad:1.2.3.4").Result(); exists != 0 {
		t.Fatalf("the address's rejected credentials must be cleared")
	}
}

// A digest stands in for the credential in a key: the same credential is the
// same digest, an unnamed one is new every time, and none can break a key.
func TestCredentialDigest(t *testing.T) {
	// Two separate calls per case: the property under test is that calling
	// the function again gives the same digest (named) or a fresh one
	// (unnamed), not that one value equals itself.
	namedA, namedB := credentialDigest("sk-abc"), credentialDigest("sk-abc")
	if namedA != namedB {
		t.Fatal("the same credential must give the same digest")
	}
	unnamedA, unnamedB := credentialDigest(""), credentialDigest("")
	if unnamedA == unnamedB {
		t.Fatal("an unnamed credential must count as a new one every time")
	}
	for _, d := range []string{credentialDigest("sk-abc"), credentialDigest("a:key with:colons"), credentialDigest("")} {
		if len(d) != 22 || strings.ContainsAny(d, ":/ \n") {
			t.Fatalf("digest %q is not a fixed-size, key-safe token", d)
		}
	}
}

// An IPv6 address counts under its /64 here too.
func TestAuthFailureLimit_IPv6CountsTheSlash64(t *testing.T) {
	resetFallback()
	rdb, _ := setupTestRedis(t)
	probe := limiterOnly(rdb, 3)

	for _, key := range []string{"wrong-1", "wrong-2", "wrong-3"} {
		RecordAuthFailure(rdb, "2001:db8:aa:bb::1", key, time.Minute, "")
	}
	if code, _ := probe("2001:db8:aa:bb::ffff:9.9.9.9", "some-key"); code != http.StatusTooManyRequests {
		t.Fatalf("another address in the same /64 must be refused too, got %d", code)
	}
	if code, _ := probe("2001:db8:aa:bc::1", "some-key"); code != http.StatusOK {
		t.Fatalf("the next /64 is another client, got %d", code)
	}
}

// ── Audit item 10: Redis-independent fallback ──

// Without any Redis configured, the fallback alone still tells the two
// apart: one stale key never locks the address, three different keys do.
func TestAuthFailureLimit_NoRedisSprayLocksAndStaleKeyDoesNot(t *testing.T) {
	resetFallback()
	probe := limiterOnly(nil, 3)

	for i := 0; i < 10; i++ {
		RecordAuthFailure(nil, "10.8.8.8", "revoked-key", time.Minute, "")
	}
	if code, _ := probe("10.8.8.8", "another-key"); code != http.StatusOK {
		t.Fatalf("one stale key must not lock the address, got %d", code)
	}
	if code, _ := probe("10.8.8.8", "revoked-key"); code != http.StatusTooManyRequests {
		t.Fatalf("the stale key itself must be refused, got %d", code)
	}
	RecordAuthFailure(nil, "10.8.8.8", "wrong-2", time.Minute, "")
	RecordAuthFailure(nil, "10.8.8.8", "wrong-3", time.Minute, "")
	if code, _ := probe("10.8.8.8", "another-key"); code != http.StatusTooManyRequests {
		t.Fatalf("no-Redis deployment must still refuse a spray, got %d", code)
	}
}

// With Redis DOWN, the per-process fallback still throttles, and a cleared
// address is unblocked (no permanent lockout from stale local state).
func TestAuthFailureLimit_RedisDownFallsBackInProcess(t *testing.T) {
	resetFallback()
	rdb, mr := setupTestRedis(t)
	mr.Close() // kill Redis — every rdb call now errors
	probe := limiterOnly(rdb, 3)

	if code, _ := probe("10.9.9.9", "key"); code != http.StatusOK {
		t.Fatalf("clean address should pass, got %d", code)
	}
	RecordAuthFailure(rdb, "10.9.9.9", "wrong-1", time.Minute, "") // recorded in the fallback too
	RecordAuthFailure(rdb, "10.9.9.9", "wrong-2", time.Minute, "")
	if code, _ := probe("10.9.9.9", "key"); code != http.StatusOK {
		t.Fatalf("below threshold should pass, got %d", code)
	}
	RecordAuthFailure(rdb, "10.9.9.9", "wrong-3", time.Minute, "")
	if code, _ := probe("10.9.9.9", "key"); code != http.StatusTooManyRequests {
		t.Fatalf("threshold reached with Redis down must 429 via fallback, got %d", code)
	}
	ClearAuthFailures(rdb, "10.9.9.9", "")
	if code, _ := probe("10.9.9.9", "key"); code != http.StatusOK {
		t.Fatalf("cleared address must be unblocked (also in fallback), got %d", code)
	}
}

// The fallback window expires: stale buckets must not block forever.
func TestAuthFailureLimit_FallbackWindowExpires(t *testing.T) {
	resetFallback()
	authFailFallback.mu.Lock()
	authFailFallback.buckets["10.7.7.7"] = &authFailBucket{
		windowEnd: time.Now().Add(-time.Second),
		seen:      map[string]struct{}{"a": {}, "b": {}, "c": {}},
	}
	authFailFallback.mu.Unlock()

	if code, _ := limiterOnly(nil, 3)("10.7.7.7", "key"); code != http.StatusOK {
		t.Fatalf("expired fallback bucket must not block, got %d", code)
	}
}

// The fallback's memory is bounded: past the digest bound the store is reset
// wholesale, as it is past the address bound.
func TestAuthFailureLimit_FallbackStoreIsBounded(t *testing.T) {
	resetFallback()
	for i := 0; i < authFailFallbackMaxPerAddr+20; i++ {
		RecordAuthFailure(nil, "10.6.6.6", "key-"+strconv.Itoa(i), time.Minute, "")
	}
	if n := authFailFallback.distinct("10.6.6.6"); n != authFailFallbackMaxPerAddr {
		t.Fatalf("one address keeps at most %d digests, got %d", authFailFallbackMaxPerAddr, n)
	}

	authFailFallback.mu.Lock()
	authFailFallback.digests = authFailFallbackMaxDigests
	authFailFallback.mu.Unlock()
	RecordAuthFailure(nil, "10.5.5.5", "key", time.Minute, "")
	if n := authFailFallback.distinct("10.6.6.6"); n != 0 {
		t.Fatalf("past the digest bound the store must be reset, old address still shows %d", n)
	}
}

// Audit item 10 (ordering): the limiter must run BEFORE the credential check —
// a refused address gets 429 without the Auth middleware ever executing.
func TestAuthFailureLimit_MountedBeforeAuth(t *testing.T) {
	resetFallback()
	rdb, _ := setupTestRedis(t)

	authReached := false
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// Same order as gwGroup/usageGroup/ragGroup after the fix.
	r.Use(AuthFailureLimit(rdb, 3, time.Minute, ""))
	r.Use(func(c *gin.Context) {
		authReached = true // stands in for Auth: must NOT run for refused requests
		c.Status(http.StatusOK)
	})

	for _, key := range []string{"wrong-1", "wrong-2", "wrong-3"} {
		RecordAuthFailure(rdb, "10.6.6.6", key, time.Minute, "")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.6.6.6:1000"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("refused address must get 429, got %d", w.Code)
	}
	if authReached {
		t.Fatal("credential check must not execute for a refused address (limiter must precede Auth)")
	}
}
