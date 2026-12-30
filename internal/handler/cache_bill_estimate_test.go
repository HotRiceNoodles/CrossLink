package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// A HIT of an entry whose counts are the gateway's estimate says so on its
// row (usage_logs.tokens_estimated), as the request that filled the entry did
// on its own.
func TestCacheHitBiller_RowSaysTheCountsAreEstimates(t *testing.T) {
	t.Parallel()
	db := newUsageDB(t)
	bill := NewCacheHitBiller(db.svc)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("request_id", "00000000-0000-0000-0000-000000000901")
	c.Set("api_key", &model.APIKey{ID: 990655})
	c.Set("org_id", int64(990653))
	bill(c, &service.CacheEntry{Model: "mock-est", InputTokens: 9, OutputTokens: 4, InputPrice: 3, OutputPrice: 12, TokensEstimated: true},
		(&service.CacheEntry{InputTokens: 9, OutputTokens: 4, InputPrice: 3, OutputPrice: 12}).HitCost(1))

	type row struct {
		CacheHit        bool
		InputTokens     int
		OutputTokens    int
		Cost            float64
		TokensEstimated bool
	}
	var got []row
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		db.gorm.Raw("SELECT cache_hit, input_tokens, output_tokens, cost, tokens_estimated FROM usage_logs").Scan(&got)
		if len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 1 {
		t.Fatalf("usage rows = %d, want 1", len(got))
	}
	if !got[0].CacheHit || got[0].InputTokens != 9 || got[0].OutputTokens != 4 {
		t.Fatalf("row = %+v, want a cache HIT billed 9 in / 4 out", got[0])
	}
	// 9 × 3 / 1000 + 4 × 12 / 1000: the estimate, priced — not the zero the
	// answer's missing usage used to bill.
	if d := got[0].Cost - 0.075; d > 1e-9 || d < -1e-9 {
		t.Fatalf("row cost = %v, want 0.075", got[0].Cost)
	}
	if !got[0].TokensEstimated {
		t.Fatal("row tokens_estimated = false, want true: the counts it was billed on are estimates")
	}
}
