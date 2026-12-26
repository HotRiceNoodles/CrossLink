package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// fakeBudgetSvc records settle calls (the optional SettleScope path) and
// satisfies BudgetServiceInterface with no-ops.
type fakeBudgetSvc struct {
	settles    []settleCall
	checkSpent map[string]float64 // keyed by scope:targetID
	refunds    []string           // RefundCall: keyID:periodKey
	calls      []string           // ReportCallUsage: keyID
}

type settleCall struct {
	scope, targetID, period, pk, reqID string
	cost                               float64
}

func (f *fakeBudgetSvc) SettleScope(ctx context.Context, scope, targetID, period, periodKey, reqID string, cost float64) {
	f.settles = append(f.settles, settleCall{scope, targetID, period, periodKey, reqID, cost})
}

func (f *fakeBudgetSvc) CheckBudget(ctx context.Context, scope, targetID, period string, budgetLimit float64) (float64, float64, bool) {
	if f.checkSpent != nil {
		if s, ok := f.checkSpent[scope+":"+targetID]; ok {
			return s, budgetLimit, s >= budgetLimit
		}
	}
	return 0, budgetLimit, false
}
func (f *fakeBudgetSvc) ReportUsage(ctx context.Context, scope, targetID, period string, cost float64) {
}
func (f *fakeBudgetSvc) AdjustBudget(ctx context.Context, scope, targetID, period string, delta float64) {
}
func (f *fakeBudgetSvc) AdjustBudgetKeyed(ctx context.Context, scope, targetID, period, periodKey string, delta float64) {
}
func (f *fakeBudgetSvc) CheckCallLimit(ctx context.Context, keyID, period string, maxCalls int) (int, bool) {
	return 0, false
}
func (f *fakeBudgetSvc) ReserveCall(ctx context.Context, keyID, period string, maxCalls int) (int, bool, string) {
	return 0, false, ""
}
func (f *fakeBudgetSvc) RefundCall(ctx context.Context, keyID, periodKey string) {
	f.refunds = append(f.refunds, keyID+":"+periodKey)
}
func (f *fakeBudgetSvc) ReportCallUsage(ctx context.Context, keyID, period string) {
	f.calls = append(f.calls, keyID)
}

func newReportTestCtx(t *testing.T, apiKeyPresent bool) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if apiKeyPresent {
		c.Set("api_key", &model.APIKey{MaxBudget: 10, BudgetPeriod: "monthly"})
	}
	return c, w
}

// r33c residual root: a request that dies BEFORE any token accounting (no
// input_tokens/output_tokens/cost on the context) but holds F1' reservations
// MUST still settle cost=0 (refund the marks) — the old early-return skipped
// settlement entirely, leaving live marks whose settles never ran (the
// "never-settled cohort": settled counter vs DB gap + marks pending reaper).
func TestReportBudgetUsage_TokenlessRequestWithReservationsStillSettles(t *testing.T) {
	svc := &fakeBudgetSvc{}
	c, _ := newReportTestCtx(t, true)
	c.Set("request_id", "req-refund-1")
	// Key scope fires via apiKey.MaxBudget; team/org scopes stay out (nil
	// caches) — the assertion is about the EARLY-EXIT, not scope coverage.
	c.Keys["api_key"] = &model.APIKey{MaxBudget: 10, BudgetPeriod: "monthly"}
	c.Set("budget_reservations", &service.BudgetReservations{
		Reserved:   map[string]float64{"key": 0.5},
		PeriodKeys: map[string]string{"key": "2026-10"},
	})

	mw := ReportBudgetUsage(svc, nil, nil, nil, nil)
	mw(c) // runs c.Next (no handler) and the deferred settlement

	if len(svc.settles) == 0 {
		t.Fatal("no SettleScope calls: token-less request with reservations was skipped (marks leak until reaper)")
	}
	for _, s := range svc.settles {
		if s.cost != 0 {
			t.Fatalf("settle cost = %v, want 0 (refund) for scope %s", s.cost, s.scope)
		}
		if s.reqID != "req-refund-1" {
			t.Fatalf("settle reqID = %q, want the request id", s.reqID)
		}
	}
}

// No reservations and no token usage: the early-exit MUST still fire (no
// ledger divergence, no noise settles).
func TestReportBudgetUsage_TokenlessNoReservationsSkips(t *testing.T) {
	svc := &fakeBudgetSvc{}
	c, _ := newReportTestCtx(t, true)
	mw := ReportBudgetUsage(svc, nil, nil, nil, nil)
	mw(c)
	if len(svc.settles) != 0 {
		t.Fatalf("unexpected settles: %+v", svc.settles)
	}
}

