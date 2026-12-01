package handler

// r63 probe defect regression: a semantic-cache HIT must produce exactly one
// durable ledger row (cache_hit=true) per served request. The 40-probe run
// showed 40 identical 200s where only the populating MISS was billed — the
// HIT path aborted the chain before any usage submit. The biller here is the
// HIT-side half of the fix; the chain-order half lives in
// middleware/cache_billing_chain_test.go.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

func TestCacheHitBiller_OneDurableRowPerHit(t *testing.T) {
	t.Parallel()
	db := newUsageDB(t)
	bill := NewCacheHitBiller(db.svc)

	cached := &service.CacheEntry{
		Model:        "mock-r63",
		InputTokens:  12,
		OutputTokens: 6,
		InputPrice:   3,
		OutputPrice:  12,
	}
	// Priced by the middleware: the entry's price snapshot (0.108) × the
	// mapping's HIT multiplier 0.5 → 0.054, discount 0.054.
	cost := service.CacheHitCost(12, 6, 3, 12, 0.5)

	// One key with no markup, one with 30%: a HIT is billed like any served
	// request, so the key's markup applies to the discounted cost.
	markups := []float64{0, 1.3, 0}
	hits := len(markups)
	for i := 0; i < hits; i++ {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set("request_id", fmt.Sprintf("00000000-0000-0000-0000-%012d", i))
		c.Set("api_key", &model.APIKey{ID: 990655, TeamID: ptrTeam(990654), PriceMultiplier: markups[i]})
		c.Set("org_id", int64(990653))
		c.Set("cache_hit_latency_ms", int64(2))
		bill(c, cached, cost)
	}

	// The submit path is asynchronous (worker goroutine when no spool/pool
	// are armed in tests); poll the DB with a deadline.
	deadline := time.Now().Add(5 * time.Second)
	var rows int64
	for time.Now().Before(deadline) {
		db.gorm.Raw("SELECT count(*) FROM usage_logs").Scan(&rows)
		if rows == int64(hits) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if int(rows) != hits {
		t.Fatalf("usage rows = %d, want %d (one durable row per HIT)", rows, hits)
	}

	type row struct {
		EventID       string
		RequestID     string
		CacheHit      bool
		APIKeyID      int64
		TeamID        int64
		OrgID         int64
		InputTokens   int
		OutputTokens  int
		ModelUsed     string
		Currency      string
		Cost          float64
		BillableCost  float64
		CacheDiscount *float64
	}
	var got []row
	if err := db.gorm.Raw("SELECT event_id, request_id, cache_hit, api_key_id, team_id, org_id, input_tokens, output_tokens, model_used, currency, cost, billable_cost, cache_discount FROM usage_logs ORDER BY request_id").Scan(&got).Error; err != nil {
		t.Fatalf("scan: %v", err)
	}
	near := func(a, b float64) bool { d := a - b; return d < 1e-9 && d > -1e-9 }
	seenEvent := map[string]bool{}
	for i, r := range got {
		if r.EventID == "" || seenEvent[r.EventID] {
			t.Fatalf("event_id %q empty or duplicated — each HIT must be its own billing event", r.EventID)
		}
		seenEvent[r.EventID] = true
		if r.RequestID == "" {
			t.Fatal("request_id empty — the HIT row must carry the internal billing id")
		}
		if !r.CacheHit {
			t.Fatalf("row %q: cache_hit=false, want true", r.EventID)
		}
		if r.APIKeyID != 990655 || r.TeamID != 990654 || r.OrgID != 990653 {
			t.Fatalf("row %q identity = %d/%d/%d", r.EventID, r.APIKeyID, r.TeamID, r.OrgID)
		}
		if r.InputTokens != 12 || r.OutputTokens != 6 || r.ModelUsed != "mock-r63" || r.Currency != "CNY" {
			t.Fatalf("row %q usage = %d/%d model=%q currency=%q", r.EventID, r.InputTokens, r.OutputTokens, r.ModelUsed, r.Currency)
		}
		// cost is the HIT's priced cost, never tokens × price recomputed at list.
		if !near(r.Cost, 0.054) {
			t.Fatalf("row %q cost = %v, want the priced HIT cost 0.054", r.EventID, r.Cost)
		}
		if r.CacheDiscount == nil || !near(*r.CacheDiscount, 0.054) {
			t.Fatalf("row %q cache_discount = %v, want 0.054 recorded", r.EventID, r.CacheDiscount)
		}
		mult := markups[i]
		if mult <= 0 {
			mult = 1
		}
		if !near(r.BillableCost, 0.054*mult) {
			t.Fatalf("row %q billable_cost = %v, want 0.054 × key markup %v", r.EventID, r.BillableCost, mult)
		}
	}
}

// The biller signature must stay compatible with the middleware wiring.
func TestCacheHitBiller_Interface(t *testing.T) {
	t.Parallel()
	var _ middleware.CacheHitBiller = NewCacheHitBiller(nil)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	NewCacheHitBiller(nil)(c, nil, service.CacheCost{}) // nil entry: no-op, no panic
}

func ptrTeam(v int64) *int64 { return &v }
