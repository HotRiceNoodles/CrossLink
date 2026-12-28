package admin

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The playground's streams record the time until the model's first output
// reached the gateway — the usage row's first_token_ms, as the gateway's
// streams record theirs. None of them did: not the chat stream, and not
// Responses on either lane, so the log detail and the dashboards had no
// first-token time for any playground call.

// pgTTFTHold is how long the slow-start upstreams below hold the model's first
// writing, after opening the stream at once.
const pgTTFTHold = 80 * time.Millisecond

// pgAfterPause sends head at once, then holds the rest for a while — an
// upstream that opens its stream promptly and takes time to write.
type pgAfterPause struct {
	head  string
	rest  string
	pause time.Duration
	stage int
	r     *strings.Reader // the rest, once the pause is over
}

func (r *pgAfterPause) Read(p []byte) (int, error) {
	if r.stage == 0 {
		r.stage = 1
		return strings.NewReader(r.head).Read(p)
	}
	if r.stage == 1 {
		r.stage = 2
		time.Sleep(r.pause)
		r.r = strings.NewReader(r.rest)
	}
	return r.r.Read(p)
}

// pgSlowStartChat opens its chat stream at once with a delta that carries only
// the assistant's role, then holds the model's first writing for pgTTFTHold.
type pgSlowStartChat struct {
	pgStreamProvider
	first domain.OpenAIChunkDelta
}

func (p *pgSlowStartChat) StreamChat(_ context.Context, _ *domain.OpenAIRequest, _ string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 4)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Role: "assistant"}}}}}
	go func() {
		time.Sleep(pgTTFTHold)
		stop := "stop"
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: p.first}}}}
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{FinishReason: &stop}},
			Usage: &domain.OpenAIChunkUsage{PromptTokens: 10, CompletionTokens: 5}}}
		ch <- domain.SSEChunk{Done: true}
		close(ch)
	}()
	return ch, nil
}

// pgSlowStartResponses is a passthrough (3A) upstream whose stream opens at
// once and holds the model's first writing for pgTTFTHold.
type pgSlowStartResponses struct {
	pgResponsesUpstream
	head, rest string
}

func (p *pgSlowStartResponses) Responses(context.Context, []byte, string) (io.ReadCloser, int, error) {
	return io.NopCloser(&pgAfterPause{head: p.head, rest: p.rest, pause: pgTTFTHold}), http.StatusOK, nil
}

// A passthrough stream's bookkeeping — none of it is a token — and the model's
// first writing after it.
const pgTTFTOpening = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}` + "\n\n" +
	"event: response.in_progress\ndata: " + `{"type":"response.in_progress","response":{"id":"resp_1","status":"in_progress","output":[]}}` + "\n\n" +
	"event: response.content_part.added\ndata: " + `{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}` + "\n\n"
const pgTTFTFirstWriting = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello"}` + "\n\n"
const pgTTFTCompleted = "event: response.completed\ndata: " + `{"type":"response.completed","response":` + pgRespObject + `}` + "\n\n"

// What the model may write first, on the chat wire (the playground's chat
// stream and the translated Responses lane).
var pgTTFTFirstDeltas = []struct {
	name  string
	first domain.OpenAIChunkDelta
}{
	{"reply text", domain.OpenAIChunkDelta{Content: "hello"}},
	{"reasoning, with no reply text", domain.OpenAIChunkDelta{ReasoningContent: "thinking"}},
	{"a refusal", domain.OpenAIChunkDelta{Refusal: "I cannot"}},
	{"a tool call's name, with no arguments", domain.OpenAIChunkDelta{ToolCalls: []domain.OpenAIChunkToolCall{{Index: 0, ID: "call_1", Type: "function", Function: domain.OpenAIChunkFunctionCall{Name: "get_weather"}}}}},
}

// assertFirstTokenTimed checks a stream's row: its first token is timed, and it
// is the model's first writing — which the upstream held for pgTTFTHold — not
// the stream's opening, which came at once.
func assertFirstTokenTimed(t *testing.T, row model.UsageLog) int {
	t.Helper()
	require.NotNil(t, row.FirstTokenMs, "the stream's first token is timed")
	assert.GreaterOrEqual(t, *row.FirstTokenMs, 40, "the clock starts with the model's first writing, which the upstream held for %v — not with the stream opening, which came at once", pgTTFTHold)
	assert.LessOrEqual(t, *row.FirstTokenMs, row.LatencyMs, "the first token cannot arrive after the stream ended")
	return *row.FirstTokenMs
}

func TestPlayground_StreamChat_RecordsTimeToFirstToken(t *testing.T) {
	t.Parallel()
	for _, tc := range pgTTFTFirstDeltas {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, _, w := runPlaygroundChatWith(t, true, &pgSlowStartChat{pgStreamProvider: pgStreamProvider{name: "fake"}, first: tc.first})
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			ms := assertFirstTokenTimed(t, waitForPlaygroundRow(t, db))
			// The console is told what the row records.
			ev := playgroundUsageEvent(t, w.Body.String())
			require.NotNil(t, ev.FirstTokenMs, "the usage event carries the time to first token")
			assert.Equal(t, ms, *ev.FirstTokenMs)
			assert.GreaterOrEqual(t, ev.LatencyMs, int64(ms), "the whole answer takes at least as long as its first token")
		})
	}
}

