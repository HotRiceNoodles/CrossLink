package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A streamed answer under the default stream mode (window) with a mask rule
// on the response. Window mode can only block; the mask verdict used to be
// treated as a pass, so the secret reached the client unmasked. The request
// middleware now takes the response out of window mode and the whole answer
// is checked before anything is written.
func TestChatStream_MaskRuleInWindowMode_MasksTheStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "mask", `{"blocklist":["SECRET"]}`)
	if gs.StreamMode() != "window" {
		t.Fatalf("the fixture must stream in window mode, got %q", gs.StreamMode())
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(chunkLine(`{"id":"c1","model":"synthetic","choices":[{"index":0,"delta":{"role":"assistant","content":"the secret is "},"finish_reason":null}]}`) +
			chunkLine(`{"id":"c1","model":"synthetic","choices":[{"index":0,"delta":{"content":"SECRET"},"finish_reason":null}]}`) +
			chunkLine(`{"id":"c1","model":"synthetic","choices":[{"index":0,"delta":{"content":" here"},"finish_reason":null}]}`) +
			chunkLine(finishChunk("stop"))))
	}))
	t.Cleanup(server.Close)
	up := provider.NewOpenAICompatibleWithTransport("retest", server.URL, 10*time.Second, &http.Transport{})

	h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	r := gin.New()
	r.Use(middleware.GuardrailsRequest(gs, nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		h.handleStream(c, retestRoutes(up), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
			Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")
	})
	out := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"synthetic","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(out, req)

	require.Equal(t, http.StatusOK, out.Code, "body=%s", out.Body.String())
	assert.NotContains(t, out.Body.String(), "SECRET", "the mask rule must hold on a streamed answer")
	// The keyword rule matches without regard to case, so the word in the
	// lead-in is masked with the secret; the rest of the text comes through.
	assert.Equal(t, 2, strings.Count(out.Body.String(), "[REDACTED]"), "body=%s", out.Body.String())
	assert.Contains(t, out.Body.String(), " is ")
	assert.Contains(t, out.Body.String(), " here")
	assert.Equal(t, 1, strings.Count(out.Body.String(), "data: [DONE]"))
	assert.Equal(t, "strict", out.Header().Get("X-Guardrail-Stream-Mode"))
	assert.Equal(t, "mask_rule", out.Header().Get("X-Guardrail-Stream-Fallback"))

	// The masked answer is still a served request, booked like any other.
	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, "synthetic", rows[0].ModelUsed)
	assert.Equal(t, http.StatusOK, rows[0].StatusCode)
}
