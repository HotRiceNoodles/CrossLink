package handler

// A chat stream the client abandons under strict inspection is booked on what the output
// guardrail's wrapper saw — the frames it was holding never reach the loop. Found by measuring
// every lane in a real process (2026-12-30): the row carried no output at all.

import (
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Under strict inspection the guardrail's wrapper holds every frame back until one check at the
// end. A client that gives up before then cancels the request, and the wrapper drops what it
// holds: the loop never sees the frames, and — the usage frame being the upstream's last — never
// sees the usage either. The upstream generated and billed that output all the same: the turn is
// booked on what the wrapper saw, reported usage first and an estimate otherwise.
func TestChatStream_StrictInspectionClientGaveUp_BooksWhatTheGuardrailHeld(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const held = "hello there, friend"
	for _, tc := range []struct {
		name      string
		frames    []domain.SSEChunk
		leaveAt   int
		in, out   int
		estimated bool
	}{
		{"no usage frame arrived", []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: held}, "")}, 0, 0, token.Estimate(held), true},
		{"the usage frame arrived, held with the rest", []domain.SSEChunk{deltaChunk(domain.OpenAIChunkDelta{Content: held}, ""), usageFinishChunk()}, 1, 9, 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
			gs.SetStreamMode("strict")
			usageSvc, db := newUsageSvc(t)
			h := &OpenAIHandler{guardrailSvc: gs, usageSvc: usageSvc}
			hold := make(chan struct{})
			t.Cleanup(func() { close(hold) })
			p := &ledgerStreamProvider{fakeNonStreamProvider: fakeNonStreamProvider{name: "ledger"}, frames: tc.frames, cut: true, hold: hold, leaveAt: tc.leaveAt}
			ctx := leavingBetween(t, p)

			body := `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"` + gatePrompt + `"}]}`
			w := gateRouter(t, gs, "/v1/chat/completions", body, func(c *gin.Context) {
				h.handleStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
					Messages: []domain.OpenAIMessage{{Role: "user", Content: gatePrompt}}}, nil, 0, time.Now(), "held-test")
			}, ctx)
			// Strict inspection holds everything back: had this been window mode, the first
			// frame would have reached the client before the request was cancelled.
			require.NotContains(t, w.Body.String(), held, "nothing was released before a verdict")

			row := oneUsageRow(t, db)
			assert.Equal(t, model.StreamEndClientDisconnected, row.StreamEnd)
			in := tc.in
			if in == 0 {
				in = service.EstimateChatInputTokens(&domain.OpenAIRequest{Messages: []domain.OpenAIMessage{{Role: "user", Content: gatePrompt}}})
			}
			assert.Equal(t, in, row.InputTokens)
			assert.Equal(t, tc.out, row.OutputTokens, "the output the guardrail held was generated all the same")
			assert.Equal(t, tc.estimated, row.TokensEstimated, "the upstream's usage is booked as reported; an estimate says so")
			assert.InDelta(t, (float64(in)*0.01+float64(tc.out)*0.03)/1000, row.Cost, 1e-12)
		})
	}
}
