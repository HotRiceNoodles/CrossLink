package handler

// /v1/responses 内容日志回归:开关开启后 usage 行必须记录"最后一条用户输入
// + 模型回复文本",四条路径(3A 原样透传 / 3B 翻译 × 非流式 / 流式)全覆盖——
// 此前两条落库路径从不写这两个字段,日志详情里永远看不到内容。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// responses3BStreamingProvider is a 3B (translation) upstream whose stream
// replays canned chat chunks.
type responses3BStreamingProvider struct{ chunks []domain.SSEChunk }

func (p *responses3BStreamingProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "unused"}}}}, nil
}
func (p *responses3BStreamingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, len(p.chunks))
	for _, c := range p.chunks {
		ch <- c
	}
	close(ch)
	return ch, nil
}
func (p *responses3BStreamingProvider) Name() string { return "resp-3b-stream" }

var _ provider.Provider = (*responses3BStreamingProvider)(nil)

func doResponsesBody(t *testing.T, h *ResponsesHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.POST("/v1/responses", h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// contentString reads a nullable usage-log text column.
func contentString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// A conversation-shaped input: the LAST user message is a typed-parts array,
// and a tool exchange sits before it — neither may be picked instead.
const responsesConversationInput = `[
  {"role":"developer","content":"be brief"},
  {"role":"user","content":"first question"},
  {"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},
  {"type":"function_call_output","call_id":"c1","output":"42"},
  {"role":"user","content":[{"type":"input_text","text":"look at this"},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}
]`

// A completed Responses body: reasoning, one message and a function call —
// only the message text is the reply.
const responsesCompletedBody = `{"id":"resp_1","object":"response","status":"completed",` +
	`"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking…"}]},` +
	`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello!"}]},` +
	`{"type":"function_call","call_id":"c1","name":"f","arguments":"{\"a\":1}"}],` +
	`"usage":{"input_tokens":3,"output_tokens":2}}`

const responsesDeltaSSE = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"Hel"}` + "\n\n" +
	"event: response.reasoning_summary_text.delta\n" +
	`data: {"type":"response.reasoning_summary_text.delta","delta":"not reply text"}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"lo!"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":3,"output_tokens":2}}}` + "\n\n"

// newContentLoggedResponses builds the handler over the given upstream with
// the content log switched ON, and returns the usage DB to read the row back.
func newContentLoggedResponses(t *testing.T, extraCfg string, prov provider.Provider) (*ResponsesHandler, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	svc.SetContentLogEnabled(true)
	return NewResponsesHandler(newImageTestResolverFor(t, extraCfg, prov), svc, nil, nil, nil, nil, nil), db
}

// 3A 非流式:原样透传的响应体里只有 message 文本算回复。
func TestResponsesContentLog_NonStreamRaw(t *testing.T) {
	h, db := newContentLoggedResponses(t, `{"supports_responses":true}`, &fakeResponses3AProvider{raw: []byte(responsesCompletedBody)})
	w := doResponsesBody(t, h, `{"model":"test-model","input":"hello there"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, "hello there", contentString(rows[0].UserMessage))
	assert.Equal(t, "Hello!", contentString(rows[0].ModelResponse), "reasoning summary and tool arguments are not reply text")
}

// 3B 非流式:翻译后的响应同样落内容。
func TestResponsesContentLog_NonStreamTranslated(t *testing.T) {
	h, db := newContentLoggedResponses(t, ``, &responses3BCapturingProvider{})
	w := doResponsesBody(t, h, `{"model":"test-model","input":[{"role":"user","content":"first"},{"role":"assistant","content":"an answer"},{"role":"user","content":"follow-up question"}]}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, "follow-up question", contentString(rows[0].UserMessage), "the LAST user message is recorded, not the first")
	assert.Equal(t, "ok", contentString(rows[0].ModelResponse))
}

// 3A 流式:回复 = output_text 增量,推理摘要增量不算。
func TestResponsesContentLog_StreamRaw(t *testing.T) {
	h, db := newContentLoggedResponses(t, `{"supports_responses":true}`, &fakeResponses3AProvider{raw: []byte(responsesDeltaSSE)})
	w := doResponsesBody(t, h, `{"model":"test-model","stream":true,"input":`+responsesConversationInput+`}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, "look at this", contentString(rows[0].UserMessage), "typed-parts content: text only, the image part is not text")
	assert.Equal(t, "Hello!", contentString(rows[0].ModelResponse))
}

// 3B 流式:回复 = 聊天增量 content,reasoning_content 不算。
func TestResponsesContentLog_StreamTranslated(t *testing.T) {
	stop := "stop"
	p := &responses3BStreamingProvider{chunks: []domain.SSEChunk{
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Role: "assistant"}}}}},
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "ok"}}}}},
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: " then"}}}}},
		{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{ReasoningContent: "not reply text"}, FinishReason: &stop}}}},
		{Chunk: &domain.OpenAIChunk{Usage: &domain.OpenAIChunkUsage{PromptTokens: 3, CompletionTokens: 2}}},
	}}
	h, db := newContentLoggedResponses(t, ``, p)
	w := doResponsesBody(t, h, `{"model":"test-model","stream":true,"input":"hello there"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Equal(t, "hello there", contentString(rows[0].UserMessage))
	assert.Equal(t, "ok then", contentString(rows[0].ModelResponse))
}

// 开关关闭(默认):不落内容——与 chat/messages 的行为一致。
func TestResponsesContentLog_OffByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	h := NewResponsesHandler(newImageTestResolverFor(t, `{"supports_responses":true}`, &fakeResponses3AProvider{raw: []byte(responsesCompletedBody)}), svc, nil, nil, nil, nil, nil)
	w := doResponsesBody(t, h, `{"model":"test-model","input":"hello there"}`)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	rows := waitForUsageRows(t, db, 1)
	assert.Empty(t, contentString(rows[0].UserMessage))
	assert.Empty(t, contentString(rows[0].ModelResponse))
}

func TestResponsesLastUserInput(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, input, want string }{
		{"bare string", `"hello there"`, "hello there"},
		{"easy messages, last user wins", `[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]`, "c"},
		{"typed parts: text only", `[{"role":"user","content":[{"type":"input_text","text":"one"},{"type":"input_image","image_url":"x"},{"type":"input_text","text":"two"}]}]`, "one\ntwo"},
		{"tool exchange is not a user message", responsesConversationInput, "look at this"},
		{"null", `null`, ""},
		{"empty", ``, ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, responsesLastUserInput(&domain.ResponsesRequest{Input: json.RawMessage(tc.input)}))
		})
	}
}

func TestResponsesReplyText(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "Hello!", responsesReplyText([]byte(responsesCompletedBody)))
	two := `{"output":[{"type":"message","content":[{"type":"output_text","text":"a"}]},{"type":"message","content":[{"type":"output_text","text":"b"}]}]}`
	assert.Equal(t, "a\nb", responsesReplyText([]byte(two)))
	assert.Empty(t, responsesReplyText([]byte(`not json`)))
}