// FINDING-B regression at the middleware layer: a scope whose reserve failed
// (no PeriodKeys entry — the outage-window shape) must settle into the
// CURRENT period key, not an empty one.
func TestReportBudgetUsage_ReserveFailedScopeSettlesCurrentPeriod(t *testing.T) {
	svc := &fakeBudgetSvc{}
	c, _ := newReportTestCtx(t, true)
	c.Keys["api_key"] = &model.APIKey{MaxBudget: 10, BudgetPeriod: "monthly"}
	c.Set("request_id", "req-fb-mw-1")
	c.Set("input_tokens", 10)
	c.Set("input_price", 0.001)
	// Reserve failed: reservations struct exists but PeriodKeys empty.
	c.Set("budget_reservations", &service.BudgetReservations{
		Reserved: map[string]float64{"key": 0.5},
	})
	mw := ReportBudgetUsage(svc, nil, nil, nil, nil)
	mw(c)
	if len(svc.settles) == 0 {
		t.Fatal("no settle for a scope with failed reserve")
	}
	cur := service.PeriodKey("monthly")
	for _, s := range svc.settles {
		if s.pk == "" {
			t.Fatalf("settle carried empty period key for scope %s — orphan-key bug", s.scope)
		}
		if s.pk != cur {
			t.Fatalf("settle pk=%q, want current period %q", s.pk, cur)
		}
	}
}

func TestReportBudgetUsage_SettlesBillableCostWithMultiplier(t *testing.T) {
	// Precomputed upstream cost = 0.4, key.PriceMultiplier = 1.5 => settle 0.6.
	svc := &fakeBudgetSvc{}
	c, _ := newReportTestCtx(t, true)
	c.Keys["api_key"] = &model.APIKey{ID: 11, MaxBudget: 100, BudgetPeriod: "monthly", PriceMultiplier: 1.5}
	c.Set("request_id", "req-billable-1")
	c.Set("cost", 0.4)
	mw := ReportBudgetUsage(svc, nil, nil, nil, nil)
	mw(c)
	if len(svc.settles) != 1 {
		t.Fatalf("settles = %d, want 1", len(svc.settles))
	}
	if diff := svc.settles[0].cost - 0.6; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("settle cost = %v, want 0.6 (0.4 * 1.5)", svc.settles[0].cost)
	}

	// Token-based fallback also multiplies by PriceMultiplier (1000*0.01/1000 * 0.5 = 0.005).
	svc2 := &fakeBudgetSvc{}
	c2, _ := newReportTestCtx(t, true)
	c2.Keys["api_key"] = &model.APIKey{ID: 12, MaxBudget: 100, BudgetPeriod: "monthly", PriceMultiplier: 0.5}
	c2.Set("request_id", "req-billable-2")
	c2.Set("input_tokens", 1000)
	c2.Set("input_price", 0.01)
	ReportBudgetUsage(svc2, nil, nil, nil, nil)(c2)
	if len(svc2.settles) != 1 {
		t.Fatalf("settles = %d, want 1", len(svc2.settles))
	}
	if diff := svc2.settles[0].cost - 0.005; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("settle cost = %v, want 0.005", svc2.settles[0].cost)
	}

	// Zero PriceMultiplier defaults to 1.0 (no change for unconfigured keys).
	svc3 := &fakeBudgetSvc{}
	c3, _ := newReportTestCtx(t, true)
	c3.Keys["api_key"] = &model.APIKey{ID: 13, MaxBudget: 100, BudgetPeriod: "monthly", PriceMultiplier: 0}
	c3.Set("request_id", "req-billable-3")
	c3.Set("cost", 0.4)
	ReportBudgetUsage(svc3, nil, nil, nil, nil)(c3)
	if len(svc3.settles) != 1 || svc3.settles[0].cost != 0.4 {
		t.Fatalf("zero multiplier settles = %+v, want single settle at 0.4", svc3.settles)
	}
}

type alertCall struct {
	scope, targetID, period string
	spent, budget           float64
}

type chanAlertSvc struct {
	ch chan alertCall
}

func (a *chanAlertSvc) CheckAndAlert(ctx context.Context, scope, targetID, periodType string, spent, budget float64) {
	a.ch <- alertCall{scope, targetID, periodType, spent, budget}
}

type stubOrgRepo struct {
	org *model.Organization
}

func (r *stubOrgRepo) GetByID(ctx context.Context, id int64) (*model.Organization, error) {
	return r.org, nil
}

