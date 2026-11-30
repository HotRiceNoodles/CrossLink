package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
)

func newLoginLimitRouter(t *testing.T) (*gin.Engine, *redis.Client) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return gin.New(), rdb
}

func limitRequest(r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "203.0.113.9:4444"
	r.ServeHTTP(w, req)
	return w
}

// Audit #4: the login route and the public captcha-issue route shared one
// counter key per IP, and the limiter clears that key on any 200. With the
// captcha enabled every captcha-issue call answered 200 and reset the
// failed-login counter — the per-IP login limit never held — and the captcha
// route's own 30/min limit never accumulated. The wiring below mirrors
// internal/app after the fix.
func TestLoginRateLimit_CaptchaIssueDoesNotResetLoginCounter(t *testing.T) {
	t.Parallel()
	r, rdb := newLoginLimitRouter(t)

	r.GET("/admin/api/auth/captcha/issue", AdminRateLimit(rdb, 30, time.Minute, "captcha_issue:"), func(c *gin.Context) {
		c.String(http.StatusOK, `{"data":{}}`) // what the issue route answers with the captcha on
	})
	r.POST("/admin/api/auth/login", LoginRateLimit(rdb, 10, 15*time.Minute, "login"), func(c *gin.Context) {
		c.String(http.StatusUnauthorized, `{"error":"invalid credentials"}`)
	})

	for i := 0; i < 10; i++ {
		assert.Equal(t, http.StatusUnauthorized, limitRequest(r, http.MethodPost, "/admin/api/auth/login").Code)
	}
	assert.Equal(t, http.StatusTooManyRequests, limitRequest(r, http.MethodPost, "/admin/api/auth/login").Code)

	// Clearing the captcha route is what used to lift the login block.
	assert.Equal(t, http.StatusOK, limitRequest(r, http.MethodGet, "/admin/api/auth/captcha/issue").Code)
	assert.Equal(t, http.StatusTooManyRequests, limitRequest(r, http.MethodPost, "/admin/api/auth/login").Code,
		"a captcha-issue call must not reset the failed-login counter")
	blocked, _ := rdb.Exists(context.Background(), "login_limit:login:203.0.113.9").Result()
	assert.Equal(t, int64(1), blocked, "the failed-login counter must survive a captcha-issue call")

	// A successful login still releases the counter.
	r.POST("/ok", LoginRateLimit(rdb, 10, 15*time.Minute, "login"), func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/ok", nil)
	req.RemoteAddr = "203.0.113.10:4444"
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	released, _ := rdb.Exists(context.Background(), "login_limit:login:203.0.113.10").Result()
	assert.Zero(t, released, "a successful login deletes its counter")
}

// The captcha route's own limit now accumulates because it no longer resets
// on success.
func TestCaptchaIssue_LimitHoldsWhileItAnswers200(t *testing.T) {
	t.Parallel()
	r, rdb := newLoginLimitRouter(t)
	r.GET("/admin/api/auth/captcha/issue", AdminRateLimit(rdb, 30, time.Minute, "captcha_issue:"), func(c *gin.Context) {
		c.String(http.StatusOK, `{"data":{}}`)
	})
	for i := 0; i < 30; i++ {
		assert.Equal(t, http.StatusOK, limitRequest(r, http.MethodGet, "/admin/api/auth/captcha/issue").Code)
	}
	assert.Equal(t, http.StatusTooManyRequests, limitRequest(r, http.MethodGet, "/admin/api/auth/captcha/issue").Code,
		"the 31st issue within a minute must be refused")
}

func TestLoginRateLimit_ScopesAreIndependent(t *testing.T) {
	t.Parallel()
	r, rdb := newLoginLimitRouter(t)
	deny := func(c *gin.Context) { c.String(http.StatusUnauthorized, "x") }
	r.GET("/sso/login", LoginRateLimit(rdb, 3, 15*time.Minute, "sso_login"), deny)
	r.GET("/sso/callback", LoginRateLimit(rdb, 3, 15*time.Minute, "sso_callback"), deny)
	r.POST("/admin/api/auth/login", LoginRateLimit(rdb, 3, 15*time.Minute, "login"), deny)

	for i := 0; i < 3; i++ {
		limitRequest(r, http.MethodGet, "/sso/login")
	}
	assert.Equal(t, http.StatusTooManyRequests, limitRequest(r, http.MethodGet, "/sso/login").Code)
	assert.Equal(t, http.StatusUnauthorized, limitRequest(r, http.MethodGet, "/sso/callback").Code, "the callback keeps its own counter")
	assert.Equal(t, http.StatusUnauthorized, limitRequest(r, http.MethodPost, "/admin/api/auth/login").Code, "password login keeps its own counter")
}
