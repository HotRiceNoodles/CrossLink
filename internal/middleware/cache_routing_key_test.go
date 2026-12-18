package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"
)

// The routing rules' verdict on a request is part of its cache identity
// (000141). A rule may match on what the body does not carry — a task-tag
// header — so two requests with one body can be routed to different models,
// and an answer produced under one verdict must not be served for the other.

// cacheRuleRepo holds one org's rules for the engine; *repository.RoutingRuleRepo
// stands in for it in production.
type cacheRuleRepo struct{ rules []model.RoutingRule }

func (r cacheRuleRepo) ListActive(context.Context, int64) ([]model.RoutingRule, error) {
	return r.rules, nil
}

func TestBuildCacheKey_RoutingVerdict(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"chat-main","messages":[{"role":"user","content":"hello"}]}`)
	const path = "/v1/chat/completions"
	c := mockContext()
	cp := testCP()

	plain := buildCacheKey(path, body, c, cp, router.RoutingDecision{})
	// The key a request without rules has always had: no identity, no beta
	// tokens, the canonical body. Entries cached before rules existed stay valid.
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &raw))
	canonical, err := json.Marshal(raw)
	require.NoError(t, err)
	assert.Equal(t, "cl:cache:"+cp.HashHex(append([]byte(path+"\n\n"), canonical...)), plain)

	rewrite := router.RoutingDecision{RuleID: 4, RuleName: "summary-fast", Action: model.RuleActionRewriteModel, Target: "chat-fast"}
	pin := router.RoutingDecision{RuleID: 3, RuleName: "internal-docs", Action: model.RuleActionPinZone, Zone: model.ComputeZoneInternalOwned, ZoneRuleID: 3, ZoneRuleName: "internal-docs"}
	guardrail := router.RoutingDecision{Zone: model.ComputeZoneInternalOwned, ZoneRuleName: "guardrail:id-numbers-stay-inside"}

	key := func(d router.RoutingDecision) string { return buildCacheKey(path, body, c, cp, d) }
	assert.NotEqual(t, plain, key(rewrite), "a rewritten request is not the plain one")
	assert.NotEqual(t, key(rewrite), key(router.RoutingDecision{RuleID: 4, RuleName: "summary-fast", Action: model.RuleActionRewriteModel, Target: "chat-fast-2"}),
		"another target is another answer")
	assert.NotEqual(t, key(pin), key(router.RoutingDecision{RuleID: 3, RuleName: "internal-docs", Action: model.RuleActionPinZone,
		Zone: model.ComputeZoneExternalCloud, ZoneRuleID: 3, ZoneRuleName: "internal-docs"}), "another zone is another answer")
	assert.NotEqual(t, key(pin), key(guardrail), "the same zone pinned by a guardrail is not pinned by a rule")
	assert.Equal(t, key(rewrite), key(router.RoutingDecision{RuleID: 4, RuleName: "renamed", Action: model.RuleActionRewriteModel, Target: "chat-fast"}),
		"a renamed rule routes the same; its entries stay valid")

	// The verdict is hashed on its own: a rule name cannot blur the line
	// between the key's prefix and the body that follows it.
	assert.Equal(t,
		key(router.RoutingDecision{RuleID: 4, RuleName: "a", Action: "x\n{\"model\":\"chat-main\"", Target: "b"}),
		key(router.RoutingDecision{RuleID: 4, RuleName: "a", Action: "x\n{\"model\":\"chat-main\"", Target: "b"}))
}

func TestNoteRoutingTrace(t *testing.T) {
	t.Parallel()

	c := mockContext()
	noteRoutingTrace(c, router.RoutingTrace{})
	_, set := c.Get(RoutingRuleIDKey)
	assert.False(t, set, "a request no rule matched keeps its keys unset")
	assert.Empty(t, c.Writer.Header())

	c = mockContext()
	noteRoutingTrace(c, router.RoutingTrace{RuleID: 4, Rule: "summary-fast"})
	assert.EqualValues(t, 4, c.GetInt64(RoutingRuleIDKey))
	assert.Equal(t, "summary-fast", c.GetString(RoutingRuleNameKey))
	assert.Empty(t, c.GetString(RoutingZoneKey))
	assert.Equal(t, "summary-fast", c.Writer.Header().Get("X-CrossLink-Routing-Rule"))
	assert.Empty(t, c.Writer.Header().Get("X-CrossLink-Routing-Zone"), "a rewrite pins no zone")

	c = mockContext()
	noteRoutingTrace(c, router.RoutingTrace{Rule: "guardrail:id-numbers-stay-inside", Zone: model.ComputeZoneInternalOwned})
	assert.EqualValues(t, 0, c.GetInt64(RoutingRuleIDKey), "a guardrail's pin carries no rule id")
	assert.Equal(t, model.ComputeZoneInternalOwned, c.GetString(RoutingZoneKey))
	assert.Equal(t, model.ComputeZoneInternalOwned, c.Writer.Header().Get("X-CrossLink-Routing-Zone"))
}

// End to end through the traits middleware, the rule engine and the cache:
// the same body with and without the task tag is two requests.
func TestCache_RoutingVerdictSeparatesEntries(t *testing.T) {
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

	engine := router.NewRuleEngine(cacheRuleRepo{rules: []model.RoutingRule{{
		ID: 4, OrgID: 7, Name: "summary-fast", Status: 1,
		ModelPatterns: datatypes.JSON(`[]`),
		Conditions:    datatypes.JSON(`[{"type":"task_tag","value":"summary"}]`),
		ActionType:    model.RuleActionRewriteModel, ActionValue: "chat-fast",
	}}})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("org_id", int64(7)); c.Set("api_key_id", int64(7)); c.Next() })
	r.Use(ReadBodyWithBudget(10<<20, NewInflightBodyBudget(0), 0))
	r.Use(RoutingTraits(engine))
	r.Use(Cache(cacheSvc, cp, nil, nil, engine))
	served := map[string]int{}
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		tag := c.GetHeader("X-Task-Type")
		served[tag]++
		// What the handler notes after a resolve: the request's one decision.
		c.Header("X-CrossLink-Routing-Rule", engine.Decide(c.Request.Context(), "chat-main", 7).Trace().Rule)
		c.Data(http.StatusOK, "application/json", []byte(`{"choices":[{"message":{"content":"answer `+tag+`"}}]}`))
	})

	const body = `{"model":"chat-main","messages":[{"role":"user","content":"hello"}]}`
	post := func(tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if tag != "" {
			req.Header.Set("X-Task-Type", tag)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	w := post("summary")
	assert.Equal(t, "MISS", w.Header().Get("X-Cache"))
	assert.Equal(t, "summary-fast", w.Header().Get("X-CrossLink-Routing-Rule"))

	w = post("summary")
	assert.Equal(t, "HIT", w.Header().Get("X-Cache"))
	assert.Contains(t, w.Body.String(), "answer summary")
	assert.Equal(t, "summary-fast", w.Header().Get("X-CrossLink-Routing-Rule"), "a HIT names the rule like the served request did")
	assert.Equal(t, 1, served["summary"], "the second tagged request was served from the cache")

	// The plain request shares the body with the tagged one. Before the verdict
	// rode the key this was a HIT of the rewritten answer, with no rule run.
	w = post("")
	assert.Equal(t, "MISS", w.Header().Get("X-Cache"), "the rewritten answer is not the plain request's")
	assert.Contains(t, w.Body.String(), "answer \"")
	assert.Empty(t, w.Header().Get("X-CrossLink-Routing-Rule"))
	assert.Equal(t, 1, served[""], "the plain request reached the handler")

	w = post("")
	assert.Equal(t, "HIT", w.Header().Get("X-Cache"))
	assert.Equal(t, 1, served[""], "the plain request has an entry of its own")
	assert.Empty(t, w.Header().Get("X-CrossLink-Routing-Rule"))
}
