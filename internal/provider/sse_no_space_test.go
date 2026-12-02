package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On the SSE wire the space after a field's colon is optional: "data:{…}" is
// the same line as "data: {…}". Readers that demanded it saw an empty stream
// from such upstreams.

func collect(t *testing.T, ch <-chan domain.SSEChunk, err error) ([]domain.SSEChunk, domain.OpenAIChunkUsage) {
	t.Helper()
	require.NoError(t, err)
	var chunks []domain.SSEChunk
	var usage *domain.OpenAIChunkUsage
	for c := range ch {
		chunks = append(chunks, c)
		usage = domain.MergeChunkUsage(usage, cChunkUsage(c))
	}
	var out domain.OpenAIChunkUsage
	if usage != nil {
		out = *usage
	}
	return chunks, out
}

func cChunkUsage(c domain.SSEChunk) *domain.OpenAIChunkUsage {
	if c.Chunk == nil {
		return nil
	}
	return c.Chunk.Usage
}

func sseServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(body))
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(server.Close)
	return server
}

func TestOpenAICompatibleStream_FieldLinesWithoutSpace(t *testing.T) {
	t.Parallel()

	sse := "data:{\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"},\"finish_reason\":null}]}\n\n" +
		"data:{\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n" +
		"data:[DONE]\n\n"
	p := NewOpenAICompatibleWithTransport("nospace", sseServer(t, sse).URL, 10*time.Second, &http.Transport{})

	ch, err := p.StreamChat(context.Background(), &domain.OpenAIRequest{
		Model: "m", Stream: true, Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}, "")
	chunks, usage := collect(t, ch, err)

	var text string
	var finish string
	for _, c := range chunks {
		if c.Chunk == nil {
			continue
		}
		for _, choice := range c.Chunk.Choices {
			text += choice.Delta.Content
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	assert.Equal(t, "Hel", text, "a data: line without the space is still a data line")
	assert.Equal(t, "stop", finish)
	assert.Equal(t, 3, usage.PromptTokens)
	assert.Equal(t, 2, usage.CompletionTokens)
	require.NotEmpty(t, chunks)
	assert.True(t, chunks[len(chunks)-1].Done)
}

func TestAnthropicStream_FieldLinesWithoutSpace(t *testing.T) {
	t.Parallel()

	sse := "event:message_start\ndata:{\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4}}}\n\n" +
		"event:content_block_start\ndata:{\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event:content_block_delta\ndata:{\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n" +
		"event:message_delta\ndata:{\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event:message_stop\ndata:{\"type\":\"message_stop\"}\n\n"
	p, err := NewAnthropicProvider("nospace", sseServer(t, sse).URL, "k", nil, 10*time.Second)
	require.NoError(t, err)

	ch, err := p.StreamChat(context.Background(), &domain.OpenAIRequest{
		Model: "m", Stream: true, Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
	}, "k")
	chunks, usage := collect(t, ch, err)

	var text string
	var finish string
	for _, c := range chunks {
		if c.Chunk == nil {
			continue
		}
		for _, choice := range c.Chunk.Choices {
			text += choice.Delta.Content
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	assert.Equal(t, "Hi", text)
	assert.Equal(t, "stop", finish)
	assert.Equal(t, 14, usage.PromptTokens, "input folds the cache reads: 10 + 4")
	assert.Equal(t, 1, usage.CompletionTokens)
	require.NotEmpty(t, chunks)
	assert.True(t, chunks[len(chunks)-1].Done)
}
