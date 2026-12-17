package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Handler-level wire test for the usage-signal enrichment: a REAL fake
// upstream (httptest.Server) answers X-Request-Id, a REAL provider carries
// the request over HTTP through the tap-capturing transport, and the usage
// row the handler submits must end up with that request id plus the loop
// signals of the buffered request body — streaming and non-streaming alike.

const signalUpstreamRequestID = "req_test_123"

// signalTestBody carries stream:true on purpose: the recorded prompt hash
// must be computed AFTER the volatile keys are stripped (production bodies
// differ between the streaming and non-streaming send of one request).
func signalTestBody() []byte {
	return []byte(`{"model":"synthetic","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
}

func runOpenAIOverFakeUpstream(t *testing.T, stream bool) model.UsageLog {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var upstreamCalls int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&upstreamCalls, 1)
		w.Header().Set("X-Request-Id", signalUpstreamRequestID)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				chunkLine(contentChunk("Hello")) +
					chunkLine(finishChunk("stop")) +
					"data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(domain.OpenAIResponse{
			ID: "chatcmpl-1", Object: "chat.completion", Model: "synthetic",
			Choices: []domain.OpenAIChoice{{
				Index:        0,
				Message:      domain.OpenAIMessage{Role: "assistant", Content: "Hello!"},
				FinishReason: "stop",
			}},
			Usage: domain.OpenAIUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
		})
	}))
	t.Cleanup(upstream.Close)

	db := cachePricingDB(t)
	var p provider.Provider
	if stream {
		// Stream client: the injected transport gets wrapped with the
		// tap-capturing debug layers (same as production wiring).
		p = provider.NewOpenAICompatibleWithTransport("mockup", upstream.URL, 10*time.Second, &http.Transport{})
	} else {
		// Non-stream client: the standard wrapped default transport.
		p = provider.NewOpenAICompatible("mockup", upstream.URL, 10*time.Second)
	}
	routes := []*router.RouteResult{{Provider: p, ProviderModel: "synthetic", ProviderRow: &model.Provider{}}}
	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}

	req := &domain.OpenAIRequest{
		Stream:   stream,
		Model:    "synthetic",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}
	body := signalTestBody()

	r := gin.New()
	r.Use(middleware.UpstreamRequestIDTap())
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		c.Set(middleware.BodyKey, body) // ReadBodyWithBudget leaves the buffer here in production
		if stream {
			h.handleStream(c, routes, req, nil, 0, time.Now(), "")
			return
		}
		h.handleNonStream(c, routes, req, nil, 0, time.Now(), "")
	})

	w := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, httpReq)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	require.Equal(t, int32(1), atomic.LoadInt32(&upstreamCalls), "the fake upstream must be called exactly once")

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 2*time.Second, 10*time.Millisecond, "usage row must be written")
	require.Len(t, rows, 1)
	return rows[0]
}

func TestOpenAI_NonStream_UpstreamRequestIDAndLoopSignalsOnUsageRow(t *testing.T) {
	t.Parallel()
	row := runOpenAIOverFakeUpstream(t, false)

	assert.Equal(t, signalUpstreamRequestID, row.UpstreamRequestID,
		"the fake upstream's X-Request-Id must land on the logged usage row (non-streaming)")
	require.Len(t, row.PromptHash, 64, "a real sha256 hex prompt hash must be recorded")
	assert.Equal(t, service.LoopFingerprint(signalTestBody()).Hash, row.PromptHash,
		"the recorded hash must be LoopFingerprint over the buffered body (volatile keys stripped)")
	assert.Equal(t, 0, row.LoopDepth, "a single user message closes with no assistant item")
}

func TestOpenAI_Stream_UpstreamRequestIDAndLoopSignalsOnUsageRow(t *testing.T) {
	t.Parallel()
	row := runOpenAIOverFakeUpstream(t, true)

	assert.Equal(t, signalUpstreamRequestID, row.UpstreamRequestID,
		"streaming response headers must be captured into the tap just the same")
	require.Len(t, row.PromptHash, 64)
	assert.Equal(t, service.LoopFingerprint(signalTestBody()).Hash, row.PromptHash)
	assert.Equal(t, 0, row.LoopDepth)
}
