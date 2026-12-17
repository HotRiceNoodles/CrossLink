package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/crosslink/internal/loopthrottle"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// enableLoopThrottle switches throttling on for one test; the tests that set
// a throttle key rely on it, the rest of the suite must see it off.
func enableLoopThrottle(t *testing.T) {
	t.Helper()
	loopthrottle.SetEnabled(true)
	t.Cleanup(func() { loopthrottle.SetEnabled(false) })
}

// The loop scanner (commercial overlay) sets loopthrottle:key:<id> on keys it
// caught repeating the same request; the key-level RPM limiter honors it inside
// the same Lua call (no extra Redis round trip). The community build never has
// the key, so its behavior must stay byte-identical — covered by the untouched
// tests above plus TestRateLimit_LoopThrottle_AbsentKeyUnchanged here.

func TestRateLimit_LoopThrottle_LowersLimitAndRejects(t *testing.T) {
	enableLoopThrottle(t)
	rdb, _ := setupTestRedis(t)
	apiKey := &model.APIKey{ID: 1, RPMLimit: 10}
	require.NoError(t, rdb.Set(context.Background(), loopthrottle.Key(1), 2, 90*time.Second).Err())

	r := setupRLRouter(RateLimit(rdb, 60, nil, nil), apiKey, 1, nil)

	assert.NotEqual(t, http.StatusTooManyRequests, makeRequest(r).Code, "throttle cap 2 lets the first two through")
	assert.NotEqual(t, http.StatusTooManyRequests, makeRequest(r).Code)

	w := makeRequest(r)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "2", w.Header().Get("X-RateLimit-Limit"), "the effective limit is the throttled value")
	assert.Equal(t, "0", w.Header().Get("X-RateLimit-Remaining"))

	retryAfter, err := strconv.Atoi(w.Header().Get("Retry-After"))
	require.NoError(t, err, "Retry-After must be numeric: %q", w.Header().Get("Retry-After"))
	assert.Greater(t, retryAfter, 0, "Retry-After names the throttle window's remaining seconds")
	assert.LessOrEqual(t, retryAfter, 91, "no more than the throttle TTL")

	var body struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	assert.Equal(t, "loop_throttled", body.ErrorCode)
}

// The gateway envelope (/v1) carries the type inside error: the official SDKs
// surface error.type, so loop_throttled must ride there too. The rejection
// also pins error_type on the context, which is what the usage ledger reads —
// otherwise the row would say rate_limit like an ordinary key RPM limit.
func TestRateLimit_LoopThrottle_GatewayEnvelopeCarriesType(t *testing.T) {
	enableLoopThrottle(t)
	rdb, _ := setupTestRedis(t)
	apiKey := &model.APIKey{ID: 1, RPMLimit: 10}
	require.NoError(t, rdb.Set(context.Background(), loopthrottle.Key(1), 1, 60*time.Second).Err())

	gin.SetMode(gin.TestMode)
	r := gin.New()
	pinned := ""
	r.Use(func(c *gin.Context) {
		c.Set("api_key_id", int64(1))
		c.Set("api_key", apiKey)
		c.Next()
		pinned = c.GetString("error_type")
	})
	r.Use(RateLimit(rdb, 60, nil, nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	makeReq := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return w
	}
	assert.NotEqual(t, http.StatusTooManyRequests, makeReq().Code)

	w := makeReq()
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	assert.Equal(t, "loop_throttled", body.Error.Type)
	assert.Equal(t, "loop_throttled", body.Error.Code)
	assert.NotEmpty(t, body.Error.Message)
	assert.Equal(t, "loop_throttled", pinned, "the ledger reads the pinned type, not the 429 bucket")
}

// A throttle value above the key's own RPM limit never widens the cap: the
// configured limit stays binding and a rejection stays a plain rate limit.
func TestRateLimit_LoopThrottle_DoesNotWiden(t *testing.T) {
	enableLoopThrottle(t)
	rdb, _ := setupTestRedis(t)
	apiKey := &model.APIKey{ID: 1, RPMLimit: 3}
	require.NoError(t, rdb.Set(context.Background(), loopthrottle.Key(1), 100, 90*time.Second).Err())

	r := setupRLRouter(RateLimit(rdb, 60, nil, nil), apiKey, 1, nil)

	for i := 0; i < 3; i++ {
		assert.NotEqual(t, http.StatusTooManyRequests, makeRequest(r).Code)
	}
	w := makeRequest(r)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "3", w.Header().Get("X-RateLimit-Limit"), "the configured limit is unchanged")
	var body struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	assert.Equal(t, "rate_limit_error", body.ErrorCode, "a throttle above the cap does not relabel the rejection")
}

