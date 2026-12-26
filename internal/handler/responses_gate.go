package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
)

// responsesStreamGate adds response-direction content checks to the Responses
// SSE paths (3A raw passthrough and 3B translated). It mirrors the community
// stream semantics:
//
//   - window mode (default): deltas are checked in a sliding window; up to one
//     window of violating content may already have been emitted when a check
//     blocks (documented compatibility trade-off);
//   - strict mode: nothing is emitted before the final check; buffered events
//     are released — MASKED IN PLACE via per-leaf JSON paths when the action
//     is mask — or replaced by a guardrail error event.
//
// ALL content-bearing events are covered — every *.delta, the done family
// (response.output_text.done, response.content_part.done,
// response.output_item.done, response.function_call_arguments.done, …), and
// the terminal events (response.completed, response.incomplete,
// response.failed), whose payloads carry the complete output again. Those
// duplicate texts are recorded as their own groups so content that only
// appears in a done or terminal event is still detected, and duplicates are
// masked in both places. What counts as content is what the model wrote
// (responsesItemLeaves): output text and refusals, reasoning summaries and
// reasoning text, what it sent into a tool call. Buffering is bounded by
// rune/byte/event caps (every buffered line, including comments and blanks,
// counts toward the byte cap); overflow fails closed.

type responsesStreamGate struct {
	svc    *guardrail.GuardrailService
	model  string
	orgID  int64
	keyID  int64
	teamID int64

	strict      bool
	incremental bool
	maxRunes    int
	maxBytes    int
	maxEvents   int
	windowSize  int
	windowBuf   strings.Builder
	runes       int
	bytes       int
	events      []gateEvent
	groups      map[string]*gateGroup
	groupOrder  []string
	failOpen    bool
	overflown   bool
}

type gateEvent struct {
	typ     string
	payload json.RawMessage
}

type gateGroup struct {
	text       strings.Builder
	frags      []gateFrag
	isToolArgs bool
}

// gateFrag locates one text leaf inside its group plus the JSON path used to
// patch the leaf back into the buffered event payload.
type gateFrag struct {
	eventIdx int
	start    int
	end      int
	path     []any // string map keys / int array indexes from the payload root
	field    string
	object   bool // the field holds a JSON object: written back as one
}

func newResponsesStreamGate(svc *guardrail.GuardrailService, model string, apiKeyID, teamID, orgID int64, contexts ...context.Context) *responsesStreamGate {
	g := &responsesStreamGate{
		svc:    svc,
		model:  model,
		orgID:  orgID,
		keyID:  apiKeyID,
		teamID: teamID,
	}
	if svc != nil {
		g.failOpen = svc.IsFailOpen()
		var ctx context.Context
		if len(contexts) > 0 {
			ctx = contexts[0]
		}
		g.incremental = svc.StreamModeFor(ctx) == "incremental"
		if svc.StreamModeFor(ctx) == "strict" {
			g.strict = true
			g.maxRunes = svc.StrictMaxRunes()
			g.maxBytes = svc.StrictMaxBytes()
			g.maxEvents = svc.StrictMaxEvents()
		}
	}
	g.windowSize = 2048
	if g.strict {
		g.groups = make(map[string]*gateGroup)
	}
	return g
}

func (g *responsesStreamGate) enabled() bool {
	return g.svc != nil && g.svc.IsEnabled() && !g.incremental
}

// Add records one SSE data event (strict mode). MUST be called before
// RecordLeaves so leaf fragments reference a valid event index. Returns false
// when a cap is exceeded (caller must fail closed via Finish).
func (g *responsesStreamGate) Add(typ string, payload json.RawMessage) bool {
	if !g.enabled() || !g.strict {
		return true
	}
	g.events = append(g.events, gateEvent{typ: typ, payload: payload})
	g.bytes += len(payload) + 48
	if g.bytes > g.maxBytes || len(g.events) > g.maxEvents {
		g.overflown = true
		return false
	}
	return true
}

// AddLineBytes accounts a non-data buffered line (comments, blank lines)
// toward the byte cap. Returns false when exceeded.
func (g *responsesStreamGate) AddLineBytes(n int) bool {
	if !g.enabled() || !g.strict {
		return true
	}
	g.bytes += n
	if g.bytes > g.maxBytes {
		g.overflown = true
		return false
	}
	return true
}

