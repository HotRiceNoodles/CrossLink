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
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A newer vLLM build names the model's reasoning `reasoning`. Over a real
// provider the gateway folds it into reasoning_content: OpenAI clients get
// that name on both the non-stream and the stream path, Anthropic clients get
// their thinking block, and the response guardrail sees the text.

const vllmReasoningChat = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":"the answer","reasoning":"the plan"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`

func vllmReasoningUpstream(t *testing.T, sse bool) provider.Provider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sse {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(vllmReasoningChat))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(chunkLine(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"reasoning":"the plan"},"finish_reason":null}]}`) +
			chunkLine(contentChunk("the answer")) + chunkLine(finishChunk("stop"))))
	}))
	t.Cleanup(server.Close)
	return provider.NewOpenAICompatibleWithTransport("vllm", server.URL, 10*time.Second, &http.Transport{})
}

func TestOpenAIChat_ReasoningFieldNameIsNormalized(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{Provider: vllmReasoningUpstream(t, false), ProviderModel: "m", ProviderRow: &model.Provider{}}}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, routes, &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"reasoning_content":"the plan"`)
	assert.NotContains(t, w.Body.String(), `"reasoning"`, "one name outward")
}

func TestOpenAIStream_ReasoningFieldNameIsNormalized(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{Provider: vllmReasoningUpstream(t, true), ProviderModel: "m", ProviderRow: &model.Provider{}}}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleStream(c, routes, &domain.OpenAIRequest{Stream: true, Model: "m",
		Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"reasoning_content":"the plan"`)
	assert.NotContains(t, w.Body.String(), `"reasoning"`, "one name outward")
	assert.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"))
}

func TestMessagesNonStream_ReasoningFieldBecomesAThinkingBlock(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "log", `{"blocklist":["ZZZ_NO_MATCH_ZZZ"]}`)

	h, _ := retestMessagesHandler(t, db, nil, nil, vllmReasoningUpstream(t, false))
	w := retestMessagesPost(t, h, "")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp domain.AnthropicResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Content, 2, "%+v", resp.Content)
	assert.Equal(t, "thinking", resp.Content[0].Type)
	assert.Equal(t, "the plan", resp.Content[0].Thinking)
	assert.Equal(t, "text", resp.Content[1].Type)
	assert.Equal(t, "the answer", resp.Content[1].Text)
}

func TestMessagesStream_ReasoningFieldBecomesAThinkingBlock(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "log", `{"blocklist":["ZZZ_NO_MATCH_ZZZ"]}`)

	h, _ := retestMessagesHandler(t, db, nil, nil, vllmReasoningUpstream(t, true))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	h.HandleMessages(c)

	body := w.Body.String()
	assert.Contains(t, body, `"type":"thinking"`, "body=%s", body)
	assert.Contains(t, body, `"thinking":"the plan","type":"thinking_delta"`, "body=%s", body)
	assert.Contains(t, body, `"text":"the answer","type":"text_delta"`, "body=%s", body)
}

func TestExtractGuardrailTextFromBody_ReadsEitherReasoningName(t *testing.T) {
	t.Parallel()

	got := extractGuardrailTextFromBody([]byte(`{"choices":[{"message":{"content":"the answer","reasoning":"the plan"}}]}`), "/v1/chat/completions")
	assert.Contains(t, got, "the plan")
}

// vLLM's created_cache_tokens (what the engine's KV prefix cache wrote) is
// recorded on the usage row and takes no price; the client never sees it.
func TestUsageRow_RecordsEngineCacheCreatedTokens(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":3000,"completion_tokens":10,"total_tokens":3010,` +
			`"prompt_tokens_details":{"cached_tokens":2304,"created_cache_tokens":696}}}`))
	}))
	defer server.Close()

	h := &OpenAIHandler{usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
	routes := []*router.RouteResult{{
		Provider:      provider.NewOpenAICompatibleWithTransport("vllm", server.URL, 10*time.Second, &http.Transport{}),
		ProviderModel: "m", ProviderRow: &model.Provider{},
	}}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	h.handleNonStream(c, routes, &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.NotContains(t, w.Body.String(), "created_cache_tokens", "not re-emitted to the client")

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	require.Len(t, rows, 1)
	assert.Equal(t, 2304, rows[0].CacheReadTokens)
	assert.Equal(t, 696, rows[0].EngineCacheCreatedTokens, "recorded")
	assert.Equal(t, 0, rows[0].CacheCreationTokens, "not the Anthropic cache write: that one is priced")
	assert.Zero(t, rows[0].Cost, "takes no price (this route has no prices and no cache rule)")
}

// The Anthropic-facing paths record the same count: non-stream through the
// service result, stream through the stream translator's usage frames.
func TestMessagesUsageRow_RecordsEngineCacheCreatedTokens(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	db, _ := retestSetup(t, "keyword_filter", "log", `{"blocklist":["ZZZ_NO_MATCH_ZZZ"]}`)

	h, _ := retestMessagesHandler(t, db, nil, nil, vllmCacheUsageUpstream(t))
	w := retestMessagesPost(t, h, "")
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var rows []model.UsageLog
	require.Eventually(t, func() bool {
		db.Order("id").Find(&rows)
		return len(rows) >= 1
	}, 3*time.Second, 10*time.Millisecond)
	require.Len(t, rows, 1)
	assert.Equal(t, 696, rows[0].EngineCacheCreatedTokens, "recorded")
	assert.Equal(t, 2304, rows[0].CacheReadTokens)
	assert.Equal(t, 0, rows[0].CacheCreationTokens, "not the priced Anthropic cache write")
}

// vllmCacheUsageUpstream answers like a vLLM server that reports what its KV
// prefix cache wrote: non-stream with created_cache_tokens in the usage, and
// a stream whose usage-only trailing frame carries it.
func vllmCacheUsageUpstream(t *testing.T) provider.Provider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stream") == "" && !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			var body struct {
				Stream bool `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if !body.Stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(vllmCacheUsageChat))
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(chunkLine(contentChunk("ok")) + chunkLine(finishChunk("stop")) +
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":3000,"completion_tokens":5,"total_tokens":3005,"prompt_tokens_details":{"cached_tokens":2304,"created_cache_tokens":696}}}` + "\n\n" +
			"data: [DONE]\n\n"))
	}))
	t.Cleanup(server.Close)
	return provider.NewOpenAICompatibleWithTransport("vllm", server.URL, 10*time.Second, &http.Transport{})
}

const vllmCacheUsageChat = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3000,"completion_tokens":5,"total_tokens":3005,"prompt_tokens_details":{"cached_tokens":2304,"created_cache_tokens":696}}}`