// Without a throttle key the key-level limiter behaves exactly as before.
func TestRateLimit_LoopThrottle_AbsentKeyUnchanged(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	apiKey := &model.APIKey{ID: 1, RPMLimit: 2}
	r := setupRLRouter(RateLimit(rdb, 60, nil, nil), apiKey, 1, nil)

	makeRequest(r)
	makeRequest(r)
	w := makeRequest(r)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "2", w.Header().Get("X-RateLimit-Limit"))
	var body struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	assert.Equal(t, "rate_limit_error", body.ErrorCode)
}

// A key without an RPM limit of its own is bound by the throttle alone.
func TestRateLimit_LoopThrottle_BindsKeysWithoutOwnRPM(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	enableLoopThrottle(t)
	apiKey := &model.APIKey{ID: 7} // RPMLimit 0
	require.NoError(t, rdb.Set(context.Background(), loopthrottle.Key(7), 2, 90*time.Second).Err())
	r := setupRLRouter(RateLimit(rdb, 60, nil, nil), apiKey, 7, nil)

	assert.NotEqual(t, http.StatusTooManyRequests, makeRequest(r).Code)
	assert.NotEqual(t, http.StatusTooManyRequests, makeRequest(r).Code)
	w := makeRequest(r)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "2", w.Header().Get("X-RateLimit-Limit"))
	var body struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	assert.Equal(t, "loop_throttled", body.ErrorCode)
}

// While throttling is off a key without an RPM limit of its own is not
// checked at all — not even against a throttle key still to expire — so the
// limiter costs nothing extra for it.
func TestRateLimit_LoopThrottle_OffLeavesKeysWithoutOwnRPMAlone(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	ctx := context.Background()
	apiKey := &model.APIKey{ID: 7}
	require.NoError(t, rdb.Set(ctx, loopthrottle.Key(7), 1, 90*time.Second).Err())
	r := setupRLRouter(RateLimit(rdb, 60, nil, nil), apiKey, 7, nil)

	for i := 0; i < 3; i++ {
		w := makeRequest(r)
		assert.NotEqual(t, http.StatusTooManyRequests, w.Code)
	}
	// The global limiter shares the key name and counts once per request; a
	// second increment per request would mean the throttle path ran too.
	assert.Equal(t, "3", rdb.Get(ctx, "ratelimit:key:7").Val(), "only the global limiter touched the counter")
	assert.Equal(t, int64(0), rdb.Exists(ctx, loopthrottle.RPMKey(7)).Val(), "no throttle counter was touched")
}

// Off means off for keys with an RPM limit too: a throttle key still to
// expire stops binding the moment throttling is switched off.
func TestRateLimit_LoopThrottle_OffStopsHonoringStaleKeys(t *testing.T) {
	rdb, _ := setupTestRedis(t)
	apiKey := &model.APIKey{ID: 1, RPMLimit: 5}
	require.NoError(t, rdb.Set(context.Background(), loopthrottle.Key(1), 1, 90*time.Second).Err())
	r := setupRLRouter(RateLimit(rdb, 60, nil, nil), apiKey, 1, nil)

	for i := 0; i < 3; i++ {
		w := makeRequest(r)
		assert.NotEqual(t, http.StatusTooManyRequests, w.Code)
		assert.Equal(t, "5", w.Header().Get("X-RateLimit-Limit"))
	}
}
