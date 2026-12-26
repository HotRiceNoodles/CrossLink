package translator

import (
	"sort"
	"strings"

	"github.com/crosslink/internal/domain"
)

// ResponsesStreamBuilder converts OpenAI streaming chunks (SSEChunk) into the
// Responses API streaming event sequence (3B path). It is stateful: it emits
// the lifecycle events (created / output_item.added / content_part.added) once,
// then deltas, then done/completed on Finish.
//
// This is a functional subset of the Responses streaming protocol sufficient
// for text, refusal, reasoning and function_call outputs. Clients requiring the
// full event surface should use a 3A (native) provider.
type ResponsesStreamBuilder struct {
	respID  string
	model   string
	started bool
	itemID  string // message item id
	// The message item's parts. The chat wire streams a refusal as a field of
	// its own beside a null content: on this wire it is a refusal part, with
	// its own content index, lifecycle events and field.
	textAdded  bool
	textIndex  int
	textBuf    strings.Builder // U-21: O(n) text accumulation
	refusal    bool
	refusalIdx int
	refusalBuf strings.Builder
	// nextPart is the content index the next part of the message item takes.
	nextPart  int
	toolItems map[int]*toolItem // by chunk tool_calls index
	// output_index assignment: every item takes the next free one as the model
	// produces it, the message item included. The message used to be forced
	// into index 0 whenever it opened: with a tool call ahead of the first
	// text, two items carried index 0 and the ones after it collided too.
	messageEmitted  bool
	messageOutIndex int
	nextOutIndex    int
	// reasoning is the reasoning item, opened by the model's first reasoning
	// delta: a chat upstream's reasoning is carried as its summary.
	reasoning *reasoningItem
}

type toolItem struct {
	id       string
	outIndex int
	argsBuf  strings.Builder // U-21: O(n) argument accumulation
	added    bool
	name     string
	callID   string
}

// reasoningItem is the item that carries a chat upstream's reasoning: one
// summary part, its text appended delta by delta.
type reasoningItem struct {
	id       string
	outIndex int
	text     strings.Builder
}

// messagePart is one content part of the message item as it goes on the wire.
type messagePart struct {
	kind  string // output_text | refusal — the part type and the event name
	field string // text | refusal — the field that carries it
	index int    // content index
	text  string
}

func NewResponsesStreamBuilder(respID, model string) *ResponsesStreamBuilder {
	if respID == "" {
		respID = generateResponseID()
	}
	return &ResponsesStreamBuilder{
		respID:    respID,
		model:     model,
		toolItems: map[int]*toolItem{},
	}
}

// Start emits the response.created event.
func (b *ResponsesStreamBuilder) Start() []domain.ResponsesEvent {
	if b.started {
		return nil
	}
	b.started = true
	return []domain.ResponsesEvent{{
		Type: "response.created",
		Payload: map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id": b.respID, "object": "response", "status": "in_progress",
				"model": b.model, "output": []any{},
			},
		},
	}}
}

