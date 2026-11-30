package admin

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A stream the upstream cut short must reach the client as an interrupted
// one (audit #19, follow-up). The provider closes its channel without a Done
// chunk exactly when the upstream stalled, was reset, or sent an error frame;
// the translated stream used to finish any closed channel with a synthetic
// response.completed, and the native relay closed silently on a reset.

var errPgStreamOnly = errors.New("this provider only serves streams")

// pgCutStreamProvider emits one chunk and closes the channel the way the
// provider layer does when the upstream is interrupted: no Done chunk.
type pgCutStreamProvider struct{ name string }

func (p *pgCutStreamProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, errPgStreamOnly
}

func (p *pgCutStreamProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	ch := make(chan domain.SSEChunk, 2)
	ch <- domain.SSEChunk{Chunk: &domain.OpenAIChunk{Choices: []domain.OpenAIChunkChoice{{Delta: domain.OpenAIChunkDelta{Content: "half an ans"}}}}}
	close(ch)
	return ch, nil
}

func (p *pgCutStreamProvider) Name() string { return p.name }

func TestPlaygroundResponses_TranslatedStreamCutShortIsNotCompleted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reg := provider.NewRegistry()
	reg.Register("fake", &pgCutStreamProvider{name: "fake"})
	resolver := router.NewResolver(reg, &pgModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(pgUsageDB(t))), nil, nil, nil, nil, nil)

	body := pgRespGuardRequest(t, h, true).Body.String()

	assert.Contains(t, body, `"type":"stream_error"`)
	assert.Contains(t, body, "upstream stream interrupted")
	assert.NotContains(t, body, "response.completed", "a cut-off stream must not be dressed up as a complete answer")
	assert.NotContains(t, body, "[DONE]")
}

func TestPlaygroundResponses_NativeStreamEndingEarlyIsReported(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const delta = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hel\"}\n\n"
	for _, tc := range []struct {
		name, sse, wantError string
	}{
		{"reset before the terminal event", delta, "upstream stream ended before completion"},
		{"terminal event then close", delta + "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\"}}\n\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &pgRespNativeProvider{name: "native", sse: tc.sse}
			h := pgNativeHandler(t, pgUsageDB(t), nil, p)

			body := pgNativeRequest(t, h, true, nil).Body.String()

			assert.Contains(t, body, `"delta":"hel"`, "what arrived is relayed")
			if tc.wantError == "" {
				assert.NotContains(t, body, "stream_error", "a completed stream closes without an error event")
				return
			}
			assert.Contains(t, body, `"type":"stream_error"`)
			assert.Contains(t, body, tc.wantError)
			assert.Equal(t, 1, strings.Count(body, `"type":"stream_error"`), "one closing event, not one per cause")
		})
	}
}

// pgPrefixThenHangBody delivers its prefix, then blocks until the stream
// context ends: an upstream that finished the answer and kept the connection.
type pgPrefixThenHangBody struct {
	prefix io.Reader
	ctx    context.Context
}

func (b *pgPrefixThenHangBody) Read(p []byte) (int, error) {
	if b.prefix != nil {
		n, err := b.prefix.Read(p)
		if err == io.EOF {
			b.prefix = nil
		}
		if n > 0 {
			return n, nil
		}
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *pgPrefixThenHangBody) Close() error { return nil }

// The whole-stream cap is reported only when it is what cut the stream. An
// upstream that had already sent its terminal event and then idled on an
// open connection used to draw a spurious "exceeded maximum duration" after a
// complete answer.
func TestPlaygroundResponsesNativeStream_CapAfterTerminalEventIsNotAnError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withStreamSettings(t, func() { service.SetStreamMaxDuration(200 * time.Millisecond) })
	for _, tc := range []struct {
		name, prefix, want, notWant string
	}{
		{"complete answer, connection left open", "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\"}}\n\n",
			`"type":"response.completed"`, "stream_error"},
		{"cap cut an unfinished stream", "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hel\"}\n\n",
			"stream exceeded maximum duration", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &pgHangingProvider{
				pgRespNativeProvider: pgRespNativeProvider{name: "native"},
				body: func(ctx context.Context) io.ReadCloser {
					return &pgPrefixThenHangBody{prefix: strings.NewReader(tc.prefix), ctx: ctx}
				},
			}
			h := pgHangingHandler(t, pgUsageDB(t), nil, p)

			done := make(chan string, 1)
			go func() { done <- pgNativeRequest(t, h, true, nil).Body.String() }()
			var body string
			select {
			case body = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler is still relaying a stream the cap should have ended")
			}

			assert.Contains(t, body, tc.want)
			if tc.notWant != "" {
				assert.NotContains(t, body, tc.notWant)
			}
		})
	}
}
