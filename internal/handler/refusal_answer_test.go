package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/crosslink/pkg/token"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Three answers that came back empty or wrong, none of them the client's
// doing, through the real adapters — what the upstream writes is what the
// adapter reads:
//   - a refusal the model gave as a field of its own was dropped on every
//     lane, the chat route included (it could not even read the field);
//   - text the model wrote after a tool call was dropped by the messages
//     stream;
//   - nothing to do with the answer: a tool without parameters made the
//     request itself fail (the adapter test covers the wire).

const refusalAnswer = "I cannot help with that."

// chatUpstream is an OpenAI-compatible upstream answering /chat/completions.
type chatUpstream struct {
	nonStream string
	stream    []string // SSE data payloads
	mu        sync.Mutex
	bodies    []string
}

func newChatUpstream(t *testing.T, u *chatUpstream) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(raw))
		u.mu.Unlock()
		var probe struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(raw, &probe)
		if probe.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			// The first frame is held back a little. A first token that lands in
			// the same millisecond as the request has a first-token time of 0,
			// which the ledger keeps as "no first token" (NULL) — and the test
			// below reads the time off the row. Left to chance, it failed more
			// often than not when the machine was idle.
			time.Sleep(15 * time.Millisecond)
			for _, data := range u.stream {
				_, _ = io.WriteString(w, "data: "+data+"\n\n")
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, u.nonStream)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// chatHandlerFor mounts an OpenAI-compatible upstream behind "test-model".
func chatHandlerFor(t *testing.T, srv *httptest.Server) (*OpenAIHandler, *gorm.DB) {
	t.Helper()
	usageSvc, db := newUsageSvc(t)
	reg := provider.NewRegistry()
	reg.Register("fake", provider.NewOpenAICompatible("fake", srv.URL, 5*time.Second))
	resolver := router.NewResolver(reg, &retestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, nil, nil, nil), db
}

const refusedNonStream = `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"` + refusalAnswer + `"},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`

var refusedStream = []string{
	`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":null,"refusal":"I cannot "},"finish_reason":null}]}`,
	`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"refusal":"help with that."},"finish_reason":"content_filter"}]}`,
}

func TestChat_PassesARefusalOn(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{nonStream: refusedNonStream})
	h, _ := chatHandlerFor(t, up)

	w := postGateway(t, h, `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"refusal":"`+refusalAnswer+`"`, "the field survives the gateway's own decode and encode")
	assert.Contains(t, w.Body.String(), `"content":null`)
	assert.Contains(t, w.Body.String(), `"finish_reason":"content_filter"`)
}

func TestChatStream_PassesRefusalDeltasOnAndBooksThem(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{stream: refusedStream})
	h, db := chatHandlerFor(t, up)

	w := postGateway(t, h, `{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	assert.Contains(t, body, `"refusal":"I cannot "`)
	assert.Contains(t, body, `"refusal":"help with that."`)
	assert.Equal(t, 1, strings.Count(body, "data: [DONE]"))

	// No usage frame came: the refusal is output, and it is the first token.
	row := waitForUsageRows(t, db, 1)[0]
	assert.Equal(t, token.Estimate(refusalAnswer), row.OutputTokens)
	require.NotNil(t, row.FirstTokenMs, "a refusal is the first token of its stream")
}

func TestMessages_ARefusalIsTheAnswer(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{nonStream: refusedNonStream})
	db, _ := retestSetup(t, "keyword_filter", "block", `{"blocklist":["NEVER-MATCHES-0f3a"]}`)
	h, _ := retestMessagesHandler(t, db, nil, nil, provider.NewOpenAICompatible("fake", up.URL, 5*time.Second))

	w := postMessages(t, h, `{"model":"test-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var resp domain.AnthropicResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Content, 1)
	assert.Equal(t, "text", resp.Content[0].Type)
	assert.Equal(t, refusalAnswer, resp.Content[0].Text, "the client used to get a text block with nothing in it")
	assert.Equal(t, "refusal", resp.StopReason)
}

func TestMessagesStream_ARefusalIsStreamedAsText(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{stream: refusedStream})
	db, _ := retestSetup(t, "keyword_filter", "block", `{"blocklist":["NEVER-MATCHES-0f3a"]}`)
	h, _ := retestMessagesHandler(t, db, nil, nil, provider.NewOpenAICompatible("fake", up.URL, 5*time.Second))

	w := postMessages(t, h, `{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	assert.Contains(t, body, `"text":"I cannot "`)
	assert.Contains(t, body, `"text":"help with that."`)
	assert.Contains(t, body, `"stop_reason":"refusal"`)
	assert.Contains(t, body, "event: message_stop")
}

// The shape the audit reproduced: the model says something, calls a tool, and
// says something after it. The text after the call never reached the client.
func TestMessagesStream_TextAfterAToolCallIsDelivered(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{stream: []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"I will check the weather. "},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":" Let me know if you need more."},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"Osaka\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":20,"completion_tokens":14,"total_tokens":34}}`,
	}})
	db, _ := retestSetup(t, "keyword_filter", "block", `{"blocklist":["NEVER-MATCHES-0f3a"]}`)
	h, _ := retestMessagesHandler(t, db, nil, nil, provider.NewOpenAICompatible("fake", up.URL, 5*time.Second))

	w := postMessages(t, h, `{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"get_weather","description":"w","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()

	for _, want := range []string{
		`"text":"I will check the weather. "`,
		`"id":"call_9","input":{},"name":"get_weather","type":"tool_use"`,
		`"partial_json":"{\"city\":\"Osaka\"}"`,
		`"text":" Let me know if you need more."`,
	} {
		assert.Contains(t, body, want)
	}
	before, tool, after := strings.Index(body, "I will check the weather. "), strings.Index(body, `"type":"tool_use"`), strings.Index(body, "Let me know if you need more.")
	assert.Less(t, before, tool)
	assert.Less(t, tool, after, "the text after the tool call follows the tool block")
	assert.Contains(t, body, `"stop_reason":"tool_use"`)
	assert.Equal(t, 3, strings.Count(body, "event: content_block_stop"), "three blocks, each closed")
}

func TestResponses_ARefusalIsAPartOfItsOwn(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{nonStream: refusedNonStream})
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "fake", prov: provider.NewOpenAICompatible("fake", up.URL, 5*time.Second), weight: 1})

	w := f.postBody(t, `{"model":"test-model","input":"hi"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), `"content":[{"type":"refusal","refusal":"`+refusalAnswer+`"}]`,
		"the client used to get a response with no output at all")
	assert.Contains(t, w.Body.String(), `"status":"incomplete"`)
}