// gateLeaf is one checkable text fragment extracted from an event payload.
// object says the field holds a JSON object, checked (and masked) as its
// canonical text; such a leaf is always a tool-argument leaf. dup says the
// text repeats what the deltas of the same item already streamed (a done or
// terminal event): it is checked and masked, but not counted twice.
type gateLeaf struct {
	itemKey string
	path    []any
	field   string
	text    string
	isArgs  bool
	object  bool
	dup     bool
}

// RecordLeaves accumulates the extracted leaves of one already-Added event.
// Returns false when a cap is exceeded (caller must fail closed).
func (g *responsesStreamGate) RecordLeaves(leaves []gateLeaf) bool {
	if !g.enabled() {
		return true
	}
	eventIdx := len(g.events) - 1
	for _, leaf := range leaves {
		if leaf.text == "" {
			continue
		}
		if !g.strict {
			// Window mode: single arrival-order buffer.
			g.windowBuf.WriteString(leaf.text)
			continue
		}
		key := leaf.itemKey
		if key == "" {
			key = fmt.Sprintf("ev%d", eventIdx)
		}
		if leaf.isArgs {
			mk := key + ":args"
			if g.groups[mk] == nil {
				g.groups[mk] = &gateGroup{isToolArgs: true}
				g.groupOrder = append(g.groupOrder, mk)
			}
			key = mk
		}
		gr := g.groups[key]
		if gr == nil {
			gr = &gateGroup{}
			g.groups[key] = gr
			g.groupOrder = append(g.groupOrder, key)
		}
		start := gr.text.Len()
		gr.text.WriteString(leaf.text)
		gr.frags = append(gr.frags, gateFrag{eventIdx: eventIdx, start: start, end: start + len(leaf.text), path: leaf.path, field: leaf.field, object: leaf.object})
		if !leaf.dup {
			// The cap is on what was written, not on how many times the
			// upstream repeats it: counting the done and terminal copies too
			// made a fifth of the cap the real limit.
			g.runes += utf8.RuneCountInString(leaf.text)
		}
		if g.runes > g.maxRunes || g.bytes > g.maxBytes || len(g.events) > g.maxEvents {
			g.overflown = true
			return false
		}
	}
	return !g.overflown
}

// WindowCheck runs the sliding-window check (window mode only). It returns a
// blocking result when content must be cut off.
func (g *responsesStreamGate) WindowCheck(ctx context.Context) *guardrail.CheckResponse {
	if !g.enabled() || g.strict {
		return nil
	}
	if utf8.RuneCountInString(g.windowBuf.String()) < g.windowSize {
		return nil
	}
	return g.check(ctx, g.windowBuf.String())
}

// WindowSlide drops the oldest half of the window buffer.
func (g *responsesStreamGate) WindowSlide() {
	runes := []rune(g.windowBuf.String())
	if len(runes) > g.windowSize/2 {
		g.windowBuf.Reset()
		g.windowBuf.WriteString(string(runes[len(runes)-g.windowSize/2:]))
	}
}

// WindowFinal runs the trailing check for window mode.
func (g *responsesStreamGate) WindowFinal(ctx context.Context) *guardrail.CheckResponse {
	if !g.enabled() || g.strict || g.windowBuf.Len() == 0 {
		return nil
	}
	return g.check(ctx, g.windowBuf.String())
}

// finishGate is the decision emitted at stream end.
type finishGate struct {
	decision guardrail.StrictDecision
	events   []gateEvent
	result   *guardrail.CheckResponse
}

// Finish runs the strict final check and returns the release decision plus
// (possibly masked) events. Callers must have emitted nothing in strict mode;
// on release the REWRITTEN events (not any original buffered bytes) are what
// must be written to the client.
func (g *responsesStreamGate) Finish(ctx context.Context) finishGate {
	if !g.enabled() || !g.strict {
		return finishGate{decision: guardrail.StrictRelease, events: nil}
	}
	if g.overflown {
		return finishGate{decision: guardrail.StrictBlock, result: &guardrail.CheckResponse{
			Blocked: true, Action: "block", RuleName: "guardrail_stream_cap",
			Reason: "streamed response exceeds strict-mode guardrail buffer limit",
		}}
	}
	joined, bases := g.joined()
	if joined == "" {
		return finishGate{decision: guardrail.StrictRelease, events: g.events}
	}
	result, err := g.checkFull(ctx, joined)
	if err != nil {
		if !g.failOpen {
			return finishGate{decision: guardrail.StrictBlock, result: &guardrail.CheckResponse{
				Blocked: true, RuleName: "guardrail_unavailable", Reason: "guardrail service unavailable",
			}}
		}
		return finishGate{decision: guardrail.StrictFailOpen, events: g.events}
	}
	if result == nil {
		return finishGate{decision: guardrail.StrictRelease, events: g.events}
	}
	if result.Action == "mask" {
		if len(result.MaskedSpans) == 0 {
			return finishGate{decision: guardrail.StrictBlock, result: &guardrail.CheckResponse{
				Blocked: true, RuleName: result.RuleName, Reason: result.Reason,
			}}
		}
		if controlled := g.applyMask(joined, bases, result.MaskedSpans); controlled != nil {
			return finishGate{decision: guardrail.StrictBlock, result: controlled}
		}
		return finishGate{decision: guardrail.StrictMasked, events: g.events, result: result}
	}
	if result.Blocked {
		return finishGate{decision: guardrail.StrictBlock, result: result}
	}
	return finishGate{decision: guardrail.StrictRelease, events: g.events}
}

