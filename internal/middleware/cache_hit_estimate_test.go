package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// An answer the upstream reported no usage for is booked, on the request that
// fetched it, on the gateway's estimate. Every HIT of it bills the same
// counts — the entry carries them — and its row says they are estimates. The
// entry used to keep only what the answer said, which was nothing: each HIT
// settled zero and wrote a 0-token row, whatever the answer had cost to get.
func TestCacheHit_BillsWhatTheMissWasBilledOn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		bookedIn  int
		bookedOut int
		// what the MISS was billed, and so is every HIT of it
		wantIn, wantOut int
		wantEstimated   bool
	}{
		{
			name: "an answer without usage", body: `{"choices":[{"message":{"content":"hi"}}]}`,
			bookedIn: 9, bookedOut: 4, // the handler's estimate
			wantIn: 9, wantOut: 4, wantEstimated: true,
		},
		{
			name: "an answer that reports its usage", body: `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":12,"completion_tokens":6}}`,
			bookedIn: 12, bookedOut: 6,
			wantIn: 12, wantOut: 6, wantEstimated: false,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			apiKey := &model.APIKey{ID: 990670, MaxBudget: 10, BudgetPeriod: "monthly"}
			r, rdb, _, rec := buildChainWith(t, apiKey, func(c *gin.Context) {
				// What the non-stream handler publishes on the context: the
				// prices, and the token counts it booked the turn for.
				c.Set("input_tokens", tc.bookedIn)
				c.Set("output_tokens", tc.bookedOut)
				c.Set("input_price", 3.0)
				c.Set("output_price", 12.0)
				c.Set("currency", "CNY")
				c.Set("usage_logged", true)
				c.Data(http.StatusOK, "application/json", []byte(tc.body))
			})
			post := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mock-est","stream":false,"messages":[{"role":"user","content":"p"}]}`))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				return w
			}
			if w := post(); w.Code != 200 || w.Header().Get("X-Cache") != "MISS" {
				t.Fatalf("first request: status=%d X-Cache=%q, want 200/MISS", w.Code, w.Header().Get("X-Cache"))
			}
			if w := post(); w.Code != 200 || w.Header().Get("X-Cache") != "HIT" {
				t.Fatalf("second request: status=%d X-Cache=%q, want 200/HIT", w.Code, w.Header().Get("X-Cache"))
			}

			rec.lastMu.Lock()
			tokens, estimated, cost := rec.lastTokens, rec.lastEstimated, rec.lastCost
			rec.lastMu.Unlock()
			if tokens != [2]int{tc.wantIn, tc.wantOut} || estimated != tc.wantEstimated {
				t.Fatalf("the HIT was billed %d in / %d out, estimated=%v; want %d / %d, estimated=%v — what the MISS was billed on",
					tokens[0], tokens[1], estimated, tc.wantIn, tc.wantOut, tc.wantEstimated)
			}
			served := float64(tc.wantIn)*3.0/1000 + float64(tc.wantOut)*12.0/1000
			if !near(cost.Cost, served) {
				t.Fatalf("the HIT's cost = %v, want %v (the entry's counts at the price snapshot)", cost.Cost, served)
			}
			// The key's budget saw both servings: the MISS and the HIT.
			pk := service.PeriodKey("monthly")
			settled, err := strconv.ParseFloat(rdb.Get(context.Background(), "budget:key:990670:"+pk).Val(), 64)
			if err != nil || !near(settled, 2*served) {
				t.Fatalf("key budget settled = %v (%v), want %v — the MISS and the HIT", settled, err, 2*served)
			}
		})
	}
}
