package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/require"
)

// A Messages upstream may frame its stream with data: lines alone: every
// event's name is in its payload. Read as no event at all, such a stream went
// by unread to its end, and the client got an empty answer.
func TestAnthropicProvider_StreamChat_DataOnlyLinesAreRead(t *testing.T) {
	dataOnly := `data: {"type":"message_start","message":{"id":"msg_1","model":"claude","usage":{"input_tokens":3}}}` + "\n\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" there"}}` + "\n\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	server := anthropicSSEUpstream(t, dataOnly)
	p, err := NewAnthropicProvider("anthropic", server.URL, "k", nil, 10*time.Second)
	require.NoError(t, err)
	req := &domain.OpenAIRequest{MaxTokens: intPtr(100), Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}
	ch, err := p.StreamChat(context.Background(), req, "k")
	require.NoError(t, err)

	done, text := 0, ""
	for chunk := range ch {
		if chunk.Done {
			done++
		}
		if chunk.Chunk != nil && len(chunk.Chunk.Choices) > 0 {
			text += chunk.Chunk.Choices[0].Delta.Content
		}
	}
	require.Equal(t, "hi there", text, "the reply arrives")
	require.Equal(t, 1, done, "and the stream closes as a complete one")

	// An error frame has its name in its payload the same way: read, it fails
	// the stream instead of ending it as a complete and empty answer.
	t.Run("an error frame", func(t *testing.T) {
		server := anthropicSSEUpstream(t, `data: {"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`+"\n\n")
		p, err := NewAnthropicProvider("anthropic", server.URL, "k", nil, 10*time.Second)
		require.NoError(t, err)
		ch, err := p.StreamChat(context.Background(), req, "k")
		require.NoError(t, err)
		done, failed := 0, false
		for chunk := range ch {
			if chunk.Done {
				done++
			}
			if chunk.Err != nil {
				failed = true
			}
		}
		require.True(t, failed, "the stream's failure is handed on as its first frame")
		require.Equal(t, 0, done)
	})

	// An event: line still names the event; a payload without a type is no
	// event of its own.
	t.Run("a named event keeps its name", func(t *testing.T) {
		named := "event: content_block_delta\n" + `data: {"delta":{"type":"text_delta","text":"hi"}}` + "\n\n"
		server := anthropicSSEUpstream(t, named)
		p, err := NewAnthropicProvider("anthropic", server.URL, "k", nil, 10*time.Second)
		require.NoError(t, err)
		ch, err := p.StreamChat(context.Background(), req, "k")
		require.NoError(t, err)
		text := ""
		for chunk := range ch {
			if chunk.Chunk != nil && len(chunk.Chunk.Choices) > 0 {
				text += chunk.Chunk.Choices[0].Delta.Content
			}
		}
		require.True(t, strings.Contains(text, "hi"), "text = %q", text)
	})
}
