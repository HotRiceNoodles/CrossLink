package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"
)

// The scheme of an Authorization header is case-insensitive (RFC 9110 §11.4).
// Read with a prefix comparison, "bearer …" carried no credential at all and
// the request was refused as an unauthenticated one.
func TestExtractAPIKey_BearerSchemeIsCaseInsensitive(t *testing.T) {
	t.Parallel()

	for auth, want := range map[string]string{
		"Bearer cl-x": "cl-x", "bearer cl-x": "cl-x", "BEARER cl-x": "cl-x",
		"Bearer ": "", "Bearer": "", "Basic cl-x": "", "": "",
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if auth != "" {
			c.Request.Header.Set("Authorization", auth)
		}
		assert.Equal(t, want, extractAPIKey(c), "Authorization: %q", auth)
	}

	// x-api-key still comes first.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("x-api-key", "cl-header")
	c.Request.Header.Set("Authorization", "bearer cl-bearer")
	assert.Equal(t, "cl-header", extractAPIKey(c))
}

// X-RateLimit-Reset was documented and never sent. It is the moment the
// window that refused the request starts over: Retry-After's own figure, read
// off the clock.
func TestRateLimitRejection_SaysWhenTheWindowResets(t *testing.T) {
	t.Parallel()

	// A TPM limit one request fills.
	tpmRDB, _ := setupTestRedis(t)
	tpm := setupRLRouter(TPMLimit(tpmRDB, 2000, nil, nil, 2000, false), &model.APIKey{ID: 1}, 1, nil)
	makeRequest(tpm)
	w := makeRequest(tpm)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assertResetAgreesWithRetryAfter(t, w)

	// A key's RPM limit of one.
	rpmRDB, _ := setupTestRedis(t)
	rpm := setupRLRouter(RateLimit(rpmRDB, 60, nil, nil), &model.APIKey{ID: 7, RPMLimit: 1}, 7, nil)
	makeRequest(rpm)
	w = makeRequest(rpm)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assertResetAgreesWithRetryAfter(t, w)

	// An admitted request carries no reset: nothing refused it.
	okRDB, _ := setupTestRedis(t)
	ok := makeRequest(setupRLRouter(TPMLimit(okRDB, 10000, nil, nil, 2000, false), &model.APIKey{ID: 1}, 1, nil))
	assert.Equal(t, http.StatusOK, ok.Code)
	assert.Empty(t, ok.Header().Get("X-RateLimit-Reset"))
}

func assertResetAgreesWithRetryAfter(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	retry, err := strconv.Atoi(w.Header().Get("Retry-After"))
	require.NoError(t, err)
	raw := w.Header().Get("X-RateLimit-Reset")
	require.NotEmpty(t, raw, "X-RateLimit-Reset on a 429")
	reset, err := strconv.Atoi(raw)
	require.NoError(t, err, "a Unix timestamp in seconds, got %q", raw)
	now := time.Now().Unix()
	assert.GreaterOrEqual(t, int64(reset), now+int64(retry)-1, "reset = now + Retry-After")
	assert.LessOrEqual(t, int64(reset), now+int64(retry)+1, "reset = now + Retry-After")
}

// A request the gateway refused after reading its body is filed under the
// model it asked for. A limiter's or a route scope's refusal used to be filed
// under no model at all, and one model being throttled showed up nowhere per
// model.
func TestUsageLog_RejectionRowNamesTheRequestedModel(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: glogger.Default.LogMode(glogger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	svc := service.NewUsageService(repository.NewUsageLogRepo(db))

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{ID: 7})
		c.Set(BodyKey, []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
		c.Next()
	})
	r.Use(UsageLog(svc))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": gin.H{"type": "rate_limit", "message": "rate limit exceeded"}})
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	require.Equal(t, http.StatusTooManyRequests, w.Code)

	row := waitForUsageRow(t, db)
	assert.Equal(t, http.StatusTooManyRequests, row.StatusCode)
	assert.Equal(t, "rate_limit", row.ErrorType)
	assert.Equal(t, "gpt-4o", row.ModelRequested, "the model the request asked for")
	assert.Equal(t, "gpt-4o", row.ModelUsed)
}
