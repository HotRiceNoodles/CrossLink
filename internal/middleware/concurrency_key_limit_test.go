package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// ownLimitRequest sends a request for a key that carries its own
// concurrency limit.
func ownLimitRequest(r *gin.Engine, keyID int64, orgID string, limit int) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	req.Header.Set("X-Test-Key-Id", strconv.FormatInt(keyID, 10))
	req.Header.Set("X-Test-Key-Org", orgID)
	req.Header.Set("X-Test-Key-Concurrency", strconv.Itoa(limit))
	r.ServeHTTP(w, req)
	return w
}

func TestTenantConcurrencyLimit_KeyOwnLimit(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	pool := newHoldingPool()
	// The deployment sets no per-key limit: only a key's own limit applies.
	r := tenantRouter(TenantConcurrencyLimit(10, 0, 0), pool.handle)

	go func() { pool.results <- ownLimitRequest(r, 11, "7", 1).Code }()
	pool.awaitParked(t, 1)

	// The same key's second request is refused, not queued.
	w := ownLimitRequest(r, 11, "7", 1)
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Contains(t, w.Body.String(), "for this key")

	// Another key with its own limit has its own count.
	go func() { pool.results <- ownLimitRequest(r, 12, "8", 1).Code }()
	pool.awaitParked(t, 2)

	pool.finish(t, 2)
	assert.Equal(t, http.StatusOK, ownLimitRequest(r, 11, "7", 1).Code, "slots are given back")
}

func TestTenantConcurrencyLimit_KeyWithoutOwnLimitFollowsDeployment(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	pool := newHoldingPool()
	// perKey = 1 at the deployment; both keys carry no limit of their own.
	r := tenantRouter(TenantConcurrencyLimit(10, 1, 0), pool.handle)

	go func() { pool.results <- ownLimitRequest(r, 11, "7", 0).Code }()
	pool.awaitParked(t, 1)
	assert.Equal(t, http.StatusTooManyRequests, ownLimitRequest(r, 11, "7", 0).Code)
	pool.finish(t, 1)

	// A key's own limit can also be looser than the deployment's.
	pool2 := newHoldingPool()
	r2 := tenantRouter(TenantConcurrencyLimit(10, 1, 0), pool2.handle)
	go func() { pool2.results <- ownLimitRequest(r2, 12, "8", 2).Code }()
	pool2.awaitParked(t, 1)
	go func() { pool2.results <- ownLimitRequest(r2, 12, "8", 2).Code }()
	pool2.awaitParked(t, 2)
	pool2.finish(t, 2)
}
