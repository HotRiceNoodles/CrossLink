package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The three middlewares a call passes, in the order the gateway chain pins
// them. settleWrapsLimiter is that order; false is the order before the
// follow-up round, kept here as the control.
func callLimitChain(t *testing.T, settleWrapsLimiter bool) (*gin.Engine, *service.BudgetService) {
	t.Helper()
	rdb, _ := setupTestRedis(t)
	budgetSvc := service.NewBudgetService(rdb)
	key := &model.APIKey{ID: 31, MaxCalls: 3, CallPeriod: "monthly", TPMLimit: 1}
	settle := ReportBudgetUsage(budgetSvc, nil, nil, nil, nil)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", key)
		c.Set("api_key_id", int64(31))
		c.Set(BodyKey, []byte(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
		c.Next()
	})
	r.Use(BudgetCheck(budgetSvc, nil, nil, nil))
	if settleWrapsLimiter {
		r.Use(settle)
	}
	// No global TPM: the key's own limit of one token is the one that binds.
	r.Use(TPMLimit(rdb, 0, nil, nil, 2000, false))
	if !settleWrapsLimiter {
		r.Use(settle)
	}
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	return r, budgetSvc
}

// A request the TPM limiter refuses gets its call back. For that the budget
// settle has to wrap the limiter (the order the gateway chain pins): mounted
// after it, the settle never ran for a request the limiter refused, and the
// call the request reserved at admission stayed spent — a key whose requests
// were all refused ran out of its calls without one of them reaching a model.
// Sets no package state, but uses Redis-backed counters per test.
func TestCallLimit_ARefusedRequestGetsItsCallBack(t *testing.T) {
	post := func(r *gin.Engine) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return w
	}

	r, budgetSvc := callLimitChain(t, true)
	for i := 1; i <= 5; i++ {
		w := post(r)
		require.Equal(t, http.StatusTooManyRequests, w.Code, "request %d", i)
		assert.Contains(t, w.Body.String(), "token rate limit exceeded", "request %d is refused by the TPM limit", i)
		assert.NotContains(t, w.Body.String(), "call limit", "request %d: the refusals did not spend the calls", i)
	}
	used, exceeded := budgetSvc.CheckCallLimit(context.Background(), "31", "monthly", 3)
	assert.Zero(t, used, "five refusals, no call spent")
	assert.False(t, exceeded)

	// The control: the settle after the limiter is what the real process
	// showed before the order changed.
	r, budgetSvc = callLimitChain(t, false)
	for i := 1; i <= 3; i++ {
		w := post(r)
		assert.Contains(t, w.Body.String(), "token rate limit exceeded", "request %d", i)
	}
	w := post(r)
	assert.Contains(t, w.Body.String(), "call limit exceeded", "the fourth request: three refusals spent the three calls")
	used, _ = budgetSvc.CheckCallLimit(context.Background(), "31", "monthly", 3)
	assert.Equal(t, 3, used)
}
