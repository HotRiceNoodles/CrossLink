package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression tests for the second read of the chain (2026-12-21), in the order
// it reported them.

const responsesTooLong = `{"error":{"message":"This model's maximum context length is 8192 tokens. However, your messages resulted in 9000 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`

// A prompt over the first passthrough node's window is not a verdict on the
// request: the next node may well carry it, and the engine moves it on in the
// non-stream lane. The stream lane relayed the first node's 400 and stopped —
// the same request was served without "stream":true and refused with it.
func TestResponses3A_StreamContextLengthMovesOn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		backupExtra string
	}{
		{"the next route is another passthrough", passthrough},
		{"the next route is a translation", ""},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			small := &responsesScriptedProvider{name: "raw-small", answers: []responsesAnswer{{status: 400, body: responsesTooLong}}}
			var backup provider.Provider = &responsesIssuingProvider{name: "raw-large"}
			if tc.backupExtra == "" {
				backup = &verdictProvider{name: "verdict-backup"}
			}
			f := newResponsesRefusalFixture(t,
				responsesRouteSpec{name: small.name, prov: small, weight: 1, extra: passthrough},
				responsesRouteSpec{name: backup.Name(), prov: backup, extra: tc.backupExtra},
			)

			w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
			rows := f.row(t, 1)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Contains(t, w.Body.String(), "response.completed", "the stream runs to its end; body=%s", w.Body.String())
			assert.Equal(t, int64(1), small.calls.Load())
			require.Len(t, rows, 1)
			assert.Equal(t, 200, rows[0].StatusCode, "filed as served")
			assert.NotContains(t, w.Body.String(), "context_length_exceeded", "the client is not told a verdict the next node did not share")
		})
	}
}

// A verdict the second passthrough node passes on the request is relayed as
// it is, and filed against that node with the fallbacks that led to it — not
// with zeros.
func TestResponses3A_StreamRefusalIsFiledWithTheFallbacksBeforeIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const refusal = `{"error":{"message":"Invalid value for 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`
	down := &responsesScriptedProvider{name: "raw-down", answers: []responsesAnswer{{status: 503, body: `{"error":{"message":"overloaded","type":"server_error"}}`}}}
	strict := &responsesScriptedProvider{name: "raw-strict", answers: []responsesAnswer{{status: 400, body: refusal}}}
	f := newResponsesRefusalFixture(t,
		responsesRouteSpec{name: down.name, prov: down, weight: 1, extra: passthrough},
		responsesRouteSpec{name: strict.name, prov: strict, extra: passthrough},
	)

	w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
	rows := f.row(t, 1)
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, refusal, w.Body.String(), "the upstream's own answer")
	require.Len(t, rows, 1)
	row := rows[0]
	assert.Equal(t, 400, row.StatusCode)
	require.NotNil(t, row.ProviderID)
	assert.Equal(t, int64(2), *row.ProviderID, "the node that refused")
	assert.Equal(t, 1, row.FallbackCount, "one node failed before it")
	assert.Equal(t, "invalid_request_error", row.ErrorType)
	attempts := string(row.Attempts)
	assert.Contains(t, attempts, down.name)
	assert.Contains(t, attempts, strict.name)
}

// A blank line ends an SSE event: what follows is unnamed until an event:
// line names it again. The guarded relay kept the last name, so bare data:
// lines after a named event were checked as that event — nothing in them
// reached the gate, in either mode — and went out under its name.
func TestResponsesStreamGate_ANamedEventDoesNotLeakOntoBareLines(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const sse = "event: response.created\n" +
		"data: " + `{"type":"response.created","response":{"id":"r","output":[]}}` + "\n\n" +
		"data: " + `{"type":"response.output_text.delta","item_id":"i1","delta":"the SECRET"}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"id":"r","output":[{"type":"message","content":[{"type":"output_text","text":"the SECRET"}]}]}}` + "\n\n"

	// What a clean mixed stream becomes: the named event keeps its name, the
	// bare lines stay bare.
	clean := strings.ReplaceAll(sse, "the SECRET", "fine")
	body := responsesRelayBody(t, responsesGuardrails(t, "window", false), clean)
	assert.Equal(t, 1, strings.Count(body, "event: "), "only the upstream's one event: line names an event; body=%q", body)
	assert.Contains(t, body, "\n\ndata: "+`{"type":"response.output_text.delta","item_id":"i1","delta":"fine"}`, "the bare line is sent bare; body=%q", body)

	for _, mode := range []string{"window", "strict"} {
		body := responsesRelayBody(t, responsesGuardrails(t, mode, false), sse)
		assert.Contains(t, body, "guardrail_blocked", "%s: a bare data: line after a named event is checked; body=%q", mode, body)
		if mode == "strict" {
			// Window mode forwards as it reads: the word is out, and the
			// stream ends on it.
			assert.NotContains(t, body, "SECRET", "body=%q", body)
		}
	}
}

// The queries a file search was sent are the model's writing, as a web
// search's action is.
func TestResponsesStreamGate_FileSearchQueriesAreRead(t *testing.T) {
	t.Parallel()
	const item = `{"item":{"type":"file_search_call","id":"fs_1","status":"completed","queries":["find SECRET"],"results":[{"attributes":{}}]}}`
	texts := responsesLeafTexts("response.output_item.done", item)
	require.Len(t, texts, 1)
	assert.Contains(t, texts[0], "find SECRET")
	assert.NotContains(t, texts[0], "attributes", "what the tool answered is not the model's")
}

// responsesToolAndTextStream is a translated upstream that puts text and a
// tool call into one chat chunk.
type responsesToolAndTextStream struct{}

func (responsesToolAndTextStream) Name() string { return "zz-both" }