// A whole answer has no first token — here as on /v1/chat/completions.
func TestPlayground_Chat_NonStreamHasNoFirstToken(t *testing.T) {
	t.Parallel()
	db, _, w := runReasoningPlayground(t, false)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Nil(t, waitForPlaygroundRow(t, db).FirstTokenMs)
}

func TestPlaygroundResponses_PassthroughStream_RecordsTimeToFirstToken(t *testing.T) {
	t.Parallel()
	up := &pgSlowStartResponses{
		pgResponsesUpstream: pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}},
		head:                pgTTFTOpening,
		rest:                pgTTFTFirstWriting + pgTTFTCompleted,
	}
	h, db := newResponsesPlaygroundWith(t, up, pgRespExtra)
	c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)
	h.Responses(c)

	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "event: response.completed", "the upstream's stream is relayed as is")
	assertFirstTokenTimed(t, waitForPlaygroundRow(t, db))
}

func TestPlaygroundResponses_TranslatedStream_RecordsTimeToFirstToken(t *testing.T) {
	t.Parallel()
	for _, tc := range pgTTFTFirstDeltas {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, db := newResponsesPlaygroundWith(t, &pgSlowStartChat{pgStreamProvider: pgStreamProvider{name: "fake"}, first: tc.first}, "")
			c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)
			h.Responses(c)

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			assert.Contains(t, w.Body.String(), "event: response.completed", "the stream ran to its terminal event")
			assertFirstTokenTimed(t, waitForPlaygroundRow(t, db))
		})
	}
}

// A whole answer has no first token on either Responses lane.
func TestPlaygroundResponses_NonStreamHasNoFirstToken(t *testing.T) {
	t.Parallel()
	h, db := newResponsesPlayground(t, pgRespObject, pgRespExtra)
	c, w := responsesContext(t, pgRespRequest)
	h.Responses(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Nil(t, waitForPlaygroundRow(t, db).FirstTokenMs, "passthrough")

	h, db = newResponsesPlayground(t, "", `{"cache_read_multiplier":0.5}`)
	c, w = responsesContext(t, pgRespRequest)
	h.Responses(c)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Nil(t, waitForPlaygroundRow(t, db).FirstTokenMs, "translated")
}

// The passthrough relay notes the first token as its event reaches the gateway,
// in either guardrail mode. Under a strict guardrail the client receives the
// stream only at its end; the time noted is still the upstream's.
func TestPgCopySSEGuarded_NotesTheFirstTokenAsItArrives(t *testing.T) {
	t.Parallel()
	const rest = pgTTFTFirstWriting + pgTTFTCompleted
	for _, mode := range []string{"window", "strict"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			gin.SetMode(gin.TestMode)
			svc := guardrailSvcForRelay(t, mode)
			c, _ := newTestContext(t, http.MethodPost, "/admin/api/playground/responses", nil)
			c.Set(playgroundStartKey, time.Now())
			pgCopySSEGuarded(c, io.NopCloser(&pgAfterPause{head: pgTTFTOpening, rest: rest, pause: pgTTFTHold}), svc, "fake-model")
			assert.GreaterOrEqual(t, playgroundFirstTokenMs(c), int64(40), "the upstream held its first writing for %v", pgTTFTHold)
		})
	}

	// The stream's bookkeeping alone is not a token.
	t.Run("opening only", func(t *testing.T) {
		t.Parallel()
		gin.SetMode(gin.TestMode)
		c, _ := newTestContext(t, http.MethodPost, "/admin/api/playground/responses", nil)
		c.Set(playgroundStartKey, time.Now())
		pgCopySSEGuarded(c, io.NopCloser(strings.NewReader(pgTTFTOpening)), nil, "fake-model")
		assert.Equal(t, int64(0), playgroundFirstTokenMs(c), "created, in_progress and an empty part are no token")
	})
}

func TestPlaygroundFirstToken_NotedOnce(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	c, _ := newTestContext(t, http.MethodPost, "/admin/api/playground/stream", nil)
	assert.Equal(t, int64(0), playgroundFirstTokenMs(c), "nothing noted")

	c.Set(playgroundStartKey, time.Now().Add(-time.Second))
	assert.Equal(t, int64(0), playgroundFirstTokenMs(c), "a start alone times nothing")

	notePlaygroundFirstToken(c)
	first := playgroundFirstTokenMs(c)
	time.Sleep(15 * time.Millisecond)
	notePlaygroundFirstToken(c)
	assert.Equal(t, first, playgroundFirstTokenMs(c), "the first token is timed once: later writing does not move it")
	assert.GreaterOrEqual(t, first, int64(1000))

	assert.Equal(t, int64(412), nullableMs(412))
	assert.Nil(t, nullableMs(0), "no first token is told to the console as null")
}