func (g *responsesStreamGate) check(ctx context.Context, text string) *guardrail.CheckResponse {
	result, err := g.checkFull(ctx, text)
	if err != nil {
		if !g.failOpen {
			return &guardrail.CheckResponse{Blocked: true, Reason: "guardrail service unavailable"}
		}
		return nil
	}
	if result != nil && result.Blocked {
		return result
	}
	return nil
}

func (g *responsesStreamGate) checkFull(ctx context.Context, text string) (*guardrail.CheckResponse, error) {
	checkCtx := ctx
	if budget := g.svc.ResponseBudgetMs(); budget > 0 {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithTimeout(ctx, time.Duration(budget)*time.Millisecond)
		defer cancel()
	}
	return g.svc.Check(checkCtx, &guardrail.CheckRequest{
		Content:   text,
		Direction: guardrail.DirectionResponse,
		Model:     g.model,
		APIKeyID:  g.keyID,
		TeamID:    g.teamID,
		OrgID:     g.orgID,
	})
}

func (g *responsesStreamGate) joined() (string, map[string]int) {
	texts := make([]string, 0, len(g.groupOrder))
	bases := make(map[string]int, len(g.groupOrder))
	total := 0
	for _, k := range g.groupOrder {
		t := g.groups[k].text.String()
		bases[k] = total
		texts = append(texts, t)
		total += len(t) + 1
	}
	return strings.Join(texts, "\n"), bases
}

// applyMask patches buffered event payloads for every group fragment
// intersecting a span. Tool-argument groups are masked as the complete
// reassembled string (first fragment carries it, the rest are emptied) and
// must remain valid JSON, else a controlled block is returned.
func (g *responsesStreamGate) applyMask(joined string, bases map[string]int, spans []guardrail.Span) *guardrail.CheckResponse {
	for key, gr := range g.groups {
		base := bases[key]
		if !gr.isToolArgs {
			for _, frag := range gr.frags {
				masked := maskGateRange(joined, spans, base+frag.start, base+frag.end)
				if masked == nil {
					continue
				}
				if !g.patchLeaf(frag, *masked, false) {
					return &guardrail.CheckResponse{
						Blocked: true, Action: "block", RuleName: "guardrail_mask_invalid",
						Reason: "masked content could not be written back to the event payload",
					}
				}
			}
			continue
		}
		complete := maskGateRange(joined, spans, base, base+gr.text.Len())
		if complete == nil {
			continue
		}
		if !json.Valid([]byte(*complete)) {
			return &guardrail.CheckResponse{
				Blocked: true, Action: "block", RuleName: "guardrail_mask_invalid",
				Reason: "masked function-call arguments would no longer be valid JSON; refusing to emit unmasked arguments",
			}
		}
		for i, frag := range gr.frags {
			text := ""
			if i == 0 {
				text = *complete
			}
			if !g.patchLeaf(frag, text, i != 0) {
				return &guardrail.CheckResponse{
					Blocked: true, Action: "block", RuleName: "guardrail_mask_invalid",
					Reason: "masked arguments could not be written back to the event payload",
				}
			}
		}
	}
	return nil
}

