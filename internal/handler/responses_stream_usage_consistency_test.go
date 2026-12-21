package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// /v1/responses streaming settles on the gateway's usage convention on both
// upstream shapes:
//   - 3B (chat upstream, translated): usage frames may be SPLIT — prompt and
//     prompt-cache counts on an early frame, completion and reasoning on a
//     trailing frame after finish_reason — and every field must survive into
//     the usage row and the terminal response.completed event;
//   - 3A (Responses upstream, relayed): every terminal event
//     (completed / incomplete / failed) carries the authoritative usage.

// runResponses3BStream drives a translated /v1/responses stream over a real
// HTTP SSE mock upstream and returns the client body and the gin context.
func runResponses3BStream(t *testing.T, sse string) (string, *gin.Context) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
		w.(http.Flusher).Flush()
	}))
	defer server.Close() // httptest.Server.Close returns nothing

	reg := provider.NewRegistry()
	reg.Register("fake", provider.NewOpenAICompatibleWithTransport("fake", server.URL, 10*time.Second, &http.Transport{}))
	resolver := router.NewResolver(reg, &respRetestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))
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
	return w.Body.String(), c
}

type responsesUsageJSON struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func TestResponses3BStream_SplitUsageFramesSettleMerged(t *testing.T) {
	t.Parallel()

	sse := strings.Join([]string{
		// Early frame: the prompt side of the usage rides the first (reasoning) delta.
		`data: {"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Let me think"},"finish_reason":null}],"usage":{"prompt_tokens":1000,"total_tokens":1000,"prompt_tokens_details":{"cached_tokens":600}}}`,
		``,
		`data: {"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		``,
		`data: {"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		``,
		`data: {"id":"c1","model":"fake-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		``,
		// Trailing frame after finish_reason: the completion side only.
		`data: {"id":"c1","model":"fake-model","choices":[],"usage":{"completion_tokens":50,"completion_tokens_details":{"reasoning_tokens":20}}}`,
		``,
	}, "\n")

	body, c := runResponses3BStream(t, sse)

	// Settled on the merged frames: the completion-only trailing frame must not
	// erase the prompt and cache counts of the early frame.
	assert.Equal(t, 1000, c.GetInt("input_tokens"))
	assert.Equal(t, 50, c.GetInt("output_tokens"))
	assert.Equal(t, 600, c.GetInt("cache_read_tokens"))
	assert.Equal(t, 20, c.GetInt("reasoning_tokens"))

	// The client's terminal event reports the same numbers, in the Responses
	// dialect (cached_tokens ⊂ input_tokens, reasoning_tokens ⊂ output_tokens).
	if n := strings.Count(body, `"type":"response.completed"`); n != 1 {
		t.Fatalf("response.completed = %d, want exactly 1; body tail: %s", n, tail(body, 400))
	}
	var completed struct {
		Type     string `json:"type"`
		Response struct {
			Usage responsesUsageJSON `json:"usage"`
		} `json:"response"`
	}
	// The event is marshaled from a Go map, so "type" is not the first key:
	// match on the decoded type.
	found := false
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var ev struct {
			Type     string `json:"type"`
			Response struct {
				Usage responsesUsageJSON `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil || ev.Type != "response.completed" {
			continue
		}
		completed = ev
		found = true
		break
	}
	require.True(t, found, "terminal event not found; body tail: %s", tail(body, 400))
	u := completed.Response.Usage
	assert.Equal(t, 1000, u.InputTokens, "response.usage.input_tokens (incl. cache)")
	assert.Equal(t, 50, u.OutputTokens)
	assert.Equal(t, 1050, u.TotalTokens, "total = input + output, nothing counted twice")
	require.NotNil(t, u.InputTokensDetails)
	assert.Equal(t, 600, u.InputTokensDetails.CachedTokens)
	require.NotNil(t, u.OutputTokensDetails)
	assert.Equal(t, 20, u.OutputTokensDetails.ReasoningTokens)
}

func TestStreamRawWithPeek_IncompleteAndFailedCarryUsage(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	for _, typ := range []string{"response.incomplete", "response.failed"} {
		sse := "event: " + typ + "\n" +
			`data: {"type":"` + typ + `","response":{"id":"resp_x","status":"` + strings.TrimPrefix(typ, "response.") + `",` +
			`"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,` +
			`"input_tokens_details":{"cached_tokens":40},"output_tokens_details":{"reasoning_tokens":12}}}}` + "\n\n"

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("req"))

		require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"), typ)
		assert.Equal(t, 100, c.GetInt("input_tokens"), "%s: usage is authoritative on every terminal event", typ)
		assert.Equal(t, 20, c.GetInt("output_tokens"), typ)
		assert.Equal(t, 40, c.GetInt("cache_read_tokens"), typ)
		assert.Equal(t, 12, c.GetInt("reasoning_tokens"), typ)
		assert.Equal(t, sse, w.Body.String(), "%s: the relay stays byte-for-byte", typ)
	}
}

// A failed terminal without a usage block leaves the counts unset so the
// handler's estimate fallback governs (never a fabricated zero-cost row).
func TestStreamRawWithPeek_FailedWithoutUsageLeavesFallback(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sse := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_y\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\"}}}\n\n"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader("req"))

	require.NoError(t, streamRawWithPeek(c, strings.NewReader(sse), nil, "p"))
	_, has := c.Get("input_tokens")
	assert.False(t, has)
}