// Regression: org-level alerts must pass the period's cumulative spend (from
// CheckBudget), not the single request's own cost — otherwise org alerts could
// never trigger unless one request alone exceeded 80% of the org budget.
func TestReportBudgetUsage_OrgAlertUsesCumulativeSpent(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orgCache := NewOrgCache(&stubOrgRepo{org: &model.Organization{ID: 7, BudgetLimit: 100, BudgetPeriod: "monthly"}}, ctx)

	t.Run("gateway ReportBudgetUsage", func(t *testing.T) {
		svc := &fakeBudgetSvc{checkSpent: map[string]float64{"org:7": 85.0}}
		alerts := &chanAlertSvc{ch: make(chan alertCall, 4)}

		c, _ := newReportTestCtx(t, true)
		c.Keys["api_key"] = &model.APIKey{ID: 1, MaxBudget: 0, BudgetPeriod: "monthly"}
		c.Set("org_id", int64(7))
		c.Set("org_budget_period", "monthly")
		c.Set("request_id", "req-org-alert-1")
		c.Set("cost", 0.5)

		ReportBudgetUsage(svc, alerts, nil, orgCache, nil)(c)

		select {
		case got := <-alerts.ch:
			if got.scope != "org" || got.targetID != "7" || got.spent != 85.0 || got.budget != 100.0 {
				t.Fatalf("org alert = %+v, want scope=org target=7 spent=85 budget=100", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for org CheckAndAlert")
		}
	})

	t.Run("admin AdminReportBudgetUsage", func(t *testing.T) {
		svc := &fakeBudgetSvc{checkSpent: map[string]float64{"org:7": 92.5}}
		alerts := &chanAlertSvc{ch: make(chan alertCall, 4)}

		c, _ := newReportTestCtx(t, false)
		c.Set("org_id", int64(7))
		c.Set("org_budget_period", "monthly")
		c.Set("request_id", "req-admin-org-alert-1")
		c.Set("cost", 0.25)

		AdminReportBudgetUsage(svc, alerts, nil, orgCache)(c)

		select {
		case got := <-alerts.ch:
			if got.scope != "org" || got.targetID != "7" || got.spent != 92.5 || got.budget != 100.0 {
				t.Fatalf("admin org alert = %+v, want scope=org target=7 spent=92.5 budget=100", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for admin org CheckAndAlert")
		}
	})
}

// A key's call is counted at admission (ReserveCall in BudgetCheck). Whatever
// the gateway itself refused after that — the TPM limit, an admission rule, a
// route's scope — never reached a model, and must hand the call back: a key
// whose every request was refused used to run out of its calls without one of
// them reaching a model. Such a refusal stops the chain before any handler
// runs, which is what tells it apart here.
func TestReportBudgetUsage_RefundsACallTheGatewayRefusedAfterAdmission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	serve := func(t *testing.T, reserved bool, handler gin.HandlerFunc, after ...gin.HandlerFunc) (*fakeBudgetSvc, *httptest.ResponseRecorder) {
		t.Helper()
		svc := &fakeBudgetSvc{}
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("api_key", &model.APIKey{ID: 21, MaxCalls: 5, CallPeriod: "monthly"})
			if reserved {
				c.Set("call_reserved", true)
				c.Set("call_reserved_pk", "2026-12")
			}
		})
		r.Use(ReportBudgetUsage(svc, nil, nil, nil, nil))
		r.Use(after...)
		r.POST("/v1/chat/completions", handler)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return svc, w
	}
	ok := func(c *gin.Context) { c.String(http.StatusOK, "ok") }
	refuse := func(c *gin.Context) { c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate_limit"}) }

	t.Run("a middleware refused it", func(t *testing.T) {
		svc, w := serve(t, true, ok, refuse)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d", w.Code)
		}
		if len(svc.refunds) != 1 || svc.refunds[0] != "21:2026-12" {
			t.Errorf("refunds = %v, want the admitted call handed back", svc.refunds)
		}
	})
	t.Run("answered by the handler", func(t *testing.T) {
		svc, _ := serve(t, true, ok)
		if len(svc.refunds) != 0 || len(svc.calls) != 0 {
			t.Errorf("refunds = %v, legacy counts = %v; a served request consumes its admitted call", svc.refunds, svc.calls)
		}
	})
	t.Run("served from the response cache", func(t *testing.T) {
		svc, _ := serve(t, true, ok, func(c *gin.Context) {
			c.Set("cache_hit", true)
			c.AbortWithStatusJSON(http.StatusOK, gin.H{"ok": true})
		})
		if len(svc.refunds) != 0 {
			t.Errorf("refunds = %v; a cache hit counts, as it always has", svc.refunds)
		}
	})
	t.Run("the handler flagged it", func(t *testing.T) {
		svc, _ := serve(t, true, func(c *gin.Context) {
			c.Set("skip_call_count", true)
			c.String(http.StatusOK, "replayed")
		})
		if len(svc.refunds) != 1 {
			t.Errorf("refunds = %v, want the handler's flag honoured", svc.refunds)
		}
	})
	t.Run("no admission reservation", func(t *testing.T) {
		svc, _ := serve(t, false, ok, refuse)
		if len(svc.calls) != 0 {
			t.Errorf("legacy counts = %v; a refused request is not counted either", svc.calls)
		}
	})
}