// patchLeaf rewrites one text leaf inside its buffered event payload by
// walking the recorded JSON path. Returns false when the path cannot be
// resolved (payload shape changed) — callers treat that as controlled block.
func (g *responsesStreamGate) patchLeaf(frag gateFrag, text string, clear bool) bool {
	if frag.eventIdx < 0 || frag.eventIdx >= len(g.events) {
		return false
	}
	ev := &g.events[frag.eventIdx]
	var root any
	if json.Unmarshal(ev.payload, &root) != nil {
		return false
	}
	parent := root
	for _, seg := range frag.path {
		switch s := seg.(type) {
		case string:
			m, ok := parent.(map[string]any)
			if !ok {
				return false
			}
			v, exists := m[s]
			if !exists {
				if !clear {
					return false
				}
				m[s] = map[string]any{}
				v = m[s]
			}
			parent = v
		case int:
			arr, ok := parent.([]any)
			if !ok || s < 0 || s >= len(arr) {
				return false
			}
			parent = arr[s]
		default:
			return false
		}
	}
	m, ok := parent.(map[string]any)
	if !ok {
		return false
	}
	if _, exists := m[frag.field]; !exists && !clear {
		return false
	}
	switch {
	case frag.object:
		// A hosted tool's action: an object in the payload, masked as its
		// JSON text — written back as an object.
		action := any(map[string]any{})
		if !clear && json.Unmarshal([]byte(text), &action) != nil {
			return false
		}
		m[frag.field] = action
	case frag.field == "arguments":
		if clear {
			m[frag.field] = ""
		} else if json.Valid([]byte(text)) {
			m[frag.field] = text
		} else {
			return false
		}
	default:
		m[frag.field] = text
	}
	b, err := json.Marshal(root)
	if err != nil {
		return false
	}
	ev.payload = b
	return true
}

func maskGateRange(content string, spans []guardrail.Span, start, end int) *string {
	var b strings.Builder
	touched := false
	last := start
	for _, sp := range spans {
		if sp.End <= start || sp.Start >= end {
			continue
		}
		touched = true
		s := sp.Start
		if s < start {
			s = start
		}
		e := sp.End
		if e > end {
			e = end
		}
		if s > last {
			b.WriteString(content[last:s])
		}
		b.WriteString(sp.Replacement)
		last = e
	}
	if !touched {
		return nil
	}
	if last < end {
		b.WriteString(content[last:end])
	}
	out := b.String()
	return &out
}

// --- leaf extraction ---

// What the model wrote is what the response check reads. One list serves the
// stream and the non-stream body, so the two cannot drift apart.

// responsesItemLeaf is one model-authored text of a Responses output item and
// where it sits in the item's JSON.
type responsesItemLeaf struct {
	path   []any // to the object holding the field, inside the item
	field  string
	text   string
	isJSON bool // a JSON text (call arguments, a hosted tool's action): a mask must keep it valid
	object bool // the field is a JSON object, checked and masked as its canonical text
}

// responsesItemLeaves lists what the model wrote into one output item. A
// message contributes its output text and its refusals; a reasoning item its
// summary and its raw text; a tool call what the model sent into it — function
// and MCP arguments, a custom tool's input, the interpreter's code, the action
// of a hosted tool. What a tool answered is not the model's, and is left out.
func responsesItemLeaves(item json.RawMessage) []responsesItemLeaf {
	var v map[string]json.RawMessage
	if json.Unmarshal(item, &v) != nil {
		return nil
	}
	typ, _ := rawJSONString(v["type"])
	var leaves []responsesItemLeaf
	switch typ {
	case "message", "":
		leaves = partLeaves(v, "content", "text", "refusal")
	case "reasoning":
		leaves = append(partLeaves(v, "summary", "text"), partLeaves(v, "content", "text")...)
	default:
		if args, ok := rawJSONString(v["arguments"]); ok && args != "" {
			leaves = append(leaves, responsesItemLeaf{field: "arguments", text: canonicalRespArgsJSON(args), isJSON: true})
		}
		if input, ok := rawJSONString(v["input"]); ok && input != "" {
			leaves = append(leaves, responsesItemLeaf{field: "input", text: input})
		}
		if code, ok := rawJSONString(v["code"]); ok && code != "" {
			leaves = append(leaves, responsesItemLeaf{field: "code", text: code})
		}
		if action := v["action"]; len(action) > 0 && action[0] == '{' {
			leaves = append(leaves, responsesItemLeaf{field: "action", text: canonicalRespArgsJSON(string(action)), isJSON: true, object: true})
		}
		if queries := v["queries"]; len(queries) > 0 && queries[0] == '[' {
			// What a file search was told to look for is the model's writing
			// too, as a web search's query is.
			leaves = append(leaves, responsesItemLeaf{field: "queries", text: canonicalRespArgsJSON(string(queries)), isJSON: true, object: true})
		}
	}
	return leaves
}