func TestResponses3B_OneHourCacheWritePricedWithTTL(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	extra := json.RawMessage(`{"cache_read_multiplier":0.1,"cache_write_multiplier":1.25,"cache_write_1h_multiplier":2.0}`)
	route := &router.RouteResult{
		Provider:      provider.NewOpenAICompatible("fake", "http://127.0.0.1", time.Second),
		ProviderModel: "claude",
		ProviderRow:   &model.Provider{ID: 1},
		InputPrice:    0.01,
		OutputPrice:   0.03,
		ExtraConfig:   extra,
	}

	run := func(name string, seed func(*gin.Context)) {
		t.Run(name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

			h := &ResponsesHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			seed(c)
			h.logSuccess(c, route, &domain.ResponsesRequest{Model: "claude"}, time.Now(), 0, 0)

			// full=0.013, read=-0.0036, 5m=+0.0005, 1h=+0.001 => cost=0.0109, discount=0.0021
			assert.InDelta(t, 0.0109, c.GetFloat64("cost"), 1e-12)
			var rows []model.UsageLog
			require.Eventually(t, func() bool {
				db.Order("id").Find(&rows)
				return len(rows) >= 1
			}, 2*time.Second, 10*time.Millisecond)
			require.Len(t, rows, 1)
			assert.InDelta(t, 0.0109, rows[0].Cost, 1e-12)
			assert.Equal(t, 100, rows[0].CacheCreation1hTokens)
			require.NotNil(t, rows[0].CacheDiscount)
			assert.InDelta(t, 0.0021, *rows[0].CacheDiscount, 1e-12)
		})
	}

	run("non-stream response struct", func(c *gin.Context) {
		setResponsesUsageFromResponse(c, &domain.ResponsesResponse{
			Usage: domain.ResponsesUsage{
				InputTokens:           1000,
				OutputTokens:          100,
				TotalTokens:           1100,
				CacheCreationTokens:   300,
				CacheCreation1hTokens: 100,
				InputTokensDetails:    &domain.ResponsesInputTokensDetails{CachedTokens: 400},
			},
		})
	})

	run("stream OpenAIUsage carrier", func(c *gin.Context) {
		c.Set("input_tokens", 1000)
		c.Set("output_tokens", 100)
		setUsageCacheCtx(c, domain.OpenAIUsage{
			PromptTokens:           1000,
			CompletionTokens:       100,
			PromptTokensDetails:    &domain.PromptTokensDetails{CachedTokens: 400},
			CacheCreationTokens:    300,
			AnthropicCacheCreation: &domain.AnthropicCacheCreation{Ephemeral5mInputTokens: 200, Ephemeral1hInputTokens: 100},
		})
	})
}