// Next translates an OpenAI chunk into Responses events (reasoning, text,
// refusal and tool deltas).
func (b *ResponsesStreamBuilder) Next(chunk *domain.OpenAIChunk) []domain.ResponsesEvent {
	if chunk == nil || len(chunk.Choices) == 0 {
		return nil
	}
	var events []domain.ResponsesEvent
	delta := chunk.Choices[0].Delta

	// The reasoning comes first: it is what the model wrote before its reply,
	// and the item's output index should say so.
	if r := reasoningText(delta.ReasoningContent, delta.Reasoning); r != "" {
		events = append(events, b.reasoningDelta(r)...)
	}

	if delta.Content != "" {
		b.ensureMessage(&events)
		if !b.textAdded {
			b.textAdded = true
			b.textIndex = b.nextPart
			b.nextPart++
			events = append(events, b.contentPartAdded(b.textIndex, "output_text"))
		}
		b.textBuf.WriteString(delta.Content)
		events = append(events, b.textDelta("output_text", b.textIndex, delta.Content))
	}

	if delta.Refusal != "" {
		// The model's refusal, streamed as a field of its own. It was not read
		// at all: the stream showed no message item and the refusal was gone.
		b.ensureMessage(&events)
		if !b.refusal {
			b.refusal = true
			b.refusalIdx = b.nextPart
			b.nextPart++
			events = append(events, b.contentPartAdded(b.refusalIdx, "refusal"))
		}
		b.refusalBuf.WriteString(delta.Refusal)
		events = append(events, b.textDelta("refusal", b.refusalIdx, delta.Refusal))
	}

	for _, tc := range delta.ToolCalls {
		ti := b.toolItems[tc.Index]
		if ti == nil {
			ti = &toolItem{
				id:       generateMessageID(),
				outIndex: b.nextOutIndex,
				name:     tc.Function.Name,
				callID:   tc.ID,
			}
			b.nextOutIndex++
			b.toolItems[tc.Index] = ti
		}
		if tc.Function.Name != "" {
			ti.name = tc.Function.Name
		}
		if tc.ID != "" {
			ti.callID = tc.ID
		}
		if !ti.added {
			ti.added = true
			events = append(events, b.functionCallItemAdded(ti))
		}
		if tc.Function.Arguments != "" {
			ti.argsBuf.WriteString(tc.Function.Arguments)
			events = append(events, domain.ResponsesEvent{
				Type: "response.function_call_arguments.delta",
				Payload: map[string]any{
					"type":    "response.function_call_arguments.delta",
					"item_id": ti.id, "output_index": ti.outIndex,
					"delta": tc.Function.Arguments,
				},
			})
		}
	}
	return events
}

// Finish emits the done events of every item and the terminal one, using the
// final usage and finish reason. The terminal event is response.completed, or
// response.incomplete when the answer was cut (max_output_tokens, content
// filter): its response object then says why, on incomplete_details.
func (b *ResponsesStreamBuilder) Finish(usage domain.OpenAIUsage, finishReason, model string) []domain.ResponsesEvent {
	var events []domain.ResponsesEvent
	if model == "" {
		model = b.model
	}

	// Each item closes with its own done events, in the order the items opened.
	if b.reasoning != nil {
		events = append(events, b.reasoningDone()...)
	}
	// Each part closes with its own done event and the part's done event.
	for _, p := range b.messageParts() {
		done := "response." + p.kind + ".done"
		events = append(events,
			domain.ResponsesEvent{Type: done, Payload: map[string]any{
				"type": done, "item_id": b.itemID,
				"output_index": b.messageOutIndex, "content_index": p.index, p.field: p.text,
			}},
			domain.ResponsesEvent{Type: "response.content_part.done", Payload: map[string]any{
				"type": "response.content_part.done", "item_id": b.itemID,
				"output_index": b.messageOutIndex, "content_index": p.index,
				"part": p.wire(),
			}},
		)
	}
	if b.messageEmitted {
		events = append(events, b.messageItemDone())
	}

	// function_call done events in output_index order
	ordered := b.orderedToolItems()
	for _, ti := range ordered {
		events = append(events,
			domain.ResponsesEvent{Type: "response.function_call_arguments.done", Payload: map[string]any{
				"type": "response.function_call_arguments.done", "item_id": ti.id,
				"output_index": ti.outIndex, "arguments": ti.argsBuf.String(),
			}},
			domain.ResponsesEvent{Type: "response.output_item.done", Payload: map[string]any{
				"type": "response.output_item.done", "output_index": ti.outIndex,
				"item": map[string]any{
					"type": "function_call", "id": ti.id, "status": "completed",
					"call_id": ti.callID, "name": ti.name, "arguments": ti.argsBuf.String(),
				},
			}},
		)
	}

	status, terminal := "completed", "response.completed"
	response := map[string]any{
		"id": b.respID, "object": "response", "status": status, "model": model,
		"output": b.finalOutput(), "usage": ResponsesUsageFromOpenAI(usage),
	}
	if reason, ok := incompleteReasons[finishReason]; ok {
		status, terminal = "incomplete", "response.incomplete"
		response["status"] = status
		response["incomplete_details"] = map[string]any{"reason": reason}
	}
	events = append(events, domain.ResponsesEvent{Type: terminal, Payload: map[string]any{
		"type": terminal, "response": response,
	}})
	return events
}