// partLeaves lists the string fields of an item's parts — its content or its
// summary — in part order.
func partLeaves(item map[string]json.RawMessage, group string, fields ...string) []responsesItemLeaf {
	var parts []map[string]json.RawMessage
	if json.Unmarshal(item[group], &parts) != nil {
		return nil
	}
	var leaves []responsesItemLeaf
	for i, part := range parts {
		for _, field := range fields {
			if text, ok := rawJSONString(part[field]); ok && text != "" {
				leaves = append(leaves, responsesItemLeaf{path: []any{group, i}, field: field, text: text})
			}
		}
	}
	return leaves
}

// responsesDoneTextField names, for each done event that carries one complete
// text, the field it is in.
var responsesDoneTextField = map[string]string{
	"response.output_text.done":                "text",
	"response.reasoning_text.done":             "text",
	"response.reasoning_summary_text.done":     "text",
	"response.refusal.done":                    "refusal",
	"response.custom_tool_call_input.done":     "input",
	"response.code_interpreter_call_code.done": "code",
}

// responsesArgumentsDelta names the delta events that stream a tool call's
// arguments, a JSON text.
var responsesArgumentsDelta = map[string]bool{
	"response.function_call_arguments.delta": true,
	"response.mcp_call_arguments.delta":      true,
}

// responsesTextDelta names the delta events that stream one item's text.
var responsesTextDelta = map[string]bool{
	"response.output_text.delta":                true,
	"response.reasoning_text.delta":             true,
	"response.reasoning_summary_text.delta":     true,
	"response.refusal.delta":                    true,
	"response.custom_tool_call_input.delta":     true,
	"response.code_interpreter_call_code.delta": true,
}

// responsesCallItems are the output items whose name the model chose: the
// first token of a tool-only stream is the tool's name, as it is for chat.
var responsesCallItems = map[string]bool{
	"function_call":    true,
	"custom_tool_call": true,
	"mcp_call":         true,
}

