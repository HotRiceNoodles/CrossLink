package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"
)

// The anthropic-beta tokens a request carries are part of its cache identity.
// The open inbound list forwards every token to the upstream, and tokens can
// change what the upstream does with an otherwise identical body — a response
// generated under one set must not be served for another.

func contextCarrying(header string) *gin.Context {
	c := mockContext()
	var ext *domain.ProtocolExtensions
	if header != "" {
		ext = &domain.ProtocolExtensions{SourceProtocol: "anthropic", Headers: map[string]string{"anthropic-beta": header}}
	}
	c.Set(AdmissionEnvelopeKey, ext)
	return c
}

func TestBuildCacheKey_IncludesCarriedBetaTokens(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	const path = "/v1/messages"

	plain := buildCacheKey(path, body, contextCarrying(""), testCP(), router.RoutingDecision{})
	assert.Equal(t, plain, buildCacheKey(path, body, mockContext(), testCP(), router.RoutingDecision{}),
		"a request without beta tokens keeps its historical key, so existing entries stay valid")

	contextManagement := buildCacheKey(path, body, contextCarrying("context-management-2026-06-27"), testCP(), router.RoutingDecision{})
	assert.NotEqual(t, plain, contextManagement)
	assert.NotEqual(t, contextManagement,
		buildCacheKey(path, body, contextCarrying("context-management-2026-06-27,compact-2026-01-12"), testCP(), router.RoutingDecision{}),
		"a different token set is a different request")

	// Admission normalizes the header (trim, dedupe), so equivalent spellings
	// that reach the key through the envelope share one entry.
	assert.Equal(t, contextManagement,
		buildCacheKey(path, body, contextCarrying("context-management-2026-06-27"), testCP(), router.RoutingDecision{}))
}

// End to end through the real admission and cache middlewares.
func TestCache_BetaTokensSeparateEntries(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: glogger.Default.LogMode(glogger.Silent)})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&model.ProviderModel{}))
	cacheSvc := service.NewCacheService(rdb, gdb, config.CacheConfig{
		Enabled:     true,
		DefaultTTL:  5 * time.Minute,
		MaxBodySize: 1 << 20,
	})
	cp := testCP()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key_id", int64(7)); c.Next() })
	r.Use(ReadBodyWithBudget(10<<20, NewInflightBodyBudget(0), 0))
	r.Use(Admission())
	r.Use(Cache(cacheSvc, cp, nil, nil, nil))
	var served int
	r.POST("/v1/messages", func(c *gin.Context) {
		served++
		c.Data(http.StatusOK, "application/json", []byte(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"answer"}]}`))
	})

	const body = `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	post := func(beta string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		if beta != "" {
			req.Header.Set("anthropic-beta", beta)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	expect := func(beta, want string) {
		t.Helper()
		w := post(beta)
		require.Equal(t, http.StatusOK, w.Code, "beta=%q body=%s", beta, w.Body.String())
		assert.Equal(t, want, w.Header().Get("X-Cache"), "beta=%q", beta)
	}

	// One body, three request identities: no beta, context management, compaction.
	expect("", "MISS")
	expect("", "HIT")
	expect("context-management-2025-06-27", "MISS")
	expect(" context-management-2025-06-27 ,context-management-2025-06-27", "HIT") // same tokens, another spelling
	expect("compact-2026-01-12", "MISS")
	expect("", "HIT") // the plain entry is untouched by the others
	assert.Equal(t, 3, served, "each identity reached the upstream exactly once")
}