// reasoningDelta appends one piece of the model's reasoning. The reasoning item
// and its summary part open with the first; every piece is a
// response.reasoning_summary_text.delta.
func (b *ResponsesStreamBuilder) reasoningDelta(text string) []domain.ResponsesEvent {
	var events []domain.ResponsesEvent
	if b.reasoning == nil {
		b.reasoning = &reasoningItem{id: generateReasoningID(), outIndex: b.nextOutIndex}
		b.nextOutIndex++
		events = append(events,
			domain.ResponsesEvent{Type: "response.output_item.added", Payload: map[string]any{
				"type": "response.output_item.added", "output_index": b.reasoning.outIndex,
				"item": map[string]any{"type": "reasoning", "id": b.reasoning.id, "summary": []any{}},
			}},
			domain.ResponsesEvent{Type: "response.reasoning_summary_part.added", Payload: map[string]any{
				"type": "response.reasoning_summary_part.added", "item_id": b.reasoning.id,
				"output_index": b.reasoning.outIndex, "summary_index": 0,
				"part": map[string]any{"type": "summary_text", "text": ""},
			}},
		)
	}
	b.reasoning.text.WriteString(text)
	events = append(events, domain.ResponsesEvent{
		Type: "response.reasoning_summary_text.delta",
		Payload: map[string]any{
			"type": "response.reasoning_summary_text.delta", "item_id": b.reasoning.id,
			"output_index": b.reasoning.outIndex, "summary_index": 0, "delta": text,
		},
	})
	return events
}

// reasoningDone closes the reasoning item: the summary's text, its part, the item.
func (b *ResponsesStreamBuilder) reasoningDone() []domain.ResponsesEvent {
	r := b.reasoning
	text := r.text.String()
	return []domain.ResponsesEvent{
		{Type: "response.reasoning_summary_text.done", Payload: map[string]any{
			"type": "response.reasoning_summary_text.done", "item_id": r.id,
			"output_index": r.outIndex, "summary_index": 0, "text": text,
		}},
		{Type: "response.reasoning_summary_part.done", Payload: map[string]any{
			"type": "response.reasoning_summary_part.done", "item_id": r.id,
			"output_index": r.outIndex, "summary_index": 0,
			"part": map[string]any{"type": "summary_text", "text": text},
		}},
		{Type: "response.output_item.done", Payload: map[string]any{
			"type": "response.output_item.done", "output_index": r.outIndex,
			"item": b.reasoningWire(),
		}},
	}
}

func (b *ResponsesStreamBuilder) reasoningWire() map[string]any {
	return map[string]any{
		"type": "reasoning", "id": b.reasoning.id,
		"summary": []map[string]any{{"type": "summary_text", "text": b.reasoning.text.String()}},
	}
}

// ensureMessage emits the message item when the model's first text of the
// stream arrives — reply or refusal — and the item does not exist yet.
func (b *ResponsesStreamBuilder) ensureMessage(events *[]domain.ResponsesEvent) {
	if b.messageEmitted {
		return
	}
	b.itemID = generateMessageID()
	b.messageEmitted = true
	b.messageOutIndex = b.nextOutIndex
	b.nextOutIndex++
	*events = append(*events, b.outputItemAdded(b.itemID, b.messageOutIndex, "message"))
}

// messageParts are the message item's parts in content-index order.
func (b *ResponsesStreamBuilder) messageParts() []messagePart {
	var parts []messagePart
	if b.textAdded {
		parts = append(parts, messagePart{kind: "output_text", field: "text", index: b.textIndex, text: b.textBuf.String()})
	}
	if b.refusal {
		parts = append(parts, messagePart{kind: "refusal", field: "refusal", index: b.refusalIdx, text: b.refusalBuf.String()})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].index < parts[j].index })
	return parts
}

func (p messagePart) wire() map[string]any {
	return map[string]any{"type": p.kind, p.field: p.text}
}

