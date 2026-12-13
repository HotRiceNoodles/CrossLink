package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
)

// Wave 1 segment 2: the project is a budget level of its own and carries a
// token quota. Covers the money scope (check, published scopes, cold-cache
// refusal) and the quota (reservation at admission, settlement at the end of
// the request, refusal once exhausted, the skips and the fail-open).

type projectBudgetEnv struct {
	mr  *miniredis.Miniredis
	rdb *redis.Client
	svc *service.BudgetService
	tc  *TeamCache
	oc  *OrgCache
	pc  *ProjectCache
	gdb *gorm.DB
}

func newProjectBudgetEnv(t *testing.T) *projectBudgetEnv {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	if err := gdb.AutoMigrate(&model.Team{}, &model.Organization{}, &model.Project{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	gdb.Create(&model.Team{ID: 701, Name: "t701", OrgID: ptrI64(1), BudgetLimit: 1000, BudgetPeriod: "monthly"})
	gdb.Create(&model.Organization{ID: 1, Name: "o1", BudgetLimit: 5000, BudgetPeriod: "monthly"})
	gdb.Create(&model.Project{ID: 801, OrgID: 1, Name: "p801", BudgetLimit: 100, BudgetPeriod: "monthly", TokenQuotaLimit: 5000})
	ctx := context.Background()
	return &projectBudgetEnv{
		mr: mr, rdb: rdb, gdb: gdb,
		svc: service.NewBudgetService(rdb),
		tc:  NewTeamCache(repository.NewTeamRepo(gdb), ctx),
		oc:  NewOrgCache(repository.NewOrgRepo(gdb), ctx),
		pc:  NewProjectCache(repository.NewProjectRepo(gdb), ctx),
	}
}

func (e *projectBudgetEnv) router(key *model.APIKey, last gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", key)
		c.Set("org_id", int64(1))
		c.Set("request_id", c.GetHeader("X-Test-Request-Id"))
	}, BudgetCheck(e.svc, e.tc, e.oc, e.pc), ReportBudgetUsage(e.svc, nil, nil, nil, e.pc))
	if last != nil {
		r.Use(last)
	}
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.POST("/v1/embeddings", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func (e *projectBudgetEnv) post(r *gin.Engine, path, requestID string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Request-Id", requestID)
	r.ServeHTTP(w, req)
	return w
}

func projectKey(projectID int64) *model.APIKey {
	return &model.APIKey{ID: 42, OrgID: ptrI64(1), ProjectID: ptrI64(projectID)}
}

func TestBudgetCheck_ProjectBudgetExceeded(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	// The period counter already sits above the project's limit of 100.
	e.rdb.Set(context.Background(), "budget:project:801:"+service.PeriodKey("monthly"), "120.5", 0)

	w := e.post(e.router(projectKey(801), nil), "/v1/chat/completions", "r1")
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"type":"budget_exceeded"`) {
		t.Fatalf("code = %d body = %s, want 429 budget_exceeded", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Project budget exceeded") {
		t.Fatalf("body = %s, want the project named as the level that ran out", w.Body.String())
	}
}

func TestBudgetCheck_ProjectScopeIsPublishedInOrder(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	key := projectKey(801)
	key.MaxBudget, key.BudgetPeriod = 50, "monthly"
	key.TeamID = ptrI64(701)

	var scopes []service.BudgetScope
	r := e.router(key, func(c *gin.Context) {
		v, _ := c.Get("budget_scopes")
		scopes, _ = v.([]service.BudgetScope)
		if p, _ := c.Get("project_budget_period"); p != "monthly" {
			t.Errorf("project_budget_period = %v, want monthly", p)
		}
		c.Status(http.StatusOK)
	})
	w := e.post(r, "/v1/chat/completions", "r1")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s, want 200", w.Code, w.Body.String())
	}
	var order []string
	for _, s := range scopes {
		order = append(order, s.Scope)
	}
	if got, want := strings.Join(order, ","), "key,team,project,org"; got != want {
		t.Fatalf("scopes = %s, want %s", got, want)
	}
	for _, s := range scopes {
		if s.Scope == "project" && (s.ID != "801" || s.Limit != 100) {
			t.Fatalf("project scope = %+v, want the project's limit", s)
		}
	}
}

func TestBudgetCheck_ProjectColdCacheDBDown_Rejects(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	sqlDB, _ := e.gdb.DB()
	_ = sqlDB.Close() // the project was never looked up: true cold cache

	w := e.post(e.router(projectKey(801), nil), "/v1/chat/completions", "r1")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"type":"budget_metadata_unavailable"`) {
		t.Fatalf("code = %d body = %s, want 503 budget_metadata_unavailable", w.Code, w.Body.String())
	}
}

func TestBudgetCheck_KeyOnMissingProjectIsNotRefused(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)

	// A dangling reference is an answer, not an outage: the request goes
	// through without project limits.
	w := e.post(e.router(projectKey(999), nil), "/v1/chat/completions", "r1")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s, want 200", w.Code, w.Body.String())
	}
}

