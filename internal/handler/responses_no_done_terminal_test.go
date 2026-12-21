package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Responses-path regression for the MiniMax-style upstream (commercial-only
// endpoint): REAL HTTP SSE mock upstream without `data: [DONE]` -> REAL
// OpenAICompatibleProvider -> ResponsesHandler stream path -> recorded client
// SSE. The Responses path derives its terminal from finish_reason
// (builder.Finish), so it must complete with exactly one response.completed —
// and the provider-side synthesized terminal (P0 fix) must not duplicate it.

func TestResponsesStream_NoDONE_SingleResponseCompleted(t *testing.T) {
	gin.SetMode(gin.TestMode)

	sse := "data: " + `{"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"},"finish_reason":null}]}` + "\n\n" +
		"data: " + `{"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}` + "\n\n" +
		"data: " + `{"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}` + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
		flusher.Flush()
	}))
	defer server.Close() // httptest.Server.Close returns nothing

	reg := provider.NewRegistry()
	reg.Register("fake", provider.NewOpenAICompatibleWithTransport("fake", server.URL, 10*time.Second, &http.Transport{}))
	resolver := router.NewResolver(reg, &respRetestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.UsageLog{}); err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	h := NewResponsesHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, nil, nil)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"test-model","input":"hi","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.HandleResponses(c)

	body := w.Body.String()
	if n := strings.Count(body, `"type":"response.completed"`); n != 1 {
		t.Fatalf("response.completed = %d, want exactly 1; body tail: %s", n, tail(body, 400))
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("response.failed must not be emitted for a finish_reason-completed stream; body tail: %s", tail(body, 400))
	}
	if !strings.Contains(body, "Hel") || !strings.Contains(body, "lo") {
		t.Fatal("output text deltas lost on the no-[DONE] synthesized-terminal path")
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