func (b *ResponsesStreamBuilder) orderedToolItems() []*toolItem {
	out := make([]*toolItem, 0, len(b.toolItems))
	seen := map[int]bool{}
	// stable by outIndex
	maxIdx := b.nextOutIndex
	for oi := 0; oi < maxIdx; oi++ {
		for idx, ti := range b.toolItems {
			if ti.outIndex == oi && !seen[idx] {
				out = append(out, ti)
				seen[idx] = true
			}
		}
	}
	return out
}

// finalOutput is the response's output array: every item the model produced,
// in output-index order — a list, empty or not, never null.
func (b *ResponsesStreamBuilder) finalOutput() []map[string]any {
	type indexed struct {
		index int
		item  map[string]any
	}
	var items []indexed
	if b.reasoning != nil {
		items = append(items, indexed{b.reasoning.outIndex, b.reasoningWire()})
	}
	if b.messageEmitted {
		parts := make([]map[string]any, 0, 2)
		for _, p := range b.messageParts() {
			parts = append(parts, p.wire())
		}
		items = append(items, indexed{b.messageOutIndex, map[string]any{
			"type": "message", "id": b.itemID, "role": "assistant", "status": "completed",
			"content": parts,
		}})
	}
	for _, ti := range b.toolItems {
		items = append(items, indexed{ti.outIndex, map[string]any{
			"type": "function_call", "id": ti.id, "status": "completed",
			"call_id": ti.callID, "name": ti.name, "arguments": ti.argsBuf.String(),
		}})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].index < items[j].index })
	out := make([]map[string]any, len(items))
	for i, it := range items {
		out[i] = it.item
	}
	return out
}

func (b *ResponsesStreamBuilder) outputItemAdded(itemID string, outIndex int, itemType string) domain.ResponsesEvent {
	return domain.ResponsesEvent{Type: "response.output_item.added", Payload: map[string]any{
		"type": "response.output_item.added", "output_index": outIndex,
		"item": map[string]any{
			"type": itemType, "id": itemID, "role": "assistant",
			"status": "in_progress", "content": []any{},
		},
	}}
}

// contentPartAdded opens one part of the message item: an output_text part
// reads its text from "text", a refusal part from "refusal".
func (b *ResponsesStreamBuilder) contentPartAdded(contentIndex int, kind string) domain.ResponsesEvent {
	field := "text"
	if kind == "refusal" {
		field = "refusal"
	}
	return domain.ResponsesEvent{Type: "response.content_part.added", Payload: map[string]any{
		"type": "response.content_part.added", "item_id": b.itemID,
		"output_index": b.messageOutIndex, "content_index": contentIndex,
		"part": map[string]any{"type": kind, field: ""},
	}}
}

// textDelta is one delta of a part's text: response.output_text.delta for the
// reply, response.refusal.delta for a refusal.
func (b *ResponsesStreamBuilder) textDelta(kind string, contentIndex int, text string) domain.ResponsesEvent {
	typ := "response." + kind + ".delta"
	return domain.ResponsesEvent{
		Type: typ,
		Payload: map[string]any{
			"type": typ, "item_id": b.itemID,
			"output_index": b.messageOutIndex, "content_index": contentIndex, "delta": text,
		},
	}
}

func (b *ResponsesStreamBuilder) functionCallItemAdded(ti *toolItem) domain.ResponsesEvent {
	return domain.ResponsesEvent{Type: "response.output_item.added", Payload: map[string]any{
		"type": "response.output_item.added", "output_index": ti.outIndex,
		"item": map[string]any{
			"type": "function_call", "id": ti.id, "status": "in_progress",
			"call_id": ti.callID, "name": ti.name, "arguments": "",
		},
	}}
}

func (b *ResponsesStreamBuilder) messageItemDone() domain.ResponsesEvent {
	parts := make([]map[string]any, 0, 2)
	for _, p := range b.messageParts() {
		parts = append(parts, p.wire())
	}
	return domain.ResponsesEvent{Type: "response.output_item.done", Payload: map[string]any{
		"type": "response.output_item.done", "output_index": b.messageOutIndex,
		"item": map[string]any{
			"type": "message", "id": b.itemID, "role": "assistant", "status": "completed",
			"content": parts,
		},
	}}
}
