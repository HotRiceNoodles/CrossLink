package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stream that ends without its terminal event did not finish — the body
// was cut, or went silent until the idle watchdog — and both lanes used to
// end for the client exactly as a complete one does: the passthrough relay
// with nothing after the last delta, the translated lane with a
// response.completed built from whatever had arrived.

const (
	rawOpening = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","output":[]}}` + "\n\n"
	rawDelta   = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"msg_1","delta":"half a sen"}` + "\n\n"
	rawDone    = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2}}}` + "\n\n"
	rawFailure = "event: error\ndata: " + `{"type":"error","code":"server_error","message":"failure inside the stream"}` + "\n\n"

	streamBrokeOff = `"code":"stream_interrupted","message":"upstream stream ended before a terminal event"`
)

func TestResponses3AStream_EndedWithoutATerminalEventIsNotACompleteAnswer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		interrupted bool
		// neverServed: the stream showed nothing at all. That is not a stream
		// the client was handed — it is its route's failure (see
		// TestResponses3A_AStreamThatShowsNothingAloneIsTheUpstreamsFailure).
		neverServed bool
	}{
		{"cut after a delta", rawOpening + rawDelta, true, false},
		{"nothing after the headers", "", true, true},
		{"cut after the bookkeeping events", rawOpening, true, false},
		{"ended by a terminal event", rawOpening + rawDelta + rawDone, false, false},
		{"a terminal event on a last line the upstream left without a newline", rawOpening + strings.TrimSuffix(rawDone, "\n"), false, false},
		{"ended by the upstream's own error frame", rawOpening + rawFailure, false, false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			up := &responsesScriptedProvider{name: "raw"}
			up.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
				return io.NopCloser(strings.NewReader(tc.body)), http.StatusOK, nil, nil
			}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: passthrough})

			w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
			body := w.Body.String()
			if tc.neverServed {
				assert.Equal(t, http.StatusBadGateway, w.Code, "body=%s", body)
				return
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", body)
			if !tc.interrupted {
				assert.NotContains(t, body, "stream_interrupted", "a stream that reached its end is not reported as broken off")
				assert.Equal(t, strings.Count(tc.body, `"type":"error"`), strings.Count(body, `"type":"error"`), "the upstream's events go out as they came")
				return
			}
			assert.True(t, strings.HasPrefix(body, tc.body), "what the upstream did send is still the client's; body=%q", body)
			assert.Contains(t, body, streamBrokeOff, "the client is told the stream broke off")
			assert.Equal(t, 1, strings.Count(body, `"type":"error"`))
			assert.NotContains(t, body, "response.completed")
		})
	}
}

// responsesShortStream is a translated upstream whose stream ends either
// after its terminal marker or without it.
type responsesShortStream struct {
	name string
	done bool
}

func (p *responsesShortStream) Name() string { return p.name }

func (p *responsesShortStream) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return &domain.OpenAIResponse{Choices: []domain.OpenAIChoice{{Message: domain.OpenAIMessage{Role: "assistant", Content: "ok"}}}}, nil
}

func (p *responsesShortStream) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 3)
	go func() {
		defer close(ch)
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, Delta: domain.OpenAIChunkDelta{Content: "half a sen"}}}}}
		if !p.done {
			return // the upstream's body ends here: no finish_reason, no [DONE]
		}
		stop := "stop"
		ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Index: 0, FinishReason: &stop}},
			Usage: &domain.OpenAIChunkUsage{PromptTokens: 3, CompletionTokens: 2}}}
		ch <- domain.SSEChunk{Done: true}
	}()
	return ch, nil
}

func TestResponses3BStream_EndedWithoutATerminalEventIsNotACompleteAnswer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		done        bool
		interrupted bool
	}{
		{"the upstream's body ends before the finish", false, true},
		{"the upstream sends its finish and [DONE]", true, false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			up := &responsesShortStream{name: "short", done: tc.done}
			f := newResponsesRefusalFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1})

			w := f.postBody(t, `{"model":"test-model","input":"hello","stream":true}`)
			body := w.Body.String()
			require.Equal(t, http.StatusOK, w.Code, "body=%s", body)
			assert.Contains(t, body, "event: response.created", "the stream opened")
			assert.Contains(t, body, `"delta":"half a sen"`, "what the upstream did write is still the client's")
			assert.Contains(t, body, "data: [DONE]", "the stream is closed for the client")
			if tc.interrupted {
				assert.Contains(t, body, streamBrokeOff, "the client is told the stream broke off")
				assert.NotContains(t, body, "response.completed", "half an answer is not presented as the whole of it")
				return
			}
			assert.NotContains(t, body, "stream_interrupted")
			assert.Contains(t, body, "event: response.completed")
		})
	}
}

// The route that kept cutting its streams is the route at fault: its circuit
// opens after the usual number, where it used to stay closed for good because
// the connection alone counted as a success.
func TestResponsesStream_CutStreamsCountAgainstTheRoute(t *testing.T) {
	const strikes = 3 // provider.NewHealthTracker's threshold
	raw := &responsesScriptedProvider{name: "raw"}
	raw.respond = func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return io.NopCloser(strings.NewReader(rawOpening + rawDelta)), http.StatusOK, nil, nil
	}
	translated := &responsesShortStream{name: "short"}
	whole := &responsesShortStream{name: "whole", done: true}

	for _, tc := range []struct {
		name string
		lane string
		spec responsesRouteSpec
		prov string
	}{
		{"passthrough", "3A", responsesRouteSpec{name: raw.name, prov: raw, weight: 1, extra: passthrough}, raw.name},
		{"translated", "3B", responsesRouteSpec{name: translated.name, prov: translated, weight: 1}, translated.name},
	} {
		tc := tc
		t.Run(tc.lane, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			f := newResponsesRefusalFixture(t, tc.spec)
			for i := 0; i < strikes; i++ {
				w := f.postBody(t, fmt.Sprintf(`{"model":"test-model","input":"hello %d","stream":true}`, i))
				require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			}
			assert.False(t, f.h.health.IsHealthyModel(tc.prov, tc.prov+"-model"), "%s: a route that cut %d streams in a row must open its circuit", tc.lane, strikes)
		})
	}

	t.Run("whole streams count for the route", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		f := newResponsesRefusalFixture(t, responsesRouteSpec{name: whole.name, prov: whole, weight: 1})
		for i := 0; i < strikes; i++ {
			w := f.postBody(t, fmt.Sprintf(`{"model":"test-model","input":"hello %d","stream":true}`, i))
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		}
		assert.True(t, f.h.health.IsHealthyModel(whole.name, whole.name+"-model"))
	})
}
