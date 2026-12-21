package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type responsesExceedRecord struct {
	orgID    int64
	provider string
	model    string
	dim      string
}

// newGuardExceedHandler serves /v1/responses on the translated (3B) path with
// a cap of one request per minute on the mapping, through a real router.
func newGuardExceedHandler(t *testing.T, hook func(orgID int64, providerName, model, dim string)) func() *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, _ := newUsageSvc(t) // logSuccess submits async — a nil svc panics in the goroutine
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })

	var prov provider.Provider = &responses3BCapturingProvider{}
	h := NewResponsesHandler(newImageTestResolverFor(t, `{"rpm":1}`, prov), svc, nil, nil, nil, nil, nil)
	h.SetGuardRDB(rdb)
	h.SetGuardExceed(hook)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("org_id", int64(7)) })
	r.POST("/v1/responses", h.HandleResponses)
	return func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
}

func TestResponsesGuardExceedHook_ReceivesTheDispatchIdentity(t *testing.T) {
	var seen []responsesExceedRecord
	post := newGuardExceedHandler(t, func(orgID int64, providerName, model, dim string) {
		seen = append(seen, responsesExceedRecord{orgID: orgID, provider: providerName, model: model, dim: dim})
	})

	// The first dispatch of a minute bucket is within the cap. A minute
	// rollover between two posts only delays the exceed to the next pair.
	for i := 0; i < 6 && len(seen) == 0; i++ {
		w := post()
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	}
	require.Len(t, seen, 1, "one over-cap dispatch, one call")
	assert.Equal(t, responsesExceedRecord{orgID: 7, provider: "resp-cap", model: "img-1", dim: "rpm"}, seen[0])
}

// Without a hook the per-(provider, model) counters still run: that is the
// Community wiring, and an over-cap dispatch must be served as usual.
func TestResponsesGuardExceedHook_Optional(t *testing.T) {
	post := newGuardExceedHandler(t, nil)
	for i := 0; i < 3; i++ {
		w := post()
		require.Equal(t, http.StatusOK, w.Code, "post %d: body=%s", i, w.Body.String())
	}
}
