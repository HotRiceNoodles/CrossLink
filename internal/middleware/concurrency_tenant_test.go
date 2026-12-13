package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// Audit #18: the gateway's concurrency limiter knew one pool for the whole
// instance, so a single API key could hold every slot and starve all others.

// tenantRouter serves a gateway route behind limiter for the API key named
// in the X-Test-Key-Id / X-Test-Key-Org headers, then hands the request to
// last. A real /v1 path matters: refusals are shaped for the route's protocol.
func tenantRouter(limiter gin.HandlerFunc, last gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		id, err := strconv.ParseInt(c.GetHeader("X-Test-Key-Id"), 10, 64)
		if err != nil {
			return // no key: the configuration master key
		}
		key := &model.APIKey{ID: id}
		if org, err := strconv.ParseInt(c.GetHeader("X-Test-Key-Org"), 10, 64); err == nil {
			key.OrgID = &org
		}
		if own, err := strconv.Atoi(c.GetHeader("X-Test-Key-Concurrency")); err == nil {
			key.ConcurrencyLimit = own
		}
		c.Set("api_key", key)
	}, limiter, last)
	r.GET("/v1/chat/completions", func(*gin.Context) {})
	return r
}

// keyedRequest sends a request for the given key (orgID "" = key without an
// organization; keyID 0 = no API key at all, the configuration master key).
func keyedRequest(r *gin.Engine, keyID int64, orgID string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	if keyID != 0 {
		req.Header.Set("X-Test-Key-Id", strconv.FormatInt(keyID, 10))
	}
	if orgID != "" {
		req.Header.Set("X-Test-Key-Org", orgID)
	}
	r.ServeHTTP(w, req)
	return w
}

// holdingPool is a final handler that parks every request until release and
// counts how many are parked.
type holdingPool struct {
	mu      sync.Mutex
	parked  int
	release chan struct{}
	results chan int
}

func newHoldingPool() *holdingPool {
	return &holdingPool{release: make(chan struct{}), results: make(chan int, 32)}
}

func (p *holdingPool) handle(c *gin.Context) {
	p.mu.Lock()
	p.parked++
	p.mu.Unlock()
	<-p.release
	p.mu.Lock()
	p.parked--
	p.mu.Unlock()
	c.Status(http.StatusOK)
}

func (p *holdingPool) start(r *gin.Engine, keyID int64, orgID string) {
	go func() { p.results <- keyedRequest(r, keyID, orgID).Code }()
}

func (p *holdingPool) awaitParked(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		p.mu.Lock()
		got := p.parked
		p.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t.Fatalf("%d requests parked, want %d", p.parked, n)
}

func (p *holdingPool) finish(t *testing.T, n int) {
	t.Helper()
	close(p.release)
	for i := 0; i < n; i++ {
		select {
		case code := <-p.results:
			assert.Equal(t, http.StatusOK, code)
		case <-time.After(2 * time.Second):
			t.Fatal("an admitted request never finished")
		}
	}
}

func TestTenantConcurrencyLimit_PerKey(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	pool := newHoldingPool()
	r := tenantRouter(TenantConcurrencyLimit(3, 2, 0), pool.handle)

	pool.start(r, 11, "7")
	pool.start(r, 11, "7")
	pool.awaitParked(t, 2)

	// The third request of the same key is refused, not queued.
	w := keyedRequest(r, 11, "7")
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "1", w.Header().Get("Retry-After"))
	assert.Contains(t, w.Body.String(), `"type":"rate_limit_error"`)
	assert.Contains(t, w.Body.String(), "for this key")

	// Another key is not affected and gets the last global slot — which the
	// refused request had already given back.
	pool.start(r, 12, "8")
	pool.awaitParked(t, 3)
	assert.Equal(t, http.StatusServiceUnavailable, keyedRequest(r, 13, "9").Code, "the global pool is full")

	pool.finish(t, 3)
	assert.Equal(t, http.StatusOK, keyedRequest(r, 11, "7").Code, "slots are given back")
}

func TestTenantConcurrencyLimit_PerOrg(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	pool := newHoldingPool()
	r := tenantRouter(TenantConcurrencyLimit(10, 0, 1), pool.handle)

	pool.start(r, 11, "7")
	pool.awaitParked(t, 1)

	// Two keys of one organization share the organization's cap.
	w := keyedRequest(r, 12, "7")
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Contains(t, w.Body.String(), "for this organization")

	// Another organization, and a key without one, are not affected.
	pool.start(r, 13, "8")
	pool.start(r, 14, "")
	pool.awaitParked(t, 3)
	pool.finish(t, 3)
}

func TestTenantConcurrencyLimit_NoKeyIsCountedByTheGlobalLevelOnly(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	pool := newHoldingPool()
	r := tenantRouter(TenantConcurrencyLimit(10, 1, 1), pool.handle)

	// The configuration master key is the platform itself: both requests pass.
	pool.start(r, 0, "")
	pool.start(r, 0, "")
	pool.awaitParked(t, 2)
	pool.finish(t, 2)
}

func TestConcurrencyLimit_HasNoTenantLevels(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	pool := newHoldingPool()
	r := tenantRouter(ConcurrencyLimit(10), pool.handle)

	// The plain limiter stays off at the key and organization levels.
	pool.start(r, 11, "7")
	pool.start(r, 11, "7")
	pool.awaitParked(t, 2)
	pool.finish(t, 2)
}
