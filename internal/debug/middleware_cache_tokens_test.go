package debug

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The recorder copies the prompt-cache counters the gateway handler settled the
// request on from the gin context — same keys the /v1/responses handler has
// always stashed its usage under. A request without cache traffic records 0/0,
// never a stale value from a pooled context (the keys are simply absent).
func TestMiddleware_CapturesPromptCacheTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewStore(10, 1024*1024)
	store.SetEnabled(true)
	store.SetSamplingRate(100) // the store records nothing outside a 100% sample window

	run := func(handler gin.HandlerFunc) *Entry {
		r := gin.New()
		r.Use(Middleware(store))
		r.POST("/v1/chat/completions", handler)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return store.Get(store.List()[0].Seq)
	}

	withCache := run(func(c *gin.Context) {
		c.Set("input_tokens", 1200)
		c.Set("output_tokens", 80)
		c.Set("cache_read_tokens", 1024)
		c.Set("cache_creation_tokens", 64)
		c.Set("cache_creation_1h_tokens", 24)
		c.Status(http.StatusOK)
	})
	if withCache.InputTokens != 1200 || withCache.OutputTokens != 80 {
		t.Fatalf("token counts = %d/%d, want 1200/80", withCache.InputTokens, withCache.OutputTokens)
	}
	if withCache.CacheReadTokens != 1024 || withCache.CacheCreationTokens != 64 || withCache.CacheCreation1hTokens != 24 {
		t.Fatalf("cache tokens = %d/%d (1h=%d), want 1024/64 (1h=24)", withCache.CacheReadTokens, withCache.CacheCreationTokens, withCache.CacheCreation1hTokens)
	}

	noCache := run(func(c *gin.Context) {
		c.Set("input_tokens", 500)
		c.Set("output_tokens", 20)
		c.Status(http.StatusOK)
	})
	if noCache.CacheReadTokens != 0 || noCache.CacheCreationTokens != 0 {
		t.Fatalf("cache tokens without cache traffic = %d/%d, want 0/0", noCache.CacheReadTokens, noCache.CacheCreationTokens)
	}
	if noCache.CacheHit {
		t.Fatal("a request that reached the upstream must not be marked as a response-cache hit")
	}

	// Response-cache HIT: the cache middleware (inner in the chain) replays a stored
	// body, sets the token snapshot and cache_hit, and never runs the handler — so
	// no prompt-cache keys exist. The recorder sits outside it and sees the flag.
	hit := run(func(c *gin.Context) {
		c.Set("cache_hit", true)
		c.Set("input_tokens", 1000)
		c.Set("output_tokens", 50)
		c.Status(http.StatusOK)
	})
	if !hit.CacheHit {
		t.Fatal("cache_hit set by the response-cache middleware was not recorded")
	}
	if hit.CacheReadTokens != 0 || hit.CacheCreationTokens != 0 {
		t.Fatalf("a response-cache hit used no prompt cache, got %d/%d", hit.CacheReadTokens, hit.CacheCreationTokens)
	}
}
