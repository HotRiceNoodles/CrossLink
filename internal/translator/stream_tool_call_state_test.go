package translator

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tool calls on a stream that does not follow the OpenAI shape to the letter:
// one index reused for several calls, a name that arrives after the id, text
// between the two. Each call must still come out as its own tool_use block,
// with its own name and its whole arguments, and the event stream must stay
// parseable: one Anthropic content block open at a time.

type toolUseBlock struct{ id, name, args string }

// toolUseBlocksAssembled walks the events and assembles every tool_use block:
// id and name off its content_block_start, arguments off the input_json_delta
// events of the same index.
func toolUseBlocksAssembled(t *testing.T, events []domain.SSEEvent) []toolUseBlock {
	t.Helper()
	var out []toolUseBlock
	at := map[int]int{} // block index → position in out
	for _, e := range events {
		switch e.Event {
		case "content_block_start":
			var evt struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
			}
			require.NoError(t, json.Unmarshal(e.Data, &evt))
			if evt.ContentBlock.Type != "tool_use" {
				continue
			}
			out = append(out, toolUseBlock{id: evt.ContentBlock.ID, name: evt.ContentBlock.Name})
			at[evt.Index] = len(out) - 1
		case "content_block_delta":
			var evt struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			require.NoError(t, json.Unmarshal(e.Data, &evt))
			if evt.Delta.Type != "input_json_delta" {
				continue
			}
			pos, ok := at[evt.Index]
			require.True(t, ok, "argument delta for a tool_use block that never started")
			out[pos].args += evt.Delta.PartialJSON
		}
	}
	return out
}

// assertBlocksNeverOverlap checks what Anthropic clients parse by: every
// content_block_start follows the previous block's content_block_stop, and
// every stop closes the open block.
func assertBlocksNeverOverlap(t *testing.T, events []domain.SSEEvent) {
	t.Helper()
	open := -1
	for _, e := range events {
		if e.Event != "content_block_start" && e.Event != "content_block_stop" {
			continue
		}
		var evt struct {
			Index int `json:"index"`
		}
		require.NoError(t, json.Unmarshal(e.Data, &evt))
		if e.Event == "content_block_start" {
			require.Equal(t, -1, open, "block %d opened while block %d was still open", evt.Index, open)
			open = evt.Index
		} else {
			require.Equal(t, open, evt.Index, "stop for block %d while the open block is %d", evt.Index, open)
			open = -1
		}
	}
	require.Equal(t, -1, open, "a content block was left open")
}

// toolCallStream feeds the tool_calls deltas, then finish_reason and [DONE],
// and returns every event.
func toolCallStream(t *testing.T, deltas ...string) []domain.SSEEvent {
	t.Helper()
	st := NewStreamTranslator("msg_tc", "m", 0)
	var events []domain.SSEEvent
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))...)
	for _, d := range deltas {
		events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[`+d+`]},"finish_reason":null}]}`))...)
	}
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`))...)
	events = append(events, st.TranslateChunk(doneChunk())...)
	assertBlocksNeverOverlap(t, events)
	return events
}

func TestStreamTranslator_OneIndexReusedBySeveralCalls(t *testing.T) {
	t.Parallel()

	// Both calls arrive under index 0, one after the other, each with its own id.
	events := toolCallStream(t,
		`{"index":0,"id":"call_a","type":"function","function":{"name":"Read","arguments":"{\"file_path\":\"a.txt\"}"}}`,
		`{"index":0,"id":"call_b","type":"function","function":{"name":"Grep","arguments":"{\"pattern\":\"alpha\"}"}}`)

	assert.Equal(t, []toolUseBlock{
		{id: "call_a", name: "Read", args: `{"file_path":"a.txt"}`},
		{id: "call_b", name: "Grep", args: `{"pattern":"alpha"}`},
	}, toolUseBlocksAssembled(t, events), "a new id on an index is a new call, not a replacement of the last one")
}

func TestStreamTranslator_NameArrivesAfterTheID(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_tc", "m", 0)
	var events []domain.SSEEvent
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))...)

	// The header carries the id and even the first fragment, but no name yet:
	// the block cannot start, and nothing is emitted.
	header := st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"arguments":"{\"file"}}]},"finish_reason":null}]}`))
	assert.Empty(t, eventTypes(header), "content_block_start carries the name: it waits")
	events = append(events, header...)

	// The name arrives on a later delta, with the rest of the arguments.
	named := st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"_path\":\"a.txt\"}"}}]},"finish_reason":null}]}`))
	events = append(events, named...)
	assert.Equal(t, []string{"content_block_start", "content_block_delta", "content_block_delta"}, eventTypes(named),
		"the buffered fragment, then the one that came with the name")

	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`))...)
	events = append(events, st.TranslateChunk(doneChunk())...)
	assertBlocksNeverOverlap(t, events)
	assert.Equal(t, []toolUseBlock{{id: "call_1", name: "Read", args: `{"file_path":"a.txt"}`}}, toolUseBlocksAssembled(t, events))
}

func TestStreamTranslator_TextBetweenTheHeaderAndTheName(t *testing.T) {
	t.Parallel()

	st := NewStreamTranslator("msg_tc", "m", 0)
	var events []domain.SSEEvent
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`))...)
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":""}}]},"finish_reason":null}]}`))...)
	// Text after a header that is still waiting for its name streams normally.
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"content":"reading"},"finish_reason":null}]}`))...)
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{}"}}]},"finish_reason":null}]}`))...)
	events = append(events, st.TranslateChunk(chunk(`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`))...)
	events = append(events, st.TranslateChunk(doneChunk())...)

	// message_start, [start, delta] of the text block, then the text block's
	// stop ahead of the tool block's start.
	assert.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "content_block_start", "content_block_delta"}, eventTypes(events[:6]))
	assertBlocksNeverOverlap(t, events)
	assert.Equal(t, []toolUseBlock{{id: "call_1", name: "Read", args: `{}`}}, toolUseBlocksAssembled(t, events))
}

func TestStreamTranslator_ToolThatNeverGetsANameStillClosesItsBlock(t *testing.T) {
	t.Parallel()

	// Nothing better can be sent for a call whose name never arrives: the
	// block is still opened and closed, so the stream stays parseable.
	events := toolCallStream(t, `{"index":0,"id":"call_1","type":"function","function":{"arguments":"{}"}}`)
	blocks := toolUseBlocksAssembled(t, events)
	require.Len(t, blocks, 1)
	assert.Equal(t, "call_1", blocks[0].id)
	assert.Empty(t, blocks[0].name)
	assert.Equal(t, `{}`, blocks[0].args)
}