// responsesFirstTokenEvent reports whether one passthrough-stream event
// carries the first thing the model wrote: what the gate reads as the model's
// text — reply, reasoning, a refusal, what went into a tool call — or, for a
// call item being added, the name the model gave it. The bookkeeping events
// before it (created, in_progress, empty parts) carry nothing.
func responsesFirstTokenEvent(typ string, payload []byte) bool {
	for _, leaf := range extractGateLeaves(typ, payload) {
		if leaf.text != "" {
			return true
		}
	}
	if typ != "response.output_item.added" {
		return false
	}
	var ev struct {
		Item struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"item"`
	}
	return json.Unmarshal(payload, &ev) == nil && ev.Item.Name != "" && responsesCallItems[ev.Item.Type]
}

// extractGateLeaves collects the checkable text leaves of one Responses SSE
// event. Delta events contribute their delta string keyed by item; the done
// and terminal events contribute the complete texts they carry as per-event
// leaves (so content that ONLY appears there is still checked, and duplicates
// are masked in both places). A done or terminal leaf is marked as a
// duplicate of the text the deltas already streamed: it is checked and
// masked, but not counted again toward the buffer's rune cap.
func extractGateLeaves(typ string, payload []byte) []gateLeaf {
	switch {
	case responsesTextDelta[typ]:
		return deltaLeaves(payload, false)
	case responsesArgumentsDelta[typ]:
		return deltaLeaves(payload, true)
	}
	if field, ok := responsesDoneTextField[typ]; ok {
		return textLeaves(payload, field, false)
	}
	switch typ {
	case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		return textLeaves(payload, "arguments", true)
	case "response.content_part.done", "response.reasoning_summary_part.done":
		// A part carries its text under "text", or — a refusal — under
		// "refusal": both are the model's writing.
		var p struct {
			Part map[string]json.RawMessage `json:"part"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return nil
		}
		var leaves []gateLeaf
		for _, field := range []string{"text", "refusal"} {
			if text, ok := rawJSONString(p.Part[field]); ok && text != "" {
				leaves = append(leaves, gateLeaf{path: []any{"part"}, field: field, text: text, dup: true})
			}
		}
		return leaves
	case "response.output_item.done":
		var p struct {
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return nil
		}
		return itemGateLeaves(p.Item, "itemdone", []any{"item"})
	case "response.completed", "response.incomplete", "response.failed":
		var p struct {
			Response struct {
				Output []json.RawMessage `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return nil
		}
		var out []gateLeaf
		for i, item := range p.Response.Output {
			out = append(out, itemGateLeaves(item, fmt.Sprintf("completed:%d", i), []any{"response", "output", i})...)
		}
		return out
	}
	return nil
}

// deltaLeaves is the leaf of a delta event: one item's text, as it streams.
func deltaLeaves(payload []byte, args bool) []gateLeaf {
	var p struct {
		Delta     string `json:"delta"`
		ItemID    string `json:"item_id"`
		OutputIdx int    `json:"output_index"`
	}
	if json.Unmarshal(payload, &p) != nil || p.Delta == "" {
		return nil
	}
	key := p.ItemID
	if key == "" {
		key = fmt.Sprintf("out%d", p.OutputIdx)
	}
	return []gateLeaf{{itemKey: key, field: "delta", text: p.Delta, isArgs: args}}
}

// textLeaves is the leaf of a done event: the complete text, in one field.
func textLeaves(payload []byte, field string, args bool) []gateLeaf {
	var p map[string]json.RawMessage
	if json.Unmarshal(payload, &p) != nil {
		return nil
	}
	text, ok := rawJSONString(p[field])
	if !ok || text == "" {
		return nil
	}
	if args {
		text = canonicalRespArgsJSON(text)
	}
	return []gateLeaf{{field: field, text: text, isArgs: args, dup: true}}
}

// itemGateLeaves is the leaves of one output item inside an event, their
// paths measured from the event's root.
func itemGateLeaves(item json.RawMessage, key string, at []any) []gateLeaf {
	var out []gateLeaf
	for i, l := range responsesItemLeaves(item) {
		path := append(append([]any{}, at...), l.path...)
		out = append(out, gateLeaf{itemKey: fmt.Sprintf("%s:%d", key, i), path: path, field: l.field, text: l.text, isArgs: l.isJSON, object: l.object, dup: true})
	}
	return out
}

// gateRecordEvents buffers (strict) or accumulates (window) the checkable
// leaves of a batch of already-Added Responses events. Returns false on cap
// overflow — the caller must stop consuming and let Finish fail closed.
func gateRecordEvents(g *responsesStreamGate, events []gateEvent) bool {
	for _, ev := range events {
		if !g.RecordLeaves(extractGateLeaves(ev.typ, ev.payload)) {
			return false
		}
	}
	return true
}

// writeResponsesGuardrailError terminates a Responses SSE stream with a
// guardrail error event.
func writeResponsesGuardrailError(c *gin.Context, r *guardrail.CheckResponse) {
	c.Set("guardrail_triggered", true)
	// The stream ends here, by the guardrail's verdict.
	noteStreamEnd(c, model.StreamEndGuardrailStopped)
	if r != nil && r.RuleName != "" {
		c.Set("guardrail_rule", r.RuleName)
	}
	payload, _ := json.Marshal(map[string]any{"type": "error", "code": "guardrail_blocked", "message": "blocked by guardrail"})
	_, _ = fmt.Fprintf(c.Writer, "event: response.error\ndata: %s\n\n", payload)
	_, _ = fmt.Fprint(c.Writer, "data: [DONE]\n\n")
	if fl, _ := c.Writer.(http.Flusher); fl != nil {
		fl.Flush()
	}
}

// toGateEvents converts builder events to gate-bufferable form.
func toGateEvents(events []domain.ResponsesEvent) []gateEvent {
	out := make([]gateEvent, 0, len(events))
	for _, ev := range events {
		payload, err := json.Marshal(ev.Payload)
		if err != nil {
			continue
		}
		out = append(out, gateEvent{typ: ev.Type, payload: payload})
	}
	return out
}

// writeGateEvents emits gate events as SSE lines. An event without a name is
// a bare data: line, as the upstream framed it.
func writeGateEvents(c *gin.Context, events []gateEvent) {
	flusher, _ := c.Writer.(http.Flusher)
	for _, ev := range events {
		if ev.typ == "" {
			_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", ev.payload)
			continue
		}
		_, _ = fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", ev.typ, ev.payload)
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// responsesPayloadType is the event name a data payload carries in its own
// "type" — the only name a stream of bare data: lines has.
func responsesPayloadType(payload []byte) string {
	var v struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(payload, &v)
	return v.Type
}

// streamRawGuarded is the Agent Shield variant of streamRawWithPeek for the
// 3A raw-passthrough Responses stream: identical session binding, but every
// event passes through the gate before reaching the client. In strict mode
// nothing is written before the final verdict, and on release the REWRITTEN
// gate events (not the original raw bytes) are emitted. Comments and blank
// lines still count toward the byte cap. It shares the plain relay's line
// cap and stop conditions (responsesSSEReader, responsesRelayError).
func streamRawGuarded(c *gin.Context, rc io.Reader, session *router.SessionAffinity, providerName string, gate *responsesStreamGate) error {
	// 共享增量 writer 已拥有审核和帧边界；原样复制，避免 legacy 重包后
	// 把上游分隔空行变成末尾未完成事件。会话绑定仍由同一 peek 路径执行。
	if c.Request.Context().Value(guardrail.CtxKeyIncremental) == true {
		return streamRawWithPeek(c, rc, session, providerName)
	}
	src := newResponsesSSEReader(rc)
	strict := gate != nil && gate.strict
	curEvent := ""
	// Same extraction as the plain relay: the session id and the terminal
	// event's usage/tools must be captured whichever guardrail mode serves the
	// stream, or a guarded stream would settle on zero tokens.
	peek := &responsesStreamPeek{}

	for {
		line, rerr := src.readLine()
		if rerr != nil && responsesTailLapsed(c) {
			// The tail window passed after the terminal event and the gateway
			// closed the body; what was in flight is not sent on. The stream
			// is closed out below as the complete one it is.
			break
		}
		if errors.Is(rerr, errResponsesLineTooLong) {
			slog.Warn("responses 3A stream: upstream line exceeds the cap, ending the relay",
				"provider", providerName, "cap_bytes", responsesMaxSSELineBytes)
			writeResponsesStreamInterrupted(c, "upstream stream line exceeds the size limit")
			return &responsesRelayError{cause: rerr, told: true}
		}
		if len(line) == 0 {
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return responsesRelayStopped(rerr)
			}
			continue
		}
		if rerr != nil && rerr != io.EOF {
			// A line cut by the failure is not a line the upstream wrote: it
			// is dropped, and the relay ends as one the upstream cut short.
			return responsesRelayStopped(rerr)
		}
		// The gate keeps payloads across reads; the reader's slice is only
		// good until the next one.
		text := string(line)
		if strings.TrimRight(text, "\r\n") == "" {
			// A blank line dispatches the event (SSE): what follows is unnamed
			// until an event: line names it again. The last name kept, every
			// bare data: line after a named event was checked as that event and
			// sent under its name.
			curEvent = ""
		}
		// SSE makes the space after the field colon optional; demanding it let
		// "data:{…}" lines slip past the guardrail un-inspected (or vanish
		// in strict mode).
		if strings.HasPrefix(text, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(text, "event:"))
			if strict {
				if !gate.AddLineBytes(len(text)) {
					break
				}
			}
			continue
		}
		if !strings.HasPrefix(text, "data:") {
			if strict {
				if !gate.AddLineBytes(len(text)) {
					break
				}
				continue
			}
			if werr := relayResponsesLine(c, line); werr != nil {
				return werr
			}
			if rerr == io.EOF {
				break
			}
			continue
		}

		payload := json.RawMessage(strings.TrimSpace(strings.TrimPrefix(text, "data:")))
		noteResponsesDataEvent(c, payload, session, providerName, peek)

		// What the client is told is what the upstream framed: the event:
		// line's name when there is one, and no name at all for a bare data:
		// line. What the gate checks is the event's real name either way — the
		// event: line's, else the name the payload carries in its own "type". A
		// stream of bare data: lines (legal SSE) used to be checked as no event
		// at all: nothing in it reached the gate, and it went out under an
		// empty event name.
		done := string(payload) == "[DONE]"
		framed := curEvent
		if done {
			framed = ""
		}
		event := framed
		if event == "" {
			event = responsesPayloadType(payload)
		}

		if gate.enabled() && strict {
			// Add FIRST (so leaf fragments reference a valid event index),
			// then record the event's content leaves.
			if !gate.Add(event, payload) {
				break
			}
			if !gate.RecordLeaves(extractGateLeaves(event, payload)) {
				break
			}
			if rerr == io.EOF {
				break
			}
			continue
		}

		if gate.enabled() {
			if !gate.RecordLeaves(extractGateLeaves(event, payload)) {
				writeResponsesGuardrailError(c, &guardrail.CheckResponse{
					Blocked: true, Action: "block", RuleName: "guardrail_stream_cap",
					Reason: "streamed response exceeds guardrail buffer limit",
				})
				return nil
			}
		}
		if werr := relayResponsesEvent(c, framed, payload); werr != nil {
			return werr
		}
		if blocked := gate.WindowCheck(c.Request.Context()); blocked != nil {
			writeResponsesGuardrailError(c, blocked)
			return nil
		}
		gate.WindowSlide()
		if rerr == io.EOF {
			break
		}
	}

	if strict {
		fin := gate.Finish(c.Request.Context())
		if fin.decision == guardrail.StrictBlock {
			writeResponsesGuardrailError(c, fin.result)
			return nil
		}
		// Release the REWRITTEN events — never the original buffered bytes.
		writeGateEvents(c, fin.events)
		if fin.decision == guardrail.StrictMasked && fin.result != nil {
			c.Set("guardrail_triggered", true)
			c.Set("guardrail_rule", fin.result.RuleName)
		}
		return responsesRelayEndOfStream(c, peek, providerName)
	}
	if blocked := gate.WindowFinal(c.Request.Context()); blocked != nil {
		writeResponsesGuardrailError(c, blocked)
		return nil
	}
	return responsesRelayEndOfStream(c, peek, providerName)
}

// responsesPlacedLeaf is one model-authored text of a non-stream Responses
// body, with the place of its item in the body.
type responsesPlacedLeaf struct {
	responsesItemLeaf
	at []any
}

// responsesOutputLeaves lists a non-stream body's texts in the order the
// check reads them. false when the body is not a Responses body.
func responsesOutputLeaves(body []byte) ([]responsesPlacedLeaf, bool) {
	var v struct {
		Output []json.RawMessage `json:"output"`
	}
	if json.Unmarshal(body, &v) != nil {
		return nil, false
	}
	var out []responsesPlacedLeaf
	for i, item := range v.Output {
		for _, l := range responsesItemLeaves(item) {
			out = append(out, responsesPlacedLeaf{responsesItemLeaf: l, at: []any{"output", i}})
		}
	}
	return out, true
}

// responsesOutputTextFromRaw extracts the checkable text of a NON-STREAM
// Responses body: what the model wrote into its output items
// (responsesItemLeaves), joined with newlines.
func responsesOutputTextFromRaw(raw []byte) string {
	leaves, _ := responsesOutputLeaves(raw)
	parts := make([]string, 0, len(leaves))
	for _, l := range leaves {
		parts = append(parts, l.text)
	}
	return strings.Join(parts, "\n")
}

// maskResponsesBody applies spans to the model-authored texts of a serialized
// Responses body and returns the rewritten body. The spans were found in
// responsesOutputTextFromRaw(body); the texts are visited in that same order.
// A JSON text a mask would leave invalid, or a text whose place in the body
// cannot be found, fails closed: nil, false.
func maskResponsesBody(body []byte, spans []guardrail.Span) ([]byte, bool) {
	leaves, ok := responsesOutputLeaves(body)
	if !ok {
		return nil, false
	}
	var root any
	if json.Unmarshal(body, &root) != nil {
		return nil, false
	}
	joined := responsesOutputTextFromRaw(body)
	offset := 0
	for _, l := range leaves {
		if masked := maskGateRange(joined, spans, offset, offset+len(l.text)); masked != nil {
			value, ok := responsesMaskedValue(l.responsesItemLeaf, *masked)
			if !ok || !setResponsesField(root, l.at, l.path, l.field, value) {
				return nil, false
			}
		}
		offset += len(l.text) + 1
	}
	out, err := json.Marshal(root)
	return out, err == nil
}

// responsesMaskedValue is a masked text as it goes back into the body: an
// object field takes the decoded JSON again, a JSON text must still be valid.
func responsesMaskedValue(leaf responsesItemLeaf, masked string) (any, bool) {
	if leaf.object {
		var value any
		if json.Unmarshal([]byte(masked), &value) != nil {
			return nil, false
		}
		return value, true
	}
	if leaf.isJSON && !json.Valid([]byte(masked)) {
		return nil, false
	}
	return masked, true
}

// setResponsesField sets one field of the object at at+path inside root, a
// decoded JSON document. The place must exist: the leaf was read from it.
func setResponsesField(root any, at, path []any, field string, value any) bool {
	parent := root
	for _, seg := range append(append([]any{}, at...), path...) {
		switch s := seg.(type) {
		case string:
			m, ok := parent.(map[string]any)
			if !ok {
				return false
			}
			if parent, ok = m[s]; !ok {
				return false
			}
		case int:
			arr, ok := parent.([]any)
			if !ok || s < 0 || s >= len(arr) {
				return false
			}
			parent = arr[s]
		default:
			return false
		}
	}
	m, ok := parent.(map[string]any)
	if !ok {
		return false
	}
	m[field] = value
	return true
}

// canonicalRespArgsJSON decodes and re-encodes a JSON arguments string so
// escaped sequences (\uXXXX) are checked in decoded form; masked rewrites are
// written back in this canonical form (validated as JSON).
func canonicalRespArgsJSON(raw string) string {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return raw
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return raw
}