func TestTokenQuota_ReservedAtAdmissionSettledAtEnd(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	key := projectKey(801)
	r := e.router(key, func(c *gin.Context) {
		if res, _ := c.Get("token_quota_reserved"); res != tokenQuotaMinReservation {
			t.Errorf("reserved = %v at admission, want the %d-token floor", res, tokenQuotaMinReservation)
		}
		c.Set("input_tokens", 3000)
		c.Set("output_tokens", 1000)
		c.Status(http.StatusOK)
	})

	w := e.post(r, "/v1/chat/completions", "req-1")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s, want 200", w.Code, w.Body.String())
	}
	ctx := context.Background()
	counter := "tokenquota:801:" + service.PeriodKey("monthly")
	if got := e.rdb.Get(ctx, counter).Val(); got != "4000" {
		t.Fatalf("counter = %q after settle, want 4000 (the actual tokens)", got)
	}
	if n := e.rdb.ZCard(ctx, counter+":resv").Val(); n != 0 {
		t.Fatalf("%d reservations left after settle, want none", n)
	}

	// 4000 spent + the 2000-token floor of the next request exceeds 5000.
	w = e.post(r, "/v1/chat/completions", "req-2")
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"type":"token_quota_exceeded"`) {
		t.Fatalf("code = %d body = %s, want 429 token_quota_exceeded", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "4000/5000") {
		t.Fatalf("body = %s, want the usage against the limit", w.Body.String())
	}
	if got := e.rdb.Get(ctx, counter).Val(); got != "4000" {
		t.Fatalf("counter = %q after a refusal, want it untouched", got)
	}
}

func TestTokenQuota_ZeroTokenRequestReleasesItsReservation(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	// A failed upstream call: the handler reports no tokens.
	r := e.router(projectKey(801), func(c *gin.Context) { c.Status(http.StatusOK) })

	e.post(r, "/v1/chat/completions", "req-1")
	ctx := context.Background()
	counter := "tokenquota:801:" + service.PeriodKey("monthly")
	if n := e.rdb.ZCard(ctx, counter+":resv").Val(); n != 0 {
		t.Fatalf("%d reservations left after a no-token request, want none", n)
	}
	if got := e.rdb.Get(ctx, counter).Val(); got != "0" {
		t.Fatalf("counter = %q after a no-token request, want 0: nothing was consumed", got)
	}
}

// A refusal between BudgetCheck and ReportBudgetUsage — the TPM limiter's
// place in the chain — must not leave a reservation behind. It used to hold
// its estimate for a day, and a client retrying into the TPM limit would
// spend the project's quota on requests that never ran.
func TestTokenQuota_RefusedByTheRateLimiterLeavesNoReservation(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", projectKey(801))
		c.Set("org_id", int64(1))
	}, BudgetCheck(e.svc, e.tc, e.oc, e.pc), func(c *gin.Context) {
		c.Header("Retry-After", "1")
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate_limit_error"})
	}, ReportBudgetUsage(e.svc, nil, nil, nil, e.pc))
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(http.StatusOK) })

	if w := e.post(r, "/v1/chat/completions", "req-tpm"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("code = %d, want the rate limiter's 429", w.Code)
	}
	ctx := context.Background()
	counter := "tokenquota:801:" + service.PeriodKey("monthly")
	if n := e.rdb.ZCard(ctx, counter+":resv").Val(); n != 0 {
		t.Fatalf("%d reservations held after a rate-limited request, want none", n)
	}
	if e.rdb.Exists(ctx, counter).Val() == 1 {
		t.Fatal("a request that never ran touched the quota counter")
	}
}

// A request refused its quota never reached the provider, so it must not
// consume one of the key's calls.
func TestTokenQuota_RefusalHandsTheCallBack(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	key := projectKey(801)
	key.MaxCalls, key.CallPeriod = 10, "monthly"
	r := e.router(key, nil)
	ctx := context.Background()
	calls := "calls:key:42:" + service.PeriodKey("monthly")

	if w := e.post(r, "/v1/chat/completions", "req-1"); w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s, want 200", w.Code, w.Body.String())
	}
	if got := e.rdb.Get(ctx, calls).Val(); got != "1" {
		t.Fatalf("calls = %q after an admitted request, want 1", got)
	}
	e.rdb.Set(ctx, "tokenquota:801:"+service.PeriodKey("monthly"), "5000", 0)
	if w := e.post(r, "/v1/chat/completions", "req-2"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("code = %d body = %s, want the quota's 429", w.Code, w.Body.String())
	}
	if got := e.rdb.Get(ctx, calls).Val(); got != "1" {
		t.Fatalf("calls = %q after a refused request, want 1: the call was handed back", got)
	}
}

func TestTokenQuota_NonTokenEndpointIsNotReserved(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	r := e.router(projectKey(801), func(c *gin.Context) {
		if _, reserved := c.Get("token_quota_reserved"); reserved {
			t.Error("embeddings reserved a quota slot; these endpoints are not estimated up front")
		}
		c.Status(http.StatusOK)
	})
	if w := e.post(r, "/v1/embeddings", "req-1"); w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s, want 200", w.Code, w.Body.String())
	}
}

func TestTokenQuota_RedisDownFailsOpen(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	e := newProjectBudgetEnv(t)
	e.pc.Get(context.Background(), 801) // metadata resolved while Redis is up
	e.mr.Close()

	// The quota is a ceiling on spending, not a safety gate: with the
	// counter unreachable the request is admitted.
	w := e.post(e.router(projectKey(801), nil), "/v1/chat/completions", "req-1")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s, want 200", w.Code, w.Body.String())
	}
}