func TestResponsesStream_ARefusalIsStreamedAsAPart(t *testing.T) {
	t.Parallel()

	up := newChatUpstream(t, &chatUpstream{stream: refusedStream})
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "fake", prov: provider.NewOpenAICompatible("fake", up.URL, 5*time.Second), weight: 1})

	w := f.postBody(t, `{"model":"test-model","input":"hi","stream":true}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	body := w.Body.String()
	assert.Equal(t, 2, strings.Count(body, "event: response.refusal.delta\n"), "one refusal.delta per upstream delta")
	assert.Contains(t, body, `"delta":"I cannot "`)
	assert.Contains(t, body, "event: response.refusal.done\n")
	assert.Contains(t, body, `"refusal":"`+refusalAnswer+`"`)
	// The upstream flags the turn as content_filter: the stream ends incomplete,
	// with an event of that name, and says why.
	assert.Contains(t, body, "event: response.incomplete\n")
	assert.Contains(t, body, `"incomplete_details":{"reason":"content_filter"}`)
	assert.NotContains(t, body, "event: response.completed\n")
	assert.NotContains(t, body, "response.output_text.delta")
}

// The refusal is the model's writing, so the guardrail reads it — and writes
// a mask back into the field it came from.
func TestChatGuardrail_ReadsARefusal(t *testing.T) {
	t.Parallel()

	t.Run("a blocked word in a refusal blocks the answer", func(t *testing.T) {
		t.Parallel()
		db, gs := retestSetup(t, "keyword_filter", "block", `{"blocklist":["SECRET"]}`)
		p := &fakeNonStreamProvider{name: "retest", resp: &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
			Message: domain.OpenAIMessage{Role: "assistant", Content: nil, Refusal: "I cannot help with SECRET."},
		}}}}
		h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.handleNonStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Model: "synthetic",
			Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refusal")
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "guardrail_blocked")
	})

	t.Run("a credential in a refusal is masked in the refusal", func(t *testing.T) {
		t.Parallel()
		db, gs := retestSetup(t, "credential_detection", "mask", `{}`)
		cred := "sk_live_" + strings.Repeat("a", 30)
		p := &fakeNonStreamProvider{name: "retest", resp: &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{
			Message: domain.OpenAIMessage{Role: "assistant", Content: nil, Refusal: "I cannot use " + cred + " for that."},
		}}}}
		h := &OpenAIHandler{guardrailSvc: gs, usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db))}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		h.handleNonStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Model: "synthetic",
			Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refusal")
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.NotContains(t, w.Body.String(), "sk_live_", "the mask is written into the refusal field")
		assert.Contains(t, w.Body.String(), `"refusal":"I cannot use `)
	})

	t.Run("in a stream too, under the strict mode", func(t *testing.T) {
		t.Parallel()
		db, gs := retestSetup(t, "credential_detection", "mask", `{}`)
		gs.SetStreamMode("strict")
		usageSvc := service.NewUsageService(repository.NewUsageLogRepo(db))
		cred := "sk_live_" + strings.Repeat("b", 30)
		p := &framesStreamProvider{frames: []domain.SSEChunk{
			deltaChunk(domain.OpenAIChunkDelta{Refusal: "I cannot use "}, ""),
			deltaChunk(domain.OpenAIChunkDelta{Refusal: cred + " for that."}, ""),
			deltaChunk(domain.OpenAIChunkDelta{}, "content_filter"),
		}}
		h := &OpenAIHandler{guardrailSvc: gs, usageSvc: usageSvc}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Request.Header.Set("Accept", "text/event-stream")
		h.handleStream(c, pricedRetestRoutes(p), &domain.OpenAIRequest{Stream: true, Model: "synthetic",
			Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}, nil, 0, time.Now(), "refusal")
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.NotContains(t, w.Body.String(), "sk_live_", "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), `"refusal":"I cannot use "`)
		assert.Contains(t, w.Body.String(), "data: [DONE]")
	})
}
