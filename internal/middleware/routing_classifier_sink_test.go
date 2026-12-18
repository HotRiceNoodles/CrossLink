package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// sinkLabeler answers whatever is asked of it.
type sinkLabeler struct {
	active bool
}

func (l *sinkLabeler) Active(int64) bool { return l.active }

func (l *sinkLabeler) Labels(_ context.Context, _ int64, req router.LabelRequest) (router.LabelResult, error) {
	if req.Prompt == "" {
		return router.LabelResult{}, nil
	}
	return router.LabelResult{ClassifierID: 3, ClassifierName: "task-clf", Mode: model.ClassifierModeShadow,
		Labels: map[string]string{"task_type": "coding"}}, nil
}

type sinkRuleRepo struct{ rules []model.RoutingRule }

func (r *sinkRuleRepo) ListActive(context.Context, int64) ([]model.RoutingRule, error) {
	return r.rules, nil
}

// classifierChain serves one gateway route the way app.go does, in miniature:
// the caller's context, the traits middleware, and a handler that resolves
// (the engine's Decide) and stamps a usage row. It returns what the handler
// recorded.
func classifierChain(t *testing.T, active bool, body string) *service.UsageEntry {
	t.Helper()
	rules := &sinkRuleRepo{rules: []model.RoutingRule{{
		ID: 1, OrgID: 7, Name: "coding-internal", Status: 1, Priority: 10,
		ActionType: model.RuleActionPinZone, ActionValue: model.ComputeZoneInternalOwned,
		Conditions: datatypes.JSON(`[{"type":"label","name":"task_type","values":["coding"]}]`),
	}}}
	engine := router.NewRuleEngine(rules)
	engine.SetLabeler(&sinkLabeler{active: active})

	var recorded *service.UsageEntry
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("org_id", int64(7))
		c.Set("user_id", int64(9))
		c.Set(attributionKey, service.Attribution{})
		c.Request = c.Request.WithContext(router.ContextWithCallerScope(c.Request.Context(), model.CallerScope{OrgID: 7}))
		c.Next()
	})
	r.Use(RoutingTraits(engine))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		traits, _ := router.RequestTraitsFrom(c.Request.Context())
		engine.Decide(c.Request.Context(), traits.Model, 7)
		recorded = AttributeUsage(c, &service.UsageEntry{EventID: "e1", RouteType: "openai", ModelRequested: "glm-5", StatusCode: 200})
		c.Status(http.StatusOK)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, recorded)
	return recorded
}

// The traits middleware hands the engine a sink; the engine's classification
// lands in the gin context through it, on the request goroutine, and
// AttributeUsage copies it onto the usage row (000144) — trace and all.
func TestRoutingTraits_ClassifierSinkReachesUsageRows(t *testing.T) {
	t.Parallel()
	entry := classifierChain(t, true, `{"model":"glm-5","messages":[{"role":"user","content":"refactor this"}]}`)
	assert.Equal(t, int64(3), entry.ClassifierID)
	var trace router.LabelTrace
	require.NoError(t, json.Unmarshal(entry.ClassifierDetail, &trace))
	assert.Equal(t, "task-clf", trace.ClassifierName)
	assert.Equal(t, model.ClassifierModeShadow, trace.Mode)
	assert.Equal(t, "coding", trace.Labels["task_type"])
	require.NotNil(t, trace.WouldMatch, "the trace names the rule the shadow would have let match")
	assert.Equal(t, int64(1), trace.WouldMatch.RuleID)
	assert.Equal(t, "coding-internal", trace.WouldMatch.RuleName)
}

// No classifier for the org, or a request without text: the sink is never
// called, and the usage row keeps its zeros.
func TestRoutingTraits_ClassifierSinkSilent(t *testing.T) {
	t.Parallel()
	body := `{"model":"glm-5","messages":[{"role":"user","content":"refactor this"}]}`
	entry := classifierChain(t, false, body)
	assert.Zero(t, entry.ClassifierID)
	assert.Empty(t, entry.ClassifierDetail)

	// An active classifier, but nothing to classify (no prompt text).
	entry = classifierChain(t, true, `{"model":"glm-5"}`)
	assert.Zero(t, entry.ClassifierID)
	assert.Empty(t, entry.ClassifierDetail)
}