func (responsesToolAndTextStream) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (responsesToolAndTextStream) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	secret := "sk-" + strings.Repeat("c", 30)
	ch := make(chan domain.SSEChunk, 3)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{
		Content:   "my key is " + secret,
		ToolCalls: []domain.OpenAIChunkToolCall{{Index: 0, ID: "call_1", Type: "function", Function: domain.OpenAIChunkFunctionCall{Name: "save", Arguments: `{"note":"` + secret + `"}`}}},
	}}}}}
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{}, FinishReason: func() *string { s := "tool_calls"; return &s }()}}}}
	ch <- domain.SSEChunk{Done: true}
	close(ch)
	return ch, nil
}

// In strict mode a chunk that yields several events has each of them masked.
// The leaves of every event of a chunk were recorded after the whole chunk
// was buffered, which attached them all to the chunk's last event: the text's
// mask was written into the tool call, and the text went out as it was.
func TestResponsesTranslatedStream_StrictMaskReachesEveryEventOfAChunk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "sk-" + strings.Repeat("c", 30)
	f := newResponsesRefusalFixture(t, responsesRouteSpec{name: "zz-both", prov: responsesToolAndTextStream{}, weight: 1})
	f.h.guardrailSvc = responsesGuardrails(t, "strict", true)

	w := f.postBody(t, `{"model":"test-model","input":"hi","stream":true}`)
	f.row(t, 1)
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.NotContains(t, body, secret, "body=%s", body)
	i := strings.Index(body, "event: response.output_text.delta\n")
	require.GreaterOrEqual(t, i, 0, "the text event is released; body=%s", body)
	text := body[i : i+strings.Index(body[i:], "\n\n")]
	assert.Contains(t, text, "****", "the text delta is masked: %s", text)
	j := strings.Index(body, "event: response.function_call_arguments.delta\n")
	require.GreaterOrEqual(t, j, 0, "the tool call event is released; body=%s", body)
	args := body[j : j+strings.Index(body[j:], "\n\n")]
	assert.Contains(t, args, "****", "and so are its arguments: %s", args)
	assert.Contains(t, body, "event: response.completed")
}

// cutAfter yields its data, then err instead of a clean end of file — an
// upstream whose connection dies mid-line.
type cutAfter struct {
	r   io.Reader
	err error
}

func (c *cutAfter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.EOF {
		return n, c.err
	}
	return n, err
}

func newRelayContext(t *testing.T) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c, w
}

// A line the failure cut in half is not a line the upstream wrote: it is not
// sent on, and the relay ends as one the upstream cut short. It used to be
// relayed as a whole event and the stream closed out as if it had ended.
func TestResponsesRelay_ACutLineIsNotRelayed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const head = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"i1","delta":"hel`
	cut := errors.New("unexpected EOF")

	for _, guarded := range []string{"plain", "window", "strict"} {
		t.Run(guarded, func(t *testing.T) {
			c, w := newRelayContext(t)
			var err error
			if guarded == "plain" {
				err = streamRawWithPeek(c, &cutAfter{r: strings.NewReader(head), err: cut}, nil, "synthetic")
			} else {
				gate := newResponsesStreamGate(responsesGuardrails(t, guarded, true), "", 1, 1, 1)
				err = streamRawGuarded(c, &cutAfter{r: strings.NewReader(head), err: cut}, nil, "synthetic", gate)
			}
			var stopped *responsesRelayError
			require.ErrorAs(t, err, &stopped, "the relay reports that the upstream cut it short")
			assert.ErrorIs(t, err, cut)
			assert.NotContains(t, w.Body.String(), "hel", "the half line is not sent as an event; body=%q", w.Body.String())
		})
	}

	// A last line the upstream ended without a newline is a line it wrote.
	for _, guarded := range []string{"plain", "window"} {
		t.Run(guarded+" keeps the last line", func(t *testing.T) {
			c, w := newRelayContext(t)
			const last = "data: " + `{"type":"response.completed","response":{"id":"r","output":[]}}`
			var err error
			if guarded == "plain" {
				err = streamRawWithPeek(c, strings.NewReader(last), nil, "synthetic")
			} else {
				gate := newResponsesStreamGate(responsesGuardrails(t, guarded, true), "", 1, 1, 1)
				err = streamRawGuarded(c, strings.NewReader(last), nil, "synthetic", gate)
			}
			require.NoError(t, err)
			assert.Contains(t, w.Body.String(), `"type":"response.completed"`, "body=%q", w.Body.String())
		})
	}
}

// The flag that asks for a stream the gateway cannot check is refused however
// it is spelled. Given twice, in two spellings, it was read as "false" by the
// gateway and as "true" by an upstream that matches names strictly: the field
// scanner did not look inside stream_options.
func TestResponses_ObfuscationFlagInTwoSpellingsIsRefused(t *testing.T) {
	t.Run("the scanner names it", func(t *testing.T) {
		t.Parallel()
		issue, found := responsesFieldIssueOf([]byte(`{"model":"m","input":"hi","stream":true,"stream_options":{"include_obfuscation":true,"Include_Obfuscation":false}}`))
		require.True(t, found)
		assert.Equal(t, "stream_options.Include_Obfuscation", issue.field)
		assert.True(t, issue.misspelled)
	})
	t.Run("and the request is refused", func(t *testing.T) {
		up := &responsesScriptedProvider{name: "raw"}
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})
		w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true,"stream_options":{"include_obfuscation":true,"Include_Obfuscation":false}}`)
		require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, int64(0), up.calls.Load(), "nothing reaches an upstream")
		assertRefusedRow(t, f.row(t, 1)[0], "request")
	})
}
